package sim

// Workload 固定种子的“赶片夜晚”访问负载。
// 关键设计：负载随机数流与策略随机数流分离（Engine.load / Engine.rng），
// 因此 managed 与 baseline 用同一种子重放时，每台 VM 的访问序列完全一致，
// 两次运行的差异只能来自宿主机策略，对比才成立。
type Workload struct {
	e *Engine
}

func NewWorkload(e *Engine) *Workload { return &Workload{e: e} }

// Phase 渲染阶段。
type Phase int

const (
	PhaseBoot   Phase = iota
	PhaseRender       // 稳态渲染：热集集中、写比例高
	PhaseFrame        // 一帧渲染完：工作集骤降，大量页突然闲下来（需求4 验收点）
	PhaseCrunch       // 赶片峰值：所有 VM 同时加压，触发换页风暴
)

// phaseAt 按当前 tick 划分渲染阶段。
func (e *Engine) phaseAt(now int64) Phase {
	T := e.Cfg.Ticks
	switch {
	case now < T/10:
		return PhaseBoot
	case now < T*7/10:
		return PhaseRender
	case now < T*8/10:
		return PhaseFrame
	default:
		return PhaseCrunch
	}
}

// phaseParams 各阶段的（热集占比, 工作集占比, 写概率）。
func phaseParams(p Phase) (hot, work float64, writeP float64) {
	switch p {
	case PhaseBoot:
		return 0.5, 0.4, 0.35
	case PhaseRender:
		return 0.65, 0.3, 0.45
	case PhaseFrame:
		// 帧刚渲染完：访问稀疏且集中在小热集，冷页迅速可识别
		return 0.8, 0.15, 0.1
	default: // PhaseCrunch
		return 0.55, 0.4, 0.55
	}
}

// Bootstrap 按档位清单创建 VM，并为每个 vCPU 安排首个访问事件。
func (wl *Workload) Bootstrap(specs []Tier) {
	e := wl.e
	for i, t := range specs {
		name := t.Name
		if n := countTier(e, name); n > 0 {
			name = name + "#" + itoa(n+1)
		}
		vm := e.AddVM(name, t)
		// 同档 VM 挂载相同的程序文本/渲染库内容（真实农场里的共享二进制与纹理），
		// 内容只由 (seed, 档位, vpn) 决定，与具体 VM 实例无关 → KSM 合并候选
		e.seedSharedText(vm, t)
		// 错峰启动，避免所有 vCPU 在 tick 0 同时涌入
		start := int64(i * 40)
		for _, v := range vm.VCPUs {
			// 持久负载流：同种子下 managed/baseline 逐次访问完全相同
			v.workRNG = NewPCG(e.Cfg.Seed ^ uint64(vm.ID)<<12 ^ uint64(v.ID)<<4)
			e.push(&Event{At: start, Kind: EvAccess, VM: vm.ID, VCPU: v.ID, VPN: 0})
		}
	}
}

// seedSharedText 让同档 VM 的文本区逐页内容相同（只读共享段）。
func (e *Engine) seedSharedText(vm *VM, t Tier) {
	textEnd := e.Cfg.HugeSize * 2
	// 档位 -> 稳定盐值，保证同档相同、跨档不同
	tierSalt := map[string]uint64{
		"heavy-render": 0xA11,
		"compositor":   0xB22,
		"light-aux":    0xC33,
	}[t.Name]
	for vpn := 0; vpn < textEnd && vpn < len(vm.PTEs); vpn++ {
		r := NewPCG(e.Cfg.Seed ^ tierSalt ^ uint64(vpn)<<8)
		content := make([]byte, e.Cfg.ContentSize)
		r.Fill(content)
		// 以“已写入”状态预置：分配帧并登记权威内容，之后只读不写
		pte := vm.PTEs[vpn]
		huge, hugeID := e.frameFlags(pte)
		f := e.allocFrame(vm.ID, vpn, huge, hugeID)
		if f < 0 {
			continue
		}
		e.Frames[f].content = content
		e.Frames[f].Hash = hashContent(content)
		pte.State = PSPresent
		pte.Frame = f
		pte.Hash = e.Frames[f].Hash
		pte.LastTouch = e.Now
		e.recordWrite(vm, vpn, content)
	}
}

