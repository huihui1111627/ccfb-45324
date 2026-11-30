package sim

// PageView 单条页表项的网页视图。
type PageView struct {
	VPN       int     `json:"vpn"`
	State     string  `json:"state"`
	Frame     int     `json:"frame"`
	SwapSlot  int     `json:"swapSlot"`
	GuestSlot int     `json:"guestSlot"`
	Shared    bool    `json:"shared"`
	Refs      int     `json:"refs"`
	Huge      bool    `json:"huge"`
	HugeSplit bool    `json:"hugeSplit"`
	HugeID    int     `json:"hugeId"`
	Idle      float64 `json:"idle"`
	LastTouch int64   `json:"lastTouch"`
}

// FrameView 物理帧视图。
type FrameView struct {
	Frame     int  `json:"frame"`
	Free      bool `json:"free"`
	Owner     int  `json:"owner"`
	VPN       int  `json:"vpn"`
	Refs      int  `json:"refs"`
	Shared    bool `json:"shared"`
	Huge      bool `json:"huge"`
	Writeback bool `json:"writeback"`
}

// SharedGroup 一个被多台 VM 共用的物理帧。
type SharedGroup struct {
	Frame  int      `json:"frame"`
	Refs   int      `json:"refs"`
	Owners []string `json:"owners"`
	Hash   uint64   `json:"hash"`
}

// HugeView 大页组视图（含拆分依据）。
type HugeView struct {
	ID        int     `json:"id"`
	VM        string  `json:"vm"`
	Base      int     `json:"base"`
	Size      int     `json:"size"`
	Split     bool    `json:"split"`
	SplitTick int64   `json:"splitTick"`
	Reason    string  `json:"reason"`
	Gain      int     `json:"gain"`
	HotScore  float64 `json:"hotScore"`
}

// Snapshot 网页一次轮询的完整数据。
type Snapshot struct {
	Tick         int64         `json:"tick"`
	TicksTotal   int64         `json:"ticksTotal"`
	Mode         string        `json:"mode"`
	HostFrames   int           `json:"hostFrames"`
	FreeFrames   int           `json:"freeFrames"`
	UsedFrames   int           `json:"usedFrames"`
	SharedFrames int           `json:"sharedFrames"`
	Writeback    int           `json:"writeback"`
	SwapTotal    int           `json:"swapTotal"`
	SwapUsed     int           `json:"swapUsed"`
	WarnFree     int           `json:"warnFree"`
	HighFree     int           `json:"highFree"`
	VMs          []VMReport    `json:"vms"`
	Frames       []FrameView   `json:"frames"`
	SharedGroups []SharedGroup `json:"sharedGroups"`
	Huges        []HugeView    `json:"huges"`
	SplitBasis   []SplitBasis  `json:"splitBasis"`
	IdleReports  []IdleReport  `json:"idleReports"`
	Logs         []LogEntry    `json:"logs"`
	HostStat     HostStat      `json:"hostStat"`
	DiskPending  int           `json:"diskPending"`
}

func stateName(s PageState) string {
	switch s {
	case PSPresent:
		return "present"
	case PSSwapped:
		return "swapped"
	case PSBalloon:
		return "balloon"
	case PSGuestSwap:
		return "guest-swap"
	case PSFree:
		return "free"
	default:
		return "alloc"
	}
}

