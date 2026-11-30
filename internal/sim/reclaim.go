package sim

import "sort"

// 水位线（基页数）。
func (e *Engine) warnFree() int {
	return int(float64(e.Cfg.HostFrames)*e.Cfg.WarnRatio) + e.Cfg.MinFree
}
func (e *Engine) highFree() int {
	return int(float64(e.Cfg.HostFrames)*e.Cfg.HighRatio) + e.Cfg.MinFree
}

// onReclaim 周期性回收：先让客户机自己交（气球），交不出来再强换。
func (e *Engine) onReclaim() { e.DispatchReclaim(false) }

// DispatchReclaim 回收主流程。urgent 表示分配路径上的直接回收。
func (e *Engine) DispatchReclaim(urgent bool) {
	e.HostStat.ReclaimRuns++
	free := e.freeFrameCount()
	target := e.warnFree()
	if urgent {
		target = e.highFree()
	}
	if free >= target {
		return
	}
	need := target - free

	if e.Mode == PolicyManaged {
		// 阶段1：气球。温和水位只收“双重确认”的冷页且小批量；
		// 高压（urgent 或跌破 high 水位）才加大气球力度，
		// 避免在并不真缺内存时频繁收页又立刻重触，徒增管理停顿。
		need = e.phaseBalloon(need, urgent || free < e.highFree())
		if need <= 0 {
			return
		}
		// 气球宽限期检查：超时仍不够 → 阶段2 强行换出
		e.checkBalloonDeadline()
		if e.freeFrameCount() >= target {
			return
		}
	}
	// 阶段2：宿主机强行换出（基线模式只有这一条路）。
	// 扣除在途写回：这些帧的 I/O 已提交、完成即归还，重复换出只会让磁盘雪崩。
	inFlight := e.countWritebackFrames()
	need = target - e.freeFrameCount() - inFlight
	if need > 0 {
		e.phaseHostSwap(need)
	}
}

// countWritebackFrames 统计正在写往交换区、完成后会归还空闲池的帧数。
func (e *Engine) countWritebackFrames() int {
	n := 0
	for _, f := range e.Frames {
		if f.Writeback {
			n++
		}
	}
	return n
}

// phaseBalloon 向各 VM 下达气球目标，优先客户机自报空闲页 + 抽样冷页。
func (e *Engine) phaseBalloon(need int, urgent bool) int {
	given := 0
	for _, vm := range e.VMs {
		if need-given <= 0 {
			break
		}
		// 候选：客户机自报空闲（仅作候选，不保证被采纳）
		candidates := e.balloonCandidates(vm)
		if len(candidates) == 0 {
			continue
		}
		quota := e.Cfg.BalloonPerRound / 2 // 温和水位：小批量，宁缺毋滥
		if urgent {
			quota = e.Cfg.BalloonPerRound * 2
		}
		if quota > len(candidates) {
			quota = len(candidates)
		}
		if quota > need-given {
			quota = need - given
		}
		vm.BalloonTarget = vm.BalloonHolding + quota
		vm.BalloonPending = true
		vm.BalloonSince = e.Now
		// 客户机在自己的处理器上逐页 inflate（onBalloonTick 推进），
		// 这里只记录请求；宽限期由 BalloonDeadline 把关。
		e.Decisionf("气球请求 vm=%s 交出 %d 页（候选 %d，自报空闲 %d）",
			vm.Name, quota, len(candidates), len(vm.GuestFree))
	}
	return need - given
}

