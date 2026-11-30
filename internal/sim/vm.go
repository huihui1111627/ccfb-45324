package sim

import "fmt"

// AddVM 按档位创建一台虚拟机。内存布局：
//
//	[0, textPages)               共享程序文本区，整区大页（同档 VM 内容相同 → KSM 候选）
//	[textPages, BookedPages)     堆/数据区，按需以大页组分配，可被拆分
//
// 页表全部以 PSAlloc 预留，物理帧在首次访问时才分配（按需分页）。
func (e *Engine) AddVM(name string, t Tier) *VM {
	vm := &VM{
		ID:           len(e.VMs),
		Name:         name,
		Tier:         t,
		PTEs:         make([]*PTE, t.BookedPages),
		IdleEWMA:     make([]float64, t.BookedPages),
		SampleHits:   make([]int64, t.BookedPages),
		SampleSeen:   make([]int64, t.BookedPages),
		GuestSwapMap: make([]int, e.Cfg.GuestSwap),
		guestSlots:   make([][]byte, e.Cfg.GuestSwap),
		Churn:        map[int]int{},
		WriteSeq:     make([]int64, t.BookedPages),
	}
	for i := range vm.GuestSwapMap {
		vm.GuestSwapMap[i] = -1
	}
	textPages := e.Cfg.HugeSize * 2 // 两个大页的文本区
	if textPages > t.BookedPages {
		textPages = (t.BookedPages / e.Cfg.HugeSize) * e.Cfg.HugeSize
	}
	for vpn := range vm.PTEs {
		vm.PTEs[vpn] = &PTE{State: PSAlloc, Frame: -1, SwapSlot: -1, GuestSlot: -1}
	}
	// 文本区大页组（仅在页表容得下完整大页时建立）
	for base := 0; base+e.Cfg.HugeSize <= t.BookedPages && base < textPages; base += e.Cfg.HugeSize {
		e.newHuge(vm, base, "text")
	}
	// 堆区大页组（预留，未触碰前不占物理帧）
	for base := textPages; base+e.Cfg.HugeSize <= t.BookedPages; base += e.Cfg.HugeSize {
		e.newHuge(vm, base, "heap")
	}
	for i := 0; i < t.VCPUs; i++ {
		vm.VCPUs = append(vm.VCPUs, &VCPU{ID: i, VMID: vm.ID})
	}
	// 客户机自报的空闲页：账面预留里有一部分它声称空闲（不可全信，需求4）
	for vpn := textPages + e.Cfg.HugeSize; vpn < t.BookedPages; vpn++ {
		if vpn%5 == 0 {
			vm.GuestFree = append(vm.GuestFree, vpn)
		}
	}
	e.VMs = append(e.VMs, vm)
	e.lastWritten[vm.ID] = map[int][]byte{}
	return vm
}

func (e *Engine) newHuge(vm *VM, base int, reason string) *HugeGroup {
	h := &HugeGroup{ID: e.nextHugeID, Base: base, Size: e.Cfg.HugeSize, SplitReason: reason}
	e.nextHugeID++
	vm.Huges = append(vm.Huges, h)
	for i := 0; i < h.Size; i++ {
		vm.PTEs[base+i].Huge = h
	}
	return h
}

// allocFrame 取一个空闲物理帧。返回 -1 表示宿主机已耗尽（调用方触发回收）。
func (e *Engine) allocFrame(vmID, vpn int, huge bool, hugeID int) int {
	if len(e.freeFrames) == 0 {
		return -1
	}
	n := len(e.freeFrames)
	f := e.freeFrames[n-1]
	e.freeFrames = e.freeFrames[:n-1]
	fr := e.Frames[f]
	fr.Free = false
	fr.Huge = huge
	fr.HugeID = hugeID
	fr.Owner = vmID
	fr.FirstVPN = vpn
	fr.Refs = 1
	return f
}

func (e *Engine) freeFrameCount() int { return len(e.freeFrames) }

func (e *Engine) freeSwapCount() int { return len(e.freeSwap) }

func (e *Engine) allocSwap() int {
	if len(e.freeSwap) == 0 {
		return -1
	}
	n := len(e.freeSwap)
	s := e.freeSwap[n-1]
	e.freeSwap = e.freeSwap[:n-1]
	return s
}

func (e *Engine) releaseSwap(slot int) {
	if slot < 0 {
		return
	}
	ss := e.Swap[slot]
	if ss.Used {
		for i := range ss.Content {
			ss.Content[i] = 0
		}
		ss.Used = false
		ss.OwnerVM = -1
		ss.OwnerVPN = -1
	}
	e.freeSwap = append(e.freeSwap, slot)
}

// contentOf 取一页当前“权威内容”：物理帧 / 主机槽 / 客户机槽 / 零页。
func (e *Engine) contentOf(vm *VM, pte *PTE) []byte {
	switch pte.State {
	case PSPresent:
		if pte.Frame < 0 {
			return e.zeroPage()
		}
		return e.Frames[pte.Frame].content
	case PSSwapped:
		if pte.SwapSlot < 0 {
			return e.zeroPage()
		}
		return e.Swap[pte.SwapSlot].Content
	case PSGuestSwap:
		if pte.GuestSlot < 0 || pte.GuestSlot >= len(vm.guestSlots) || vm.guestSlots[pte.GuestSlot] == nil {
			return e.zeroPage()
		}
		return vm.guestSlots[pte.GuestSlot]
	default:
		return e.zeroPage()
	}
}

func (e *Engine) zeroPage() []byte { return make([]byte, e.Cfg.ContentSize) }

// checkInvariant 自测不变量：读到的内容必须等于该 VM 最后写入的内容。
func (e *Engine) checkInvariant(vm *VM, vpn int, got []byte) {
	if !e.verify {
		return
	}
	want, ok := e.lastWritten[vm.ID][vpn]
	if !ok {
		want = e.zeroPage()
	}
	if string(got) != string(want) {
		pte := vm.PTEs[vpn]
		panic(fmt.Sprintf("invariant violated vm=%s vpn=%d at tick=%d state=%d frame=%d slot=%d gslot=%d gotHash=%x wantHash=%x",
			vm.Name, vpn, e.Now, pte.State, pte.Frame, pte.SwapSlot, pte.GuestSlot,
			hashContent(got), hashContent(want)))
	}
}

func (e *Engine) recordWrite(vm *VM, vpn int, content []byte) {
	if !e.verify {
		return
	}
	cp := make([]byte, len(content))
	copy(cp, content)
	e.lastWritten[vm.ID][vpn] = cp
}
