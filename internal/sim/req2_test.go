package sim

import "testing"

// TestReq6_HugeSplitBasis 需求6：大页拆分必须有量化依据并记录，达不到阈值就保留。
func TestReq6_HugeSplitBasis(t *testing.T) {
	e := newTestEngine(PolicyManaged)
	vm := e.AddVM("vm", Tier{Name: "t", VCPUs: 1, BookedPages: 128, WorkingPages: 60, HotPages: 8})
	// 取一个未拆分的大页组
	var g *HugeGroup
	for _, hg := range vm.Huges {
		if !hg.Split {
			g = hg
			break
		}
	}
	if g == nil {
		t.Fatal("没有可用大页组")
	}
	// 让组内页驻留，但全机没有同哈希候选 → 共享份数 0 < 阈值，应保留
	for i := 0; i < g.Size; i++ {
		pte := vm.PTEs[g.Base+i]
		pte.State = PSPresent
		pte.Frame = e.allocFrame(vm.ID, g.Base+i, true, g.ID)
		e.Frames[pte.Frame].Hash = 1000 + uint64(i) // 各自唯一，无可共享对象
		pte.Hash = e.Frames[pte.Frame].Hash
	}
	byHash := map[uint64][]ksmLoc{}
	if e.considerSplit(vm, g, 0, byHash) {
		t.Fatal("无共享候选时不应拆分大页")
	}
	if g.Split {
		t.Fatal("大页应被保留")
	}
	if len(e.splitLog) == 0 {
		t.Fatal("保留决策也应记录依据")
	}
	last := e.splitLog[len(e.splitLog)-1]
	if last.Action != "keep" || last.Reason == "" {
		t.Fatalf("保留决策依据不完整: %+v", last)
	}
}

// TestReq6_HugeSplitWhenGainSufficient 共享份数达标时应拆分并记录收益。
func TestReq6_HugeSplitGainSufficient(t *testing.T) {
	e := newTestEngine(PolicyManaged)
	vm := e.AddVM("vm", Tier{Name: "t", VCPUs: 1, BookedPages: 128, WorkingPages: 60, HotPages: 8})
	other := e.AddVM("other", Tier{Name: "t", VCPUs: 1, BookedPages: 128, WorkingPages: 60, HotPages: 8})
	var g *HugeGroup
	for _, hg := range vm.Huges {
		if !hg.Split {
			g = hg
			break
		}
	}
	// 组内页与 other 的页同哈希，制造足够共享候选
	byHash := map[uint64][]ksmLoc{}
	for i := 0; i < g.Size; i++ {
		pte := vm.PTEs[g.Base+i]
		pte.State = PSPresent
		pte.Frame = e.allocFrame(vm.ID, g.Base+i, true, g.ID)
		h := uint64(5000 + i)
		e.Frames[pte.Frame].Hash = h
		pte.Hash = h
		// other 上的同哈希驻留页
		opte := other.PTEs[g.Base+i]
		opte.State = PSPresent
		opte.Frame = e.allocFrame(other.ID, g.Base+i, false, 0)
		e.Frames[opte.Frame].Hash = h
		opte.Hash = h
		byHash[h] = append(byHash[h], ksmLoc{other.ID, g.Base + i})
	}
	if !e.considerSplit(vm, g, 0, byHash) {
		t.Fatal("共享份数达标时应拆分大页")
	}
	if !g.Split {
		t.Fatal("大页组应被标记为已拆分")
	}
	last := e.splitLog[len(e.splitLog)-1]
	if last.Action != "split" || last.SharedWith < e.Cfg.SplitGain {
		t.Fatalf("拆分依据不足: %+v", last)
	}
}

// TestReq7_AdmissionAccepted 需求7：可腾出量足够时准入通过。
func TestReq7_AdmissionAccepted(t *testing.T) {
	e := newTestEngine(PolicyManaged)
	e.AddVM("a", Tier{Name: "t", VCPUs: 1, BookedPages: 32, WorkingPages: 16, HotPages: 4})
	plan := e.EvaluateAdmission(16)
	if !plan.Admitted {
		t.Fatalf("空闲充足却拒绝准入: %+v", plan)
	}
}

// TestReq7_AdmissionRejectedExplainsShortfall 放不下时必须说清差多少、卡在哪。
func TestReq7_AdmissionRejectedExplainsShortfall(t *testing.T) {
	cfg := DefaultConfig()
	cfg.HostFrames = 64
	cfg.SwapFrames = 8
	cfg.Ticks = 1000
	e := NewEngine(cfg, PolicyManaged, true)
	// 占满绝大部分物理帧
	for i := 0; i < 60; i++ {
		vm := e.AddVM("fill", Tier{Name: "t", VCPUs: 1, BookedPages: 1, WorkingPages: 1, HotPages: 1})
		pte := vm.PTEs[0]
		pte.State = PSPresent
		pte.Frame = e.allocFrame(vm.ID, 0, false, 0)
	}
	plan := e.EvaluateAdmission(500)
	if plan.Admitted {
		t.Fatal("物理资源严重不足时不应准入")
	}
	if plan.Shortfall <= 0 {
		t.Fatal("应给出明确缺口页数")
	}
	if len(plan.Blockers) == 0 {
		t.Fatal("应说明卡在哪")
	}
}

// TestReq7_TryAdmitCreatesVM 准入通过后确实创建 VM，拒绝时返回 nil。
func TestReq7_TryAdmit(t *testing.T) {
	e := newTestEngine(PolicyManaged)
	ok, _ := e.TryAdmit("new", Tier{Name: "t", VCPUs: 1, BookedPages: 16, WorkingPages: 8, HotPages: 4})
	if ok == nil {
		t.Fatal("应准入并创建 VM")
	}
	bad, plan := e.TryAdmit("huge", Tier{Name: "t", VCPUs: 1, BookedPages: 999999, WorkingPages: 1, HotPages: 1})
	if bad != nil || plan.Admitted {
		t.Fatal("超大申请应被拒绝")
	}
}