// Snapshot 构建当前全量快照。pageLimit 控制单 VM 返回的页表条数（0=全量）。
func (e *Engine) Snapshot() *Snapshot {
	s := &Snapshot{
		Tick: e.Now, TicksTotal: e.Cfg.Ticks, Mode: e.Mode.String(),
		HostFrames: e.Cfg.HostFrames, FreeFrames: e.freeFrameCount(),
		SwapTotal: e.Cfg.SwapFrames, SwapUsed: e.Cfg.SwapFrames - e.freeSwapCount(),
		WarnFree: e.warnFree(), HighFree: e.highFree(),
		Logs:     append([]LogEntry(nil), e.Log.Entries...),
		HostStat: e.HostStat, DiskPending: e.Disk.Pending(),
		SplitBasis:  append([]SplitBasis(nil), e.splitLog...),
		IdleReports: e.BuildIdleReports(),
	}
	ownerLabels := map[int][]string{}
	for fi, fr := range e.Frames {
		fv := FrameView{
			Frame: fi, Free: fr.Free, Owner: fr.Owner, VPN: fr.FirstVPN,
			Refs: fr.Refs, Shared: fr.Refs > 1, Huge: fr.Huge, Writeback: fr.Writeback,
		}
		if !fr.Free {
			s.UsedFrames++
		}
		if fr.Writeback {
			s.Writeback++
		}
		if fr.Refs > 1 {
			s.SharedFrames++
		}
		s.Frames = append(s.Frames, fv)
	}
	for _, vm := range e.VMs {
		s.VMs = append(s.VMs, e.vmReport(vm))
		for _, g := range vm.Huges {
			s.Huges = append(s.Huges, HugeView{
				ID: g.ID, VM: vm.Name, Base: g.Base, Size: g.Size, Split: g.Split,
				SplitTick: g.SplitTick, Reason: g.SplitReason, Gain: g.SplitGain, HotScore: g.SplitHot,
			})
		}
		for _, pte := range vm.PTEs {
			if pte.State == PSPresent && e.Frames[pte.Frame].Refs > 1 {
				label := vm.Name
				ownerLabels[pte.Frame] = append(ownerLabels[pte.Frame], label)
			}
		}
	}
	for frame, owners := range ownerLabels {
		s.SharedGroups = append(s.SharedGroups, SharedGroup{
			Frame: frame, Refs: e.Frames[frame].Refs, Owners: owners, Hash: e.Frames[frame].Hash,
		})
	}
	// 切片归一化为空数组，避免 JSON 输出 null 导致前端 .map 报错
	if s.SharedGroups == nil {
		s.SharedGroups = []SharedGroup{}
	}
	if s.Huges == nil {
		s.Huges = []HugeView{}
	}
	if s.SplitBasis == nil {
		s.SplitBasis = []SplitBasis{}
	}
	if s.Logs == nil {
		s.Logs = []LogEntry{}
	}
	return s
}

func (e *Engine) vmReport(vm *VM) VMReport {
	resident, shared, swapped, balloon, guest := e.residentOf(vm)
	split := 0
	for _, g := range vm.Huges {
		if g.Split {
			split++
		}
	}
	vr := VMReport{
		ID: vm.ID, Name: vm.Name, Tier: vm.Tier.Name, VCPUs: len(vm.VCPUs),
		BookedPages: len(vm.PTEs), ResidentPages: resident, SharedPages: shared,
		SwappedPages: swapped, BalloonPages: balloon, GuestSwapPages: guest,
		HugeTotal: len(vm.Huges), HugeSplit: split, Stats: vm.Stats,
	}
	for _, v := range vm.VCPUs {
		vr.StallTotal += v.StallTime
	}
	return vr
}

// VMPages 返回一台 VM 的页表视图（网页分页用）。
func (e *Engine) VMPages(vmID, offset, limit int) []PageView {
	vm := e.vm(vmID)
	if vm == nil {
		return nil
	}
	if offset >= len(vm.PTEs) {
		return nil
	}
	end := offset + limit
	if limit <= 0 || end > len(vm.PTEs) {
		end = len(vm.PTEs)
	}
	out := make([]PageView, 0, end-offset)
	for vpn := offset; vpn < end; vpn++ {
		pte := vm.PTEs[vpn]
		pv := PageView{
			VPN: vpn, State: stateName(pte.State), Frame: pte.Frame,
			SwapSlot: pte.SwapSlot, GuestSlot: pte.GuestSlot,
			Idle: vm.IdleEWMA[vpn], LastTouch: pte.LastTouch,
		}
		if pte.Huge != nil {
			pv.Huge = true
			pv.HugeSplit = pte.Huge.Split
			pv.HugeID = pte.Huge.ID
		}
		if pte.State == PSPresent {
			fr := e.Frames[pte.Frame]
			pv.Refs = fr.Refs
			pv.Shared = fr.Refs > 1
		}
		out = append(out, pv)
	}
	return out
}
