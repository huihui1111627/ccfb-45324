package sim

// TierStall 一档虚拟机的停顿汇总。
type TierStall struct {
	Tier         string `json:"tier"`
	VMs          int    `json:"vms"`
	VCPUs        int    `json:"vcpus"`
	StallSwap    int64  `json:"stallSwap"`
	StallCow     int64  `json:"stallCow"`
	StallIO      int64  `json:"stallIo"`
	StallAlloc   int64  `json:"stallAlloc"`
	StallBalloon int64  `json:"stallBalloon"`
	StallTotal   int64  `json:"stallTotal"`
	// StallDisk 磁盘类停顿（换入 + 客户机盘 I/O + 等帧）：真正反映“卡死”，
	// 气球/COW 属于廉价管理开销，单独列示，避免两类成本混在一起误导对比。
	StallDisk    int64 `json:"stallDisk"`
	StallMgmt    int64 `json:"stallMgmt"`
	MaxVCPUStall int64 `json:"maxVcpuStall"`
}

// Report 一次完整模拟运行的统计报告。
type Report struct {
	Mode         string      `json:"mode"`
	Seed         uint64      `json:"seed"`
	Ticks        int64       `json:"ticks"`
	HostFrames   int         `json:"hostFrames"`
	BookedPages  int         `json:"bookedPages"`
	Overcommit   float64     `json:"overcommit"`
	Host         HostStat    `json:"host"`
	VMs          []VMReport  `json:"vms"`
	TierStalls   []TierStall `json:"tierStalls"`
	FreeFrames   int         `json:"freeFrames"`
	SwapUsed     int         `json:"swapUsed"`
	InvariantOK  bool        `json:"invariantOk"`
	KsmBudgetHit int64       `json:"ksmBudgetHit"`
}

// VMReport 单台 VM 的对外统计视图。
type VMReport struct {
	ID             int     `json:"id"`
	Name           string  `json:"name"`
	Tier           string  `json:"tier"`
	VCPUs          int     `json:"vcpus"`
	BookedPages    int     `json:"bookedPages"`
	ResidentPages  int     `json:"residentPages"`
	SharedPages    int     `json:"sharedPages"`
	SwappedPages   int     `json:"swappedPages"`
	BalloonPages   int     `json:"balloonPages"`
	GuestSwapPages int     `json:"guestSwapPages"`
	HugeTotal      int     `json:"hugeTotal"`
	HugeSplit      int     `json:"hugeSplit"`
	Stats          VMStats `json:"stats"`
	StallTotal     int64   `json:"stallTotal"`
}

func (e *Engine) residentOf(vm *VM) (resident, shared, swapped, balloon, guest int) {
	for _, pte := range vm.PTEs {
		switch pte.State {
		case PSPresent:
			resident++
			if e.Frames[pte.Frame].Refs > 1 {
				shared++
			}
		case PSSwapped:
			swapped++
		case PSBalloon:
			balloon++
		case PSGuestSwap:
			guest++
		}
	}
	return
}

// BuildReport 生成汇总报告并做不变量终检。
func (e *Engine) BuildReport() Report {
	r := Report{
		Mode: e.Mode.String(), Seed: e.Cfg.Seed, Ticks: e.Now,
		HostFrames: e.Cfg.HostFrames, Host: e.HostStat,
		FreeFrames: e.freeFrameCount(), SwapUsed: e.Cfg.SwapFrames - e.freeSwapCount(),
		InvariantOK: true,
	}
	booked := 0
	tierAgg := map[string]*TierStall{}
	for _, vm := range e.VMs {
		booked += len(vm.PTEs)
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
			ag, ok := tierAgg[vm.Tier.Name]
			if !ok {
				ag = &TierStall{Tier: vm.Tier.Name}
				tierAgg[vm.Tier.Name] = ag
			}
			ag.StallSwap += v.StallSwap
			ag.StallCow += v.StallCow
			ag.StallIO += v.StallIO
			ag.StallAlloc += v.StallAlloc
			ag.StallBalloon += v.StallBalloon
			ag.StallTotal += v.StallTime
			if v.StallTime > ag.MaxVCPUStall {
				ag.MaxVCPUStall = v.StallTime
			}
		}
		r.VMs = append(r.VMs, vr)
	}
	r.BookedPages = booked
	r.Overcommit = float64(booked) / float64(e.Cfg.HostFrames)
	for _, t := range DefaultTiers() {
		if ag, ok := tierAgg[t.Name]; ok {
			ag.VMs = countTier(e, t.Name)
			ag.VCPUs = ag.VMs * t.VCPUs
			ag.StallDisk = ag.StallSwap + ag.StallIO + ag.StallAlloc
			ag.StallMgmt = ag.StallCow + ag.StallBalloon
			r.TierStalls = append(r.TierStalls, *ag)
		}
	}
	r.InvariantOK = e.verifyInvariant()
	return r
}

// verifyInvariant 终检：所有驻留/换出页内容必须等于属主最后写入值。
func (e *Engine) verifyInvariant() bool {
	if !e.verify {
		return true
	}
	for _, vm := range e.VMs {
		for vpn, pte := range vm.PTEs {
			want, ok := e.lastWritten[vm.ID][vpn]
			if !ok {
				continue // 从未写过的页不校验
			}
			if pte.State == PSAlloc || pte.State == PSFree || pte.State == PSBalloon {
				continue
			}
			got := e.contentOf(vm, pte)
			if string(got) != string(want) {
				return false
			}
		}
	}
	return true
}
