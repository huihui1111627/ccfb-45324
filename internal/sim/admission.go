package sim

// AdmissionPlan 新开一台 VM 的准入评估（需求7）。
type AdmissionPlan struct {
	RequestedPages int      `json:"requestedPages"` // 账面申请
	FreeNow        int      `json:"freeNow"`        // 当前空闲帧
	Balloonable    int      `json:"balloonable"`    // 气球可再要回（抽样冷的驻留页）
	Swappable      int      `json:"swappable"`      // 强换可腾出（受交换区余量约束）
	SharedSavings  int      `json:"sharedSavings"`  // KSM 预计可合并省下的帧
	SwapRoomLeft   int      `json:"swapRoomLeft"`
	Reclaimable    int      `json:"reclaimable"` // 真正能腾出来的总量
	Admitted       bool     `json:"admitted"`
	Shortfall      int      `json:"shortfall"` // 差多少页
	Blockers       []string `json:"blockers"`  // 卡在哪
}

// EvaluateAdmission 按“现在真正能腾出来的量”判断新 VM 放不放得下。
// 注意：账面数字不参与判断，只看空闲帧 + 可信回收路径的容量。
func (e *Engine) EvaluateAdmission(requested int) AdmissionPlan {
	p := AdmissionPlan{RequestedPages: requested, FreeNow: e.freeFrameCount(), SwapRoomLeft: e.freeSwapCount()}
	for _, vm := range e.VMs {
		for vpn, pte := range vm.PTEs {
			if pte.State != PSPresent || pte.Writeback {
				continue
			}
			if e.Frames[pte.Frame].Refs > 1 {
				continue
			}
			if vm.IdleEWMA[vpn] >= 1-e.Cfg.IdleColdThresh {
				p.Balloonable++
			}
		}
	}
	// KSM 预计收益：当前全机同哈希但尚未合并的私有页对数（保守估计）
	hashCount := map[uint64]int{}
	for _, vm := range e.VMs {
		for _, pte := range vm.PTEs {
			if pte.State == PSPresent && !pte.Writeback && e.Frames[pte.Frame].Refs == 1 {
				hashCount[pte.Hash]++
			}
		}
	}
	for _, n := range hashCount {
		if n > 1 {
			p.SharedSavings += n - 1
		}
	}
	// 强换受交换区余量限制
	p.Swappable = p.Balloonable
	if p.SwapRoomLeft < p.Swappable {
		p.Swappable = p.SwapRoomLeft
	}
	p.Reclaimable = p.FreeNow + p.Balloonable + p.Swappable + p.SharedSavings
	if p.Reclaimable >= requested {
		p.Admitted = true
		p.Blockers = []string{}
		return p
	}
	p.Shortfall = requested - p.Reclaimable
	p.Blockers = []string{
		"空闲物理帧不足（已扣除保留水位线）",
	}
	if p.SwapRoomLeft < p.Balloonable {
		p.Blockers = append(p.Blockers,
			"主机交换区余量不足：冷页虽多但没地方放，强换路径被截断")
	}
	if p.SharedSavings == 0 {
		p.Blockers = append(p.Blockers,
			"当前没有可合并的同内容页，KSM 无法再省出物理帧")
	}
	p.Blockers = append(p.Blockers,
		"所有候选回收页都在近期抽样窗口被真碰过，强行回收会引发换入风暴")
	return p
}

// TryAdmit 评估并真正创建 VM；放不下时返回 nil 和说明。
func (e *Engine) TryAdmit(name string, t Tier) (*VM, *AdmissionPlan) {
	plan := e.EvaluateAdmission(t.BookedPages)
	if !plan.Admitted {
		e.Warnf("准入拒绝 vm=%s 申请 %d 页，缺口 %d 页：%v",
			name, t.BookedPages, plan.Shortfall, plan.Blockers)
		return nil, &plan
	}
	vm := e.AddVM(name, t)
	e.Decisionf("准入通过 vm=%s 申请 %d 页（空闲 %d + 气球 %d + 强换 %d + 合并 %d）",
		name, t.BookedPages, plan.FreeNow, plan.Balloonable, plan.Swappable, plan.SharedSavings)
	return vm, &plan
}