// balloonCandidates 汇总可交出的驻留页：自报空闲且确实驻留 + 抽样冷页。
func (e *Engine) balloonCandidates(vm *VM) []int {
	seen := map[int]bool{}
	var out []int
	// 自报空闲页
	for _, vpn := range vm.GuestFree {
		pte := vm.PTEs[vpn]
		if pte.State == PSPresent && !pte.Writeback && e.Frames[pte.Frame].Refs == 1 {
			out = append(out, vpn)
			seen[vpn] = true
		}
	}
	// 抽样估计的冷页（需求4：不能只信自报数）。双重确认，避免误收热页。
	if e.Mode == PolicyManaged {
		for vpn, pte := range vm.PTEs {
			if seen[vpn] || pte.State != PSPresent || pte.Writeback {
				continue
			}
			if e.Frames[pte.Frame].Refs > 1 {
				continue // 共享帧不进气球
			}
			if e.isColdEnough(vm, vpn) {
				out = append(out, vpn)
			}
		}
	}
	return out
}

// onBalloonTick 客户机推进气球 inflate：每轮处理一页，模拟客户机侧处理成本。
func (e *Engine) onBalloonTick() {
	for _, vm := range e.VMs {
		if !vm.BalloonPending || vm.BalloonHolding >= vm.BalloonTarget {
			vm.BalloonPending = false
			continue
		}
		cands := e.balloonCandidates(vm)
		if len(cands) == 0 {
			// 客户机交不出来：等宽限期超时后宿主机强换
			continue
		}
		vpn := cands[0]
		e.inflateBalloon(vm, vpn)
	}
}

func (e *Engine) inflateBalloon(vm *VM, vpn int) {
	pte := vm.PTEs[vpn]
	if pte.State != PSPresent || pte.Writeback {
		return
	}
	frame := pte.Frame
	fr := e.Frames[frame]
	// 共享帧不能进气球：释放它会让其他属主的 PTE 变成野指针
	if fr.Refs > 1 {
		return
	}
	// 客户机处理成本：记到该 VM 的第一个就绪 vCPU 上（气球是内核工作）
	v := vm.VCPUs[0]
	e.stall(v, e.Cfg.Cost.BalloonTickStall, StallGuestIO)
	// 气球页内容直接丢弃（客户机承诺这是空闲页），帧归还
	fr.Free = true
	fr.content = nil
	fr.Refs = 0
	fr.Owner = -1
	e.freeFrames = append(e.freeFrames, frame)
	pte.State = PSBalloon
	pte.Frame = -1
	pte.Hash = 0
	// 客户机承诺该页空闲、内容已丢弃：校验器同步清除最后写入记录，
	// 之后再访问等于拿到一张全新零页
	if e.verify {
		delete(e.lastWritten[vm.ID], vpn)
	}
	vm.BalloonHolding++
	vm.Stats.BalloonPages = int64(vm.BalloonHolding)
	vm.Stats.BalloonTotal++
	e.HostStat.BalloonInflated++
	// 从自报空闲清单移除
	e.removeGuestFree(vm, vpn)
	if vm.BalloonHolding >= vm.BalloonTarget {
		vm.BalloonPending = false
	}
}

func (e *Engine) removeGuestFree(vm *VM, vpn int) {
	for i, x := range vm.GuestFree {
		if x == vpn {
			vm.GuestFree = append(vm.GuestFree[:i], vm.GuestFree[i+1:]...)
			return
		}
	}
}

// checkBalloonDeadline 宽限期到期未达标 → 记录宿主机将强换（实际在 phaseHostSwap）。
func (e *Engine) checkBalloonDeadline() {
	for _, vm := range e.VMs {
		if vm.BalloonPending && e.Now-vm.BalloonSince >= e.Cfg.BalloonDeadline {
			e.Warnf("vm=%s 气球宽限期 %d ticks 内仅交出 %d/%d，宿主机接管强换",
				vm.Name, e.Cfg.BalloonDeadline, vm.BalloonHolding, vm.BalloonTarget)
			vm.BalloonPending = false
		}
	}
}

// victim 一个被选中换出的页。
type victim struct {
	vm   *VM
	vpn  int
	pte  *PTE
	cold float64
}

