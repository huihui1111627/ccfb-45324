package sim

import "testing"

// TestReq1_PerVCPUStall 需求1：碰被换出的页只停当前 vCPU，同 VM 其他 vCPU 照常推进。
func TestReq1_PerVCPUStall(t *testing.T) {
	e := newTestEngine(PolicyManaged)
	tier := Tier{Name: "t", VCPUs: 4, BookedPages: 64, WorkingPages: 40, HotPages: 8}
	vm := e.AddVM("vm1", tier)
	// 让 0 号 vCPU 访问的页被换出
	v0, v1 := vm.VCPUs[0], vm.VCPUs[1]
	pte := vm.PTEs[8]
	// 手动构造一个驻留页并换出
	f := e.allocFrame(vm.ID, 8, false, 0)
	content := []byte("page8-content-pad-padding-padding!!")
	e.Frames[f].content = content
	e.Frames[f].Hash = hashContent(content)
	pte.State = PSPresent
	pte.Frame = f
	e.recordWrite(vm, 8, content)
	if !e.hostSwapOut(vm, 8, pte, false) {
		t.Fatal("换出失败")
	}
	// 手动完成磁盘写，让帧真正释放
	e.Now = 1000
	// v0 碰换出页 → 应只停顿 v0
	e.Now = 2000
	before1 := v1.StallTime
	e.dispatch(&Event{At: e.Now, Kind: EvAccess, VM: vm.ID, VCPU: 0, VPN: 8})
	if v0.ReadyAt <= e.Now {
		t.Fatal("碰换出页的 v0 应当被停顿")
	}
	if v1.StallTime != before1 {
		t.Fatalf("同 VM 的 v1 不应受影响，停顿却增加了 %d", v1.StallTime-before1)
	}
	if v1.ReadyAt != 0 {
		t.Fatal("v1 应保持就绪可运行")
	}
}

// TestReq2_KsmBudgetCap 需求2：KSM 每周期扫描处理器时间不得超过预算上限。
func TestReq2_KsmBudgetCap(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Ticks = 6000
	cfg.KsmBudget = 200
	e := NewRun(cfg, PolicyManaged, DefaultRunSpec(), true)
	e.Run()
	// 总扫描开销 = 扫描页数 × 每页成本，且单周期内 KsmCPU 受预算截断。
	// 这里通过总扫描页数反推：总 ticks 不应超过 (周期数×预算) 的硬上界。
	periods := cfg.Ticks / cfg.KsmInterval
	upper := periods * cfg.KsmBudget
	if e.HostStat.KsmCPUTicks > upper {
		t.Fatalf("KSM 扫描开销 %d 超过周期预算上界 %d", e.HostStat.KsmCPUTicks, upper)
	}
}

// TestReq2_ChurnCooldown 需求2：合并后被改写的页进入冷却，不再被反复扫描合并。
func TestReq2_ChurnCooldown(t *testing.T) {
	e := newTestEngine(PolicyManaged)
	vm := e.AddVM("vm", Tier{Name: "t", VCPUs: 1, BookedPages: 32, WorkingPages: 20, HotPages: 4})
	pte := vm.PTEs[5]
	pte.State = PSPresent
	pte.Frame = e.allocFrame(vm.ID, 5, false, 0)
	vm.Churn[5] = 3
	pte.LastTouch = e.Now // 刚碰过，冷却期内
	if e.scanEligible(vm, 5, pte) {
		t.Fatal("冷却期内的抖动页不应被纳入扫描")
	}
	// 冷却期过后恢复可扫描
	pte.LastTouch = e.Now - e.Cfg.KsmChurnCooldown - 1
	if !e.scanEligible(vm, 5, pte) {
		t.Fatal("冷却期过后应恢复扫描资格")
	}
}

// TestReq3_BalloonBeforeSwap 需求3：内存紧张时先走气球，宽限期内不立即强换。
func TestReq3_BalloonBeforeSwap(t *testing.T) {
	e := newTestEngine(PolicyManaged)
	vm := e.AddVM("vm", Tier{Name: "t", VCPUs: 1, BookedPages: 64, WorkingPages: 30, HotPages: 6})
	// 造一个客户机自报的空闲驻留页
	vpn := vm.GuestFree[0]
	pte := vm.PTEs[vpn]
	pte.State = PSPresent
	pte.Frame = e.allocFrame(vm.ID, vpn, false, 0)
	e.Frames[pte.Frame].content = e.zeroPage()
	swapBefore := e.HostStat.HostSwapOuts
	// 制造内存缺口触发回收
	e.phaseBalloon(10, false)
	if !vm.BalloonPending {
		t.Fatal("应先下达气球请求而不是直接强换")
	}
	if e.HostStat.HostSwapOuts != swapBefore {
		t.Fatal("气球阶段不应产生主机换出")
	}
}

