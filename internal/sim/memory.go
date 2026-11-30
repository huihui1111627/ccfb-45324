package sim

import (
	"fmt"
)

// onAccess 处理一次虚拟页访问。这是需求1/5 的主路径。
func (e *Engine) onAccess(ev *Event) {
	vm := e.vm(ev.VM)
	if vm == nil {
		return
	}
	v := vm.VCPUs[ev.VCPU]
	if ev.VPN < 0 || ev.VPN >= len(vm.PTEs) {
		e.scheduleNext(v)
		return
	}
	pte := vm.PTEs[ev.VPN]
	v.Accesses++
	pte.Touched = true
	pte.LastTouch = e.Now
	// 翻译开销：大页 0，基页 1 tick
	if pte.Huge != nil && !pte.Huge.Split {
		e.chargeAccess(v, e.Cfg.Cost.HugeAccess)
	} else {
		e.chargeAccess(v, e.Cfg.Cost.BaseAccess)
	}

	switch pte.State {
	case PSPresent:
		// 帧正在写往客户机盘：本次访问必须等 I/O 完成（只停当前 vCPU）
		if pte.Writeback {
			e.stall(v, e.Cfg.Cost.GuestSwapWrite, StallGuestIO)
			e.push(&Event{At: v.ReadyAt, Kind: EvWakeup, VM: vm.ID, VCPU: v.ID, VPN: ev.VPN, Write: ev.Write})
			return
		}
		if ev.Write {
			e.handleWrite(vm, v, ev.VPN, pte)
		} else {
			e.checkInvariant(vm, ev.VPN, e.Frames[pte.Frame].content)
		}
		e.scheduleNext(v)

	case PSAlloc, PSFree:
		// 首次触碰 / 触碰已释放页 → 按需分配
		e.stall(v, e.Cfg.Cost.FaultEnter, StallSwapIn)
		if !e.faultIn(vm, v, ev.VPN, pte, ev.Write) {
			return // 等帧：重试事件已排上
		}
		e.scheduleNext(v)

	case PSSwapped:
		// 需求1：碰了被宿主机拿走的页，只停这个 vCPU
		vm.Stats.PageFaults++
		e.stall(v, e.Cfg.Cost.FaultEnter, StallSwapIn)
		e.hostSwapIn(vm, v, ev.VPN, pte, ev.Write)

	case PSBalloon:
		// 客户机碰了已交给气球的页：本地零页重新分配，无磁盘 I/O，
		// 停顿仅为缺页处理费（远低于真正的换入）
		vm.Stats.PageFaults++
		e.stall(v, e.Cfg.Cost.FaultEnter, StallBalloon)
		e.balloonFault(vm, v, ev.VPN, pte, ev.Write)

	case PSGuestSwap:
		// 客户机自己换出去的页，需要它自己的虚拟磁盘 I/O
		vm.Stats.PageFaults++
		e.stall(v, e.Cfg.Cost.FaultEnter, StallSwapIn)
		e.guestSwapIn(vm, v, ev.VPN, pte, ev.Write)
	}
}

func (e *Engine) chargeAccess(v *VCPU, ticks int64) {
	// 访问开销计入 vCPU 推进时间（ReadyAt 推后但不算“停顿”，属于正常执行）
	v.ReadyAt = e.Now + ticks
}

// handleWrite 处理已驻留页的写：共享帧走 COW，大页组内的写记录热度。
func (e *Engine) handleWrite(vm *VM, v *VCPU, vpn int, pte *PTE) {
	v.Writes++
	fr := e.Frames[pte.Frame]
	if fr.Refs > 1 {
		// 写共享页：复制一份私有帧，旧帧引用 -1（COW 断开）
		e.stall(v, e.Cfg.Cost.CowBreak, StallCow)
		nf := e.allocFrame(vm.ID, vpn, fr.Huge, fr.HugeID)
		if nf < 0 {
			// 极端情况下没有空闲帧：退回重试，由回收补帧
			e.waitForFrame(v, vpn, true)
			return
		}
		newContent := make([]byte, e.Cfg.ContentSize)
		copy(newContent, fr.content)
		e.Frames[nf].content = newContent
		e.Frames[nf].Hash = fr.Hash
		fr.Refs--
		pte.Frame = nf
		pte.Hash = e.Frames[nf].Hash
		vm.Stats.CowBreaks++
		// KSM 抖动记账（需求2）：合并后很快被写 → 冷却
		if pte.MergeTick > 0 {
			vm.Churn[vpn]++
			pte.MergeTick = 0
		}
	}
	content := e.makeWrittenContent(vm, vpn)
	e.Frames[pte.Frame].content = content
	e.Frames[pte.Frame].Hash = hashContent(content)
	pte.Hash = e.Frames[pte.Frame].Hash
	e.recordWrite(vm, vpn, content)
}