// phaseHostSwap 选受害者强换。
// 托管模式：每 VM 内部按冷度排序，再跨 VM 轮转选取，回收量与各 VM 可回收
// 余量成比例——避免小 VM 因页绝对年龄偏大而在全局排序里被超比例收割。
// 基线模式：全局 CLOCK 近似，不看空闲抽样、不做公平性保护（粗放对照）。
func (e *Engine) phaseHostSwap(need int) int {
	if e.Mode == PolicyBaseline {
		return e.phaseHostSwapBaseline(need)
	}
	// 每 VM 一条按冷度降序的受害者队列，且守住驻留下限
	perVM := map[int][]victim{}
	floor := map[int]int{}
	resident := map[int]int{}
	for _, vm := range e.VMs {
		floor[vm.ID] = vm.Tier.HotPages * 2
	}
	var order []int
	for _, vm := range e.VMs {
		order = append(order, vm.ID)
		var rows []victim
		for vpn, pte := range vm.PTEs {
			if pte.State != PSPresent || pte.Writeback {
				continue
			}
			resident[vm.ID]++
			fr := e.Frames[pte.Frame]
			if fr.Writeback || fr.Refs > 1 {
				continue
			}
			if resident[vm.ID] <= floor[vm.ID] {
				continue
			}
			rows = append(rows, victim{vm: vm, vpn: vpn, pte: pte, cold: e.coldness(vm, vpn)})
		}
		sort.SliceStable(rows, func(i, j int) bool { return rows[i].cold > rows[j].cold })
		perVM[vm.ID] = rows
	}
	// 轮转：每轮从每台 VM 取最冷的一页，直到满足 need
	cursor := map[int]int{}
	swapped := 0
	for swapped < need && e.freeSwapCount() > 0 {
		progressed := false
		for _, id := range order {
			if swapped >= need {
				break
			}
			rows := perVM[id]
			if cursor[id] >= len(rows) {
				continue
			}
			vi := rows[cursor[id]]
			cursor[id]++
			if e.hostSwapOut(vi.vm, vi.vpn, vi.pte, false) {
				swapped++
				progressed = true
			}
		}
		if !progressed {
			break
		}
	}
	if swapped < need {
		e.Warnf("回收缺口：需要 %d 帧，实际换出 %d（交换区剩余 %d）",
			need, swapped, e.freeSwapCount())
	}
	return swapped
}

// phaseHostSwapBaseline 基线：全局 CLOCK，无空闲抽样、无公平保护。
func (e *Engine) phaseHostSwapBaseline(need int) int {
	var victims []victim
	for _, vm := range e.VMs {
		for vpn, pte := range vm.PTEs {
			if pte.State != PSPresent || pte.Writeback {
				continue
			}
			fr := e.Frames[pte.Frame]
			if fr.Writeback || fr.Refs > 1 {
				continue
			}
			victims = append(victims, victim{vm: vm, vpn: vpn, pte: pte})
		}
	}
	sort.SliceStable(victims, func(i, j int) bool {
		return victims[i].pte.LastTouch < victims[j].pte.LastTouch
	})
	swapped := 0
	for _, vi := range victims {
		if swapped >= need || e.freeSwapCount() == 0 {
			break
		}
		if e.hostSwapOut(vi.vm, vi.vpn, vi.pte, false) {
			swapped++
		}
	}
	return swapped
}

// coldness 归一化冷度 [0,1]。
// 以真实最后触碰时间为主（地面真值，不依赖客户机自报），抽样空闲分为辅：
// 这样即使抽样窗口还没覆盖到某页，长期未碰的页也能被正确识别为冷，
// 避免把刚碰过的热页误回收、又立刻换入造成抖动。
func (e *Engine) coldness(vm *VM, vpn int) float64 {
	idle := vm.IdleEWMA[vpn]
	age := float64(e.Now-vm.PTEs[vpn].LastTouch) / float64(e.Cfg.Ticks)
	if age > 1 {
		age = 1
	}
	// 抽样未观察过的页 idle=0，不能因此当热页；年龄权重占主导
	return 0.4*idle + 0.6*age
}