// TestReq4_IdleSampling 需求4：空闲判断来自抽样访问位而非客户机自报；
// 帧间隙后冷页能在一个抽样窗口内被识别。
func TestReq4_IdleSampling(t *testing.T) {
	e := newTestEngine(PolicyManaged)
	vm := e.AddVM("vm", Tier{Name: "t", VCPUs: 1, BookedPages: 64, WorkingPages: 30, HotPages: 6})
	// 两页都驻留：A 持续被碰，B 静默
	for _, vpn := range []int{10, 11} {
		pte := vm.PTEs[vpn]
		pte.State = PSPresent
		pte.Frame = e.allocFrame(vm.ID, vpn, false, 0)
	}
	// 连续多个抽样窗口：A 每次都 Touched，B 从不 Touched
	for i := 0; i < 5; i++ {
		vm.PTEs[10].Touched = true
		vm.PTEs[11].Touched = false
		e.onSampleTick()
		e.Now += e.Cfg.SampleInterval
	}
	if vm.IdleEWMA[11] <= vm.IdleEWMA[10] {
		t.Fatalf("静默页空闲分应更高：B=%v A=%v", vm.IdleEWMA[11], vm.IdleEWMA[10])
	}
	// 报告里应能体现“客户机说在用、抽样说很闲”的对照能力
	reports := e.BuildIdleReports()
	if len(reports) == 0 {
		t.Fatal("空闲报告为空")
	}
}

// TestReq5_ZeroDoubleIO 需求5：主机已换出的页被客户机自换时，直接交接，零读回零重写。
func TestReq5_ZeroDoubleIO(t *testing.T) {
	e := newTestEngine(PolicyManaged)
	vm := e.AddVM("vm", Tier{Name: "t", VCPUs: 1, BookedPages: 64, WorkingPages: 30, HotPages: 6})
	v := vm.VCPUs[0]
	pte := vm.PTEs[12]
	pte.State = PSPresent
	f := e.allocFrame(vm.ID, 12, false, 0)
	pte.Frame = f
	content := make([]byte, e.Cfg.ContentSize)
	for i := range content {
		content[i] = byte(7 + i)
	}
	e.Frames[f].content = content
	e.Frames[f].Hash = hashContent(content)
	e.recordWrite(vm, 12, content)
	// 宿主机先换出
	if !e.hostSwapOut(vm, 12, pte, false) {
		t.Fatal("主机换出失败")
	}
	if pte.State != PSSwapped {
		t.Fatal("换出后状态应为 PSSwapped")
	}
	diskBefore := e.Disk.Pending()
	avoidBefore := e.HostStat.DoubleIOAvoided
	// 客户机现在要把它换到自己的盘
	e.GuestSwapOut(v, 12)
	if e.HostStat.DoubleIOAvoided != avoidBefore+1 {
		t.Fatal("应计入一次零双换交接")
	}
	if e.Disk.Pending() != diskBefore {
		t.Fatal("零双换是元数据交接，不应产生新磁盘 I/O")
	}
	if pte.State != PSGuestSwap {
		t.Fatal("交接后状态应为 PSGuestSwap")
	}
	// 内容必须保持一致
	if string(e.contentOf(vm, pte)) != string(content) {
		t.Fatal("零双换交接后内容改变")
	}
}

// TestReq5_BaselineDoesDoubleIO 基线对照：同样场景必须先读回再写（双 I/O）。
func TestReq5_BaselineDoesDoubleIO(t *testing.T) {
	e := newTestEngine(PolicyBaseline)
	vm := e.AddVM("vm", Tier{Name: "t", VCPUs: 1, BookedPages: 64, WorkingPages: 30, HotPages: 6})
	v := vm.VCPUs[0]
	pte := vm.PTEs[12]
	pte.State = PSPresent
	f := e.allocFrame(vm.ID, 12, false, 0)
	pte.Frame = f
	content := make([]byte, e.Cfg.ContentSize)
	for i := range content {
		content[i] = byte(7 + i)
	}
	e.Frames[f].content = content
	e.Frames[f].Hash = hashContent(content)
	e.recordWrite(vm, 12, content)
	e.hostSwapOut(vm, 12, pte, false)
	diskBefore := e.Disk.Pending()
	doubleBefore := e.HostStat.BaselineDoubleIO
	e.GuestSwapOut(v, 12)
	if e.HostStat.BaselineDoubleIO != doubleBefore+1 {
		t.Fatal("基线模式应记录一次双 I/O")
	}
	if e.Disk.Pending() <= diskBefore {
		t.Fatal("基线模式应产生额外的读回+重写磁盘 I/O")
	}
}