func countTier(e *Engine, name string) int {
	n := 0
	for _, vm := range e.VMs {
		if vm.Tier.Name == name {
			n++
		}
	}
	return n
}

// scheduleNext 由 vCPU 在每次访问处理结束后调用，生成下一次访问。
// 它只消费负载随机数流，绝不消费策略随机数流。
func (e *Engine) scheduleNext(v *VCPU) {
	vm := e.vm(v.VMID)
	if vm == nil || v.Dead || e.Now >= e.Cfg.Ticks {
		return
	}
	phase := e.phaseAt(e.Now)
	t := vm.Tier
	// 持久负载随机数流：只由 (seed, vmID, vcpuID) 决定，与策略模式、
	// 停顿长短、当前 tick 都无关，保证两种模式访问序列逐次一致。
	r := v.workRNG

	hotShare, workShare, writeP := phaseParams(phase)
	roll := r.Float()
	textEnd := e.Cfg.HugeSize * 2
	var vpn int
	isText := false
	switch {
	case roll < 0.12:
		// 读共享程序文本区（只读，绝不写），占约 12% 访问
		vpn = r.Intn(textEnd)
		isText = true
	case roll < 0.12+hotShare*0.88:
		vpn = textEnd + r.Intn(minInt(t.HotPages, t.BookedPages-textEnd))
	case roll < 0.12+(hotShare+workShare)*0.88:
		vpn = textEnd + r.Intn(minInt(t.WorkingPages, t.BookedPages-textEnd))
	default:
		vpn = r.Intn(t.BookedPages)
	}
	// 文本区只读；堆区按阶段写概率写
	write := !isText && r.Float() < writeP

	gap := r.Range(1, 4)
	if phase == PhaseCrunch {
		gap = r.Range(1, 2)
	}
	if phase == PhaseFrame {
		gap = r.Range(6, 14) // 帧间空窗
	}
	e.push(&Event{At: e.Now + int64(gap), Kind: EvAccess, VM: vm.ID, VCPU: v.ID, VPN: vpn, Write: write})

	// 客户机内核换页是低频、批量的后台行为，仅由每个 VM 的 0 号 vCPU 周期处理。
	//  (a) 零双换交接：只要存在已被宿主机换出的冷页，客户机就周期性接管，
	//      不依赖当前水位——这是需求5 的确定性触发源；
	//  (b) 驻留冷页自换：仅在高压水位才主动换，气球能覆盖的优先交给气球。
	if v.ID == 0 && e.Now-vm.lastGuestSwap >= 250 {
		underHigh := e.freeFrameCount() < e.highFree()
		vm.lastGuestSwap = e.Now
		// (a) 零双换交接：每个周期最多 2 页
		for i := 0; i < 2; i++ {
			if cold := e.pickSwappedCandidate(vm); cold >= 0 {
				e.GuestSwapOut(v, cold)
			}
		}
		// (b) 高压才动驻留页
		if underHigh {
			for i := 0; i < 2; i++ {
				if cold := e.pickResidentCandidate(vm); cold >= 0 {
					e.GuestSwapOut(v, cold)
				}
			}
		}
	}
}

// pickSwappedCandidate 选一个已被宿主机换出、客户机想接管的页（零双换源）。
func (e *Engine) pickSwappedCandidate(vm *VM) int {
	best, bestAge := -1, int64(-1)
	for vpn, pte := range vm.PTEs {
		if pte.State != PSSwapped || pte.Writeback {
			continue
		}
		if age := e.Now - pte.LastTouch; age > bestAge {
			best, bestAge = vpn, age
		}
	}
	return best
}

// pickResidentCandidate 选最久没碰的驻留私有页（高压自换源）。
// 守住每 VM 热工作集驻留下限，小 VM 不被过度自换造成抖动。
func (e *Engine) pickResidentCandidate(vm *VM) int {
	floor := vm.Tier.HotPages * 3 / 2
	resident := 0
	for _, pte := range vm.PTEs {
		if pte.State == PSPresent {
			resident++
		}
	}
	if resident <= floor {
		return -1
	}
	best, bestAge := -1, int64(-1)
	for vpn, pte := range vm.PTEs {
		if pte.State != PSPresent || pte.Writeback || e.Frames[pte.Frame].Refs > 1 {
			continue
		}
		if age := e.Now - pte.LastTouch; age > bestAge {
			best, bestAge = vpn, age
		}
	}
	return best
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