// isColdEnough 气球/强换前的双重确认：抽样空闲分达标，且确实有一段时间没碰。
func (e *Engine) isColdEnough(vm *VM, vpn int) bool {
	pte := vm.PTEs[vpn]
	if vm.SampleSeen[vpn] == 0 {
		// 没抽样过：只相信真实年龄，要求超过一个抽样周期没碰
		return e.Now-pte.LastTouch >= e.Cfg.SampleInterval*2
	}
	if vm.IdleEWMA[vpn] < 1-e.Cfg.IdleColdThresh {
		return false
	}
	return e.Now-pte.LastTouch >= e.Cfg.SampleInterval
}

// hostSwapOut 把一页强换到主机交换区。guestInitiated 表示由客户机自换盘触发（需求5）。
// 返回 false 表示交换区满或帧状态不允许。
func (e *Engine) hostSwapOut(vm *VM, vpn int, pte *PTE, guestInitiated bool) bool {
	if pte.State != PSPresent || pte.Writeback {
		return false
	}
	frame := pte.Frame
	fr := e.Frames[frame]
	// 硬守卫：帧正在任何异步 I/O 上（含客户机自换盘写），绝不重复换出
	if fr.Writeback {
		return false
	}
	slot := e.allocSwap()
	if slot < 0 {
		return false
	}
	ss := e.Swap[slot]
	ss.Used = true
	ss.OwnerVM = vm.ID
	ss.OwnerVPN = vpn
	copy(ss.Content, fr.content)
	ss.Hash = fr.Hash
	fr.Writeback = true
	pte.Writeback = true
	pte.SwapSlot = slot
	// 提交即切换 PTE：写盘期间访问会走 PSSwapped 缺页路径排队，
	// 不会有两个写者碰同一帧；完成回调只负责把帧归还空闲池。
	pte.State = PSSwapped
	pte.Frame = -1
	e.HostStat.HostSwapOuts++
	vm.Stats.HostSwapOuts++
	e.Disk.Submit(&IORequest{
		Kind: IOHostWrite, VMID: vm.ID, VPN: vpn, Frame: frame, SwapSlot: slot,
		Handoff: guestInitiated, Huge: fr.Huge, HugeID: fr.HugeID,
	})
	return true
}

