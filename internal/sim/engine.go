package sim

// Run 推进模拟直到 Ticks 耗尽或事件清空。单线程、确定性。
func (e *Engine) Run() {
	for {
		ev := e.pop()
		if ev == nil {
			return
		}
		if ev.At > e.Cfg.Ticks {
			return
		}
		e.Now = ev.At
		// 需求1：停顿只作用于发起访问的那个 vCPU。事件到达时若它仍未就绪，
		// 重新排到 ReadyAt —— 同 VM 的其他 vCPU 事件不受任何影响照常执行。
		if ev.Kind == EvAccess || ev.Kind == EvWakeup {
			if v := e.vcpu(ev.VM, ev.VCPU); v != nil && v.ReadyAt > ev.At {
				ev.At = v.ReadyAt
				ev.Kind = EvWakeup
				e.push(ev)
				continue
			}
		}
		e.dispatch(ev)
		if e.stopped {
			return
		}
	}
}

func (e *Engine) Stop() { e.stopped = true }

// AdvanceTo 推进事件循环直到到达目标 tick（网页单步/播放用）。
// 与 Run 共享同一套确定性事件处理，只是用临时截止时间替代总 Ticks。
func (e *Engine) AdvanceTo(target int64) {
	if target > e.Cfg.Ticks {
		target = e.Cfg.Ticks
	}
	for {
		ev := e.pop()
		if ev == nil || ev.At > target {
			if ev != nil {
				// 事件未到期，放回堆顶等下次步进
				e.pushFront(ev)
			}
			return
		}
		e.Now = ev.At
		if ev.Kind == EvAccess || ev.Kind == EvWakeup {
			if v := e.vcpu(ev.VM, ev.VCPU); v != nil && v.ReadyAt > ev.At {
				ev.At = v.ReadyAt
				ev.Kind = EvWakeup
				e.push(ev)
				continue
			}
		}
		e.dispatch(ev)
		if e.stopped {
			return
		}
	}
}

// pushFront 把一个已弹出但未到期的事件放回（它本就是堆顶，直接 push 即可）。
func (e *Engine) pushFront(ev *Event) { e.push(ev) }

func (e *Engine) schedulePeriodic() {
	for at := e.Cfg.ReclaimInterval; at < e.Cfg.Ticks; at += e.Cfg.ReclaimInterval {
		e.push(&Event{At: at, Kind: EvReclaim})
	}
	if e.Mode == PolicyManaged {
		for at := e.Cfg.BalloonInterval; at < e.Cfg.Ticks; at += e.Cfg.BalloonInterval {
			e.push(&Event{At: at, Kind: EvBalloon})
		}
		for at := e.Cfg.KsmInterval; at < e.Cfg.Ticks; at += e.Cfg.KsmInterval {
			e.push(&Event{At: at, Kind: EvKsm})
		}
		for at := e.Cfg.SampleInterval; at < e.Cfg.Ticks; at += e.Cfg.SampleInterval {
			e.push(&Event{At: at, Kind: EvSample})
		}
	}
}

func (e *Engine) dispatch(ev *Event) {
	switch ev.Kind {
	case EvAccess, EvWakeup:
		e.onAccess(ev)
	case EvIOComplete:
		e.onIOComplete(ev)
	case EvReclaim:
		e.onReclaim()
	case EvBalloon:
		e.onBalloonTick()
	case EvKsm:
		e.onKsmTick()
	case EvSample:
		e.onSampleTick()
	case EvFrameFreed:
		// 帧释放已在 IO 完成路径内直接唤醒等待者，此事件仅作水位线提示
	}
}

func (e *Engine) vcpu(vmID, vcpuID int) *VCPU {
	if vmID < 0 || vmID >= len(e.VMs) {
		return nil
	}
	vm := e.VMs[vmID]
	if vcpuID < 0 || vcpuID >= len(vm.VCPUs) {
		return nil
	}
	return vm.VCPUs[vcpuID]
}

func (e *Engine) vm(id int) *VM {
	if id < 0 || id >= len(e.VMs) {
		return nil
	}
	return e.VMs[id]
}

// stall 只挂当前 vCPU（需求1），并按原因累计停顿时间。
func (e *Engine) stall(v *VCPU, ticks int64, kind StallKind) {
	v.ReadyAt = e.Now + ticks
	v.Stall = kind
	v.StallTime += ticks
	switch kind {
	case StallSwapIn:
		v.StallSwap += ticks
	case StallCow:
		v.StallCow += ticks
	case StallGuestIO:
		v.StallIO += ticks
	case StallNoFrame:
		v.StallAlloc += ticks
	case StallBalloon:
		v.StallBalloon += ticks
	}
}

func (e *Engine) wake(v *VCPU) {
	v.Stall = StallNone
	v.ReadyAt = e.Now
}