// faultIn 按需调页。返回 false 表示需要等待空闲帧（已安排重试）。
func (e *Engine) faultIn(vm *VM, v *VCPU, vpn int, pte *PTE, write bool) bool {
	huge, hugeID := e.frameFlags(pte)
	f := e.allocFrame(vm.ID, vpn, huge, hugeID)
	if f < 0 {
		e.waitForFrame(v, vpn, write)
		return false
	}
	content := e.zeroPage()
	if write {
		content = e.makeWrittenContent(vm, vpn)
		e.recordWrite(vm, vpn, content)
		v.Writes++
	}
	fr := e.Frames[f]
	fr.content = content
	fr.Hash = hashContent(content)
	pte.State = PSPresent
	pte.Frame = f
	pte.Hash = fr.Hash
	pte.GuestSlot = -1
	return true
}

func (e *Engine) frameFlags(pte *PTE) (bool, int) {
	if pte.Huge != nil && !pte.Huge.Split {
		return true, pte.Huge.ID
	}
	return false, 0
}

// waitForFrame 触发直接回收并重排访问事件；只停当前 vCPU。
func (e *Engine) waitForFrame(v *VCPU, vpn int, write bool) {
	e.stall(v, e.Cfg.Cost.ReclaimPerPage*4, StallNoFrame)
	e.DispatchReclaim(true)
	e.push(&Event{At: v.ReadyAt, Kind: EvWakeup, VM: v.VMID, VCPU: v.ID, VPN: vpn, Write: write})
}

// hostSwapIn 主机换入：读磁盘期间该 vCPU 停顿，同 VM 其他 vCPU 照常跑。
func (e *Engine) hostSwapIn(vm *VM, v *VCPU, vpn int, pte *PTE, write bool) {
	slot := pte.SwapSlot
	huge, hugeID := e.frameFlags(pte)
	// 立刻快照内容并释放槽位：磁盘服务期间该槽可被其他换出复用，
	// 完成回调以快照恢复，杜绝“迟到读拿到别人内容”
	snap := make([]byte, e.Cfg.ContentSize)
	copy(snap, e.Swap[slot].Content)
	// 交换槽保持占用到本 I/O 完成（finishHostRead 里 releaseSwap）：
	// 排队期间若释放，槽会被别的换出复用，PTE 上的旧槽号就读到别人内容
	e.Disk.Submit(&IORequest{
		Kind: IOHostRead, VMID: vm.ID, VCPU: v.ID, VPN: vpn, SwapSlot: slot,
		Huge: huge, HugeID: hugeID, Snapshot: snap,
	})
	e.stall(v, e.Cfg.Cost.SwapInTicks, StallSwapIn)
	e.pendingSwapIn(vm.ID, v.ID, vpn, slot, huge, hugeID, write, e.Now)
}

// balloonFault 碰气球页：内容为零页，补帧并撤销气球。
func (e *Engine) balloonFault(vm *VM, v *VCPU, vpn int, pte *PTE, write bool) {
	huge, hugeID := e.frameFlags(pte)
	f := e.allocFrame(vm.ID, vpn, huge, hugeID)
	if f < 0 {
		e.waitForFrame(v, vpn, write)
		return
	}
	content := e.zeroPage()
	if write {
		content = e.makeWrittenContent(vm, vpn)
		e.recordWrite(vm, vpn, content)
		v.Writes++
	}
	fr := e.Frames[f]
	fr.content = content
	fr.Hash = hashContent(content)
	pte.State = PSPresent
	pte.Frame = f
	pte.Hash = fr.Hash
	vm.BalloonHolding--
	vm.Stats.BalloonPages = int64(vm.BalloonHolding)
	e.scheduleNext(v)
}