// GuestSwapOut 客户机内核决定把自己的一页换到虚拟磁盘（工作负载会调用）。
// 需求5：若该页已被宿主机换出，直接把主机交换槽转交给客户机槽，绝不读回重写。
func (e *Engine) GuestSwapOut(v *VCPU, vpn int) {
	vm := e.vm(v.VMID)
	if vm == nil || vpn >= len(vm.PTEs) {
		return
	}
	pte := vm.PTEs[vpn]
	guestSlot := e.allocGuestSlot(vm)
	if guestSlot < 0 {
		return // 客户机自己的盘也满了，放弃本次自换
	}

	if pte.State == PSSwapped {
		if e.Mode == PolicyBaseline {
			// 基线（无零双换优化）：客户机必须先把页从主机交换区读回，
			// 再写一遍自己的虚拟磁盘——一次多余的主机读 + 一次客户机写。
			// 读只用于模拟磁盘开销（DoubleIOPrefix），内容经快照带回。
			hostSlot := pte.SwapSlot
			snap := make([]byte, e.Cfg.ContentSize)
			copy(snap, e.Swap[hostSlot].Content)
			e.Disk.Submit(&IORequest{
				Kind: IOHostRead, VMID: vm.ID, VCPU: v.ID, VPN: vpn,
				DoubleIOPrefix: true, Snapshot: snap,
			})
			e.stall(v, e.Cfg.Cost.SwapInTicks, StallGuestIO)
			vm.Stats.BaselineDoubleIO++
			e.HostStat.BaselineDoubleIO++
			// 读完再写客户机盘：主机槽释放，内容进客户机槽
			cp := make([]byte, e.Cfg.ContentSize)
			copy(cp, snap)
			vm.guestSlots[guestSlot] = cp
			vm.GuestSwapMap[guestSlot] = vpn
			e.releaseSwap(hostSlot)
			e.Disk.Submit(&IORequest{
				Kind: IOGuestWrite, VMID: vm.ID, VCPU: v.ID, VPN: vpn, GuestSlot: guestSlot,
			})
			e.stall(v, e.Cfg.Cost.GuestSwapWrite, StallGuestIO)
			vm.Stats.GuestSwapOuts++
			pte.State = PSGuestSwap
			pte.GuestSlot = guestSlot
			pte.SwapSlot = -1
			return
		}
		// 需求5 零双换（托管模式）：主机槽 -> 客户机槽，仅元数据交接，
		// 零磁盘读、零重复写。深拷贝避免主机槽复用后连带改客户机槽内容。
		hostSlot := pte.SwapSlot
		ss := e.Swap[hostSlot]
		cp := make([]byte, e.Cfg.ContentSize)
		copy(cp, ss.Content)
		vm.guestSlots[guestSlot] = cp
		ss.Used = false
		e.releaseSwap(hostSlot)
		vm.GuestSwapMap[guestSlot] = vpn
		pte.State = PSGuestSwap
		pte.GuestSlot = guestSlot
		pte.SwapSlot = -1
		vm.Stats.DoubleIOAvoided++
		e.HostStat.DoubleIOAvoided++
		e.Decisionf("零双换 vm=%s vpn=%d：主机槽 %d 直接转交客户机槽 %d，省掉读回+重写",
			vm.Name, vpn, hostSlot, guestSlot)
		return
	}

	if pte.State != PSPresent || pte.Writeback {
		return
	}

	if e.Mode == PolicyBaseline {
		// 基线：先把页内容读回客户机（一次主机读），再写客户机盘（一次客户机写）
		e.Disk.Submit(&IORequest{Kind: IOHostRead, VMID: vm.ID, VCPU: v.ID, VPN: vpn, DoubleIOPrefix: true})
		e.stall(v, e.Cfg.Cost.SwapInTicks, StallGuestIO)
		vm.Stats.BaselineDoubleIO++
		e.HostStat.BaselineDoubleIO++
	}
	// 托管模式：驻留页写客户机盘。关键时序：I/O 排队期间帧必须保持锁定，
	// 到 finishGuestWrite 完成回调才释放帧并切换 PTE——否则排队期间该帧
	// 会被别的缺页重新分配，造成“PTE 指向装着别人内容的帧”。
	frame := pte.Frame
	vm.guestSlots[guestSlot] = append([]byte(nil), e.Frames[frame].content...)
	vm.GuestSwapMap[guestSlot] = vpn
	// 锁帧：写盘完成前任何回收/分配路径都不得碰它
	e.Frames[frame].Writeback = true
	pte.Writeback = true
	e.Disk.Submit(&IORequest{
		Kind: IOGuestWrite, VMID: vm.ID, VCPU: v.ID, VPN: vpn, GuestSlot: guestSlot,
		Frame: frame,
	})
	e.stall(v, e.Cfg.Cost.GuestSwapWrite, StallGuestIO)
	vm.Stats.GuestSwapOuts++
	// PTE 仍保持 PSPresent + Writeback，帧不归还；完成回调里再切换。
}

func (e *Engine) allocGuestSlot(vm *VM) int {
	for i, vpn := range vm.GuestSwapMap {
		// 槽空闲必须同时满足：映射已清 且 内容已清。
		// 两条记录任一仍在，都说明该槽还背着某页的客户机交换数据，不能复用。
		if vpn < 0 && vm.guestSlots[i] == nil {
			return i
		}
	}
	return -1
}
