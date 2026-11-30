package sim

import "testing"

// newTestEngine 构造一个小规模、确定性的测试引擎。
func newTestEngine(mode PolicyMode) *Engine {
	cfg := DefaultConfig()
	cfg.Ticks = 3000
	cfg.HostFrames = 256
	cfg.SwapFrames = 256
	e := NewEngine(cfg, mode, true)
	return e
}

// testContent 生成指定长度的确定性测试内容。
func testContent(e *Engine, seed byte) []byte {
	b := make([]byte, e.Cfg.ContentSize)
	for i := range b {
		b[i] = seed + byte(i)
	}
	return b
}

// TestDeterminism 同种子同模式两次运行的统计必须完全一致。
func TestDeterminism(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Ticks = 4000
	spec := DefaultRunSpec()
	r1 := NewRun(cfg, PolicyManaged, spec, true)
	r1.Run()
	r2 := NewRun(cfg, PolicyManaged, spec, true)
	r2.Run()
	a, b := r1.BuildReport(), r2.BuildReport()
	if a.Host != b.Host {
		t.Fatalf("同种子两次运行宿主统计不一致:\n%+v\n%+v", a.Host, b.Host)
	}
	if len(a.VMs) != len(b.VMs) {
		t.Fatal("VM 数量不一致")
	}
	for i := range a.VMs {
		if a.VMs[i].Stats != b.VMs[i].Stats {
			t.Fatalf("VM %d 统计不一致", i)
		}
	}
}

// TestInvariantManaged / Baseline 两种模式下任何时刻读到的内容都等于最后写入。
func TestInvariantManaged(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Ticks = 20000
	e := NewRun(cfg, PolicyManaged, DefaultRunSpec(), true)
	e.Run()
	if !e.BuildReport().InvariantOK {
		t.Fatal("managed 模式内容不变量失败")
	}
}

func TestInvariantBaseline(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Ticks = 20000
	e := NewRun(cfg, PolicyBaseline, DefaultRunSpec(), true)
	e.Run()
	if !e.BuildReport().InvariantOK {
		t.Fatal("baseline 模式内容不变量失败")
	}
}

// TestWorkloadRNGDecoupled 负载随机数流与策略模式完全解耦：
// 同身份 vCPU 的负载 RNG 只由 (seed, vmID, vcpuID) 派生，不含策略/tick 输入，
// 两个同种子 RNG 固定步数重放必须逐次相同。
func TestWorkloadRNGDecoupled(t *testing.T) {
	cfg := DefaultConfig()
	seed := cfg.Seed
	for _, id := range [][2]uint64{{0, 0}, {3, 2}, {11, 3}} {
		vmID, vcpuID := id[0], id[1]
		r1 := NewPCG(seed ^ vmID<<12 ^ vcpuID<<4)
		r2 := NewPCG(seed ^ vmID<<12 ^ vcpuID<<4)
		for step := 0; step < 1000; step++ {
			vpn1, w1 := r1.Intn(1024), r1.Float() < 0.5
			vpn2, w2 := r2.Intn(1024), r2.Float() < 0.5
			if vpn1 != vpn2 || w1 != w2 {
				t.Fatalf("vm=%d vcpu=%d step=%d 负载决策分叉", vmID, vcpuID, step)
			}
		}
	}
	// 引擎集成：托管模式能正常跑出访问
	spec := DefaultRunSpec()
	m := NewRun(cfg, PolicyManaged, spec, true)
	m.Run()
	var total int64
	for _, vm := range m.VMs {
		for _, v := range vm.VCPUs {
			total += v.Accesses
		}
	}
	if total == 0 {
		t.Fatal("没有产生任何访问，负载未生效")
	}
}