// guestSwapIn 客户机自换盘读入。
func (e *Engine) guestSwapIn(vm *VM, v *VCPU, vpn int, pte *PTE, write bool) {
	guestSlot := pte.GuestSlot
	if guestSlot < 0 || guestSlot >= len(vm.guestSlots) || vm.guestSlots[guestSlot] == nil {
		// 槽已被提前回收（防御性路径）：按零页重新 fault，避免野指针
		if e.faultIn(vm, v, vpn, pte, write) {
			e.scheduleNext(v)
		}
		return
	}
	// 内容快照随 I/O 带走；客户机槽保持占用到 finishGuestRead 才释放，
	// 与主机换入同一时序，避免“PTE 状态还在客户机盘、槽号却已清空”的孤儿态
	snap := make([]byte, e.Cfg.ContentSize)
	copy(snap, vm.guestSlots[guestSlot])
	e.Disk.Submit(&IORequest{
		Kind: IOGuestRead, VMID: vm.ID, VCPU: v.ID, VPN: vpn, GuestSlot: guestSlot,
		Snapshot: snap,
	})
	e.stall(v, e.Cfg.Cost.GuestSwapRead, StallGuestIO)
	e.pendingGuestIn(vm.ID, v.ID, vpn, guestSlot, write, e.Now)
}

// makeWrittenContent 生成一次写入的确定性内容。
// 种子只依赖 (Seed, vmID, vpn, 该页持久写序号)，不依赖 tick：
// 同一页第 k 次写入的内容在任何时间、任何模式下都相同，
// 这样换出再换入后读到的内容必然等于最后一次写入。
func (e *Engine) makeWrittenContent(vm *VM, vpn int) []byte {
	vm.WriteSeq[vpn]++
	b := make([]byte, e.Cfg.ContentSize)
	r := NewPCG(e.Cfg.Seed ^ uint64(vm.ID)<<20 ^ uint64(vpn)<<8 ^ uint64(vm.WriteSeq[vpn]))
	r.Fill(b)
	return b
}

// pendingSwapIn/pendingGuestIn 挂起的换入，在 I/O 完成事件里恢复。
type pendingIO struct {
	vm, vcpu, vpn int
	slot          int
	guestSlot     int
	huge          bool
	hugeID        int
	write         bool
	fromTick      int64
}

func (e *Engine) pendingSwapIn(vm, vcpu, vpn, slot int, huge bool, hugeID int, write bool, at int64) {
	e.pending = append(e.pending, pendingIO{vm: vm, vcpu: vcpu, vpn: vpn, slot: slot, huge: huge, hugeID: hugeID, write: write, fromTick: at})
}

func (e *Engine) pendingGuestIn(vm, vcpu, vpn, guestSlot int, write bool, at int64) {
	e.pending = append(e.pending, pendingIO{vm: vm, vcpu: vcpu, vpn: vpn, guestSlot: guestSlot, write: write, fromTick: at})
}

func (e *Engine) onIOComplete(ev *Event) {
	e.Disk.onComplete()
	r := ev.IOCB
	vm := e.vm(r.VMID)
	if vm == nil {
		return
	}
	v := vm.VCPUs[r.VCPU]
	pte := vm.PTEs[r.VPN]
	switch r.Kind {
	case IOHostRead:
		// 基线双 I/O 的前缀读只用于模拟“先读回”的磁盘开销，
		// 内容已在客户机槽里，绝不能走正常换入路径改 PTE/造新帧
		if r.DoubleIOPrefix {
			return
		}
		e.finishHostRead(vm, v, pte, r)
	case IOGuestRead:
		e.finishGuestRead(vm, v, pte, r)
	case IOHostWrite:
		e.finishHostWrite(vm, pte, r)
	case IOGuestWrite:
		e.finishGuestWrite(vm, v, pte, r)
	}
}

func (e *Engine) finishHostRead(vm *VM, v *VCPU, pte *PTE, r *IORequest) {
	// 状态守卫：正常主机换入只应发生在 PSSwapped 页上。
	// 若排队期间 PTE 已被另一条 I/O 流改变（如客户机自换盘），放弃本次恢复，
	// 不能凭空分配帧覆盖当前属主状态。
	if pte.State != PSSwapped {
		return
	}
	// 以 I/O 发起时的内容快照为准（槽位此刻可能已被回收复用）
	content := r.Snapshot
	f := e.allocFrame(vm.ID, r.VPN, r.Huge, r.HugeID)
	if f < 0 {
		// 读回时仍无帧：再等一轮（罕见，回收必须先腾出帧）
		e.stall(v, e.Cfg.Cost.ReclaimPerPage*4, StallNoFrame)
		e.DispatchReclaim(true)
		e.Disk.Submit(&IORequest{
			Kind: IOHostRead, VMID: vm.ID, VCPU: v.ID, VPN: r.VPN,
			Huge: r.Huge, HugeID: r.HugeID, Snapshot: content,
		})
		e.stall(v, e.Cfg.Cost.SwapInTicks, StallSwapIn)
		return
	}
	cp := make([]byte, e.Cfg.ContentSize)
	copy(cp, content)
	e.Frames[f].content = cp
	e.Frames[f].Hash = hashContent(cp)
	// I/O 完成才释放交换槽：排队期间该槽一直被本次换入持有，不会被复用
	e.releaseSwap(r.SwapSlot)
	pte.State = PSPresent
	pte.Frame = f
	pte.SwapSlot = -1
	pte.Hash = e.Frames[f].Hash
	vm.Stats.SwapIns++
	e.HostStat.HostSwapIns++
	e.checkInvariant(vm, r.VPN, cp)
	e.wake(v)
	e.scheduleNext(v)
}

func (e *Engine) finishGuestRead(vm *VM, v *VCPU, pte *PTE, r *IORequest) {
	// 状态守卫：客户机换入只应发生在 PSGuestSwap 页上
	if pte.State != PSGuestSwap {
		return
	}
	content := r.Snapshot
	huge, hugeID := e.frameFlags(pte)
	f := e.allocFrame(vm.ID, r.VPN, huge, hugeID)
	if f < 0 {
		e.stall(v, e.Cfg.Cost.ReclaimPerPage*4, StallNoFrame)
		e.DispatchReclaim(true)
		e.Disk.Submit(&IORequest{
			Kind: IOGuestRead, VMID: vm.ID, VCPU: v.ID, VPN: r.VPN,
			GuestSlot: r.GuestSlot, Snapshot: content,
		})
		e.stall(v, e.Cfg.Cost.GuestSwapRead, StallGuestIO)
		return
	}
	cp := make([]byte, e.Cfg.ContentSize)
	copy(cp, content)
	e.Frames[f].content = cp
	e.Frames[f].Hash = hashContent(cp)
	// I/O 完成才释放客户机槽：排队期间该槽一直被本次换入持有
	if r.GuestSlot >= 0 && r.GuestSlot < len(vm.guestSlots) {
		vm.guestSlots[r.GuestSlot] = nil
		vm.GuestSwapMap[r.GuestSlot] = -1
	}
	pte.State = PSPresent
	pte.Frame = f
	pte.GuestSlot = -1
	pte.Hash = e.Frames[f].Hash
	vm.Stats.GuestSwapIns++
	e.checkInvariant(vm, r.VPN, cp)
	e.wake(v)
	e.scheduleNext(v)
}

func (e *Engine) finishHostWrite(vm *VM, pte *PTE, r *IORequest) {
	// 写出完成：帧释放回空闲池。PTE 状态在提交 I/O 时已切换为 PSSwapped，
	// 这里只做帧回收（写回期间该帧不可被再次选中，Writeback 位保证）。
	frame := r.Frame
	if frame >= 0 && e.Frames[frame].Writeback {
		e.Frames[frame].Writeback = false
		e.Frames[frame].Free = true
		e.Frames[frame].content = nil
		e.Frames[frame].Refs = 0
		e.Frames[frame].Owner = -1
		e.freeFrames = append(e.freeFrames, frame)
	}
	pte.Writeback = false
	e.wakeWaiters()
}

func (e *Engine) finishGuestWrite(vm *VM, v *VCPU, pte *PTE, r *IORequest) {
	// 客户机自换盘写完成：此刻才释放帧并把 PTE 切到 PSGuestSwap。
	// 排队期间帧由 Writeback 位锁定，不会被其他缺页/回收复用。
	frame := r.Frame
	if frame >= 0 && e.Frames[frame].Writeback {
		e.Frames[frame].Writeback = false
		e.Frames[frame].Free = true
		e.Frames[frame].content = nil
		e.Frames[frame].Refs = 0
		e.Frames[frame].Owner = -1
		e.freeFrames = append(e.freeFrames, frame)
	}
	pte.Writeback = false
	pte.Frame = -1
	pte.State = PSGuestSwap
	pte.GuestSlot = r.GuestSlot
	e.wake(v)
	e.scheduleNext(v)
}

// wakeWaiters 帧回收后唤醒等帧 vCPU（通过它们的重试事件自然生效，这里只做日志）。
func (e *Engine) wakeWaiters() {
	e.push(&Event{At: e.Now + 1, Kind: EvFrameFreed})
}

func (e *Engine) describe(vm *VM) string { return fmt.Sprintf("vm%d/%s", vm.ID, vm.Name) }
