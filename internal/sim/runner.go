package sim

import "fmt"

// RunSpec 一次模拟的 VM 档位展开清单。
type RunSpec struct {
	Tiers []Tier
	Count map[string]int // 每档开几台
}

// DefaultRunSpec 赶片夜晚：12 台 VM，账面内存约为物理内存的 2.5 倍。
func DefaultRunSpec() RunSpec {
	return RunSpec{
		Tiers: DefaultTiers(),
		Count: map[string]int{
			"heavy-render": 4,
			"compositor":   5,
			"light-aux":    3,
		},
	}
}

func (s RunSpec) expand() []Tier {
	var out []Tier
	for _, t := range s.Tiers {
		for i := 0; i < s.Count[t.Name]; i++ {
			out = append(out, t)
		}
	}
	return out
}

// NewRun 用给定策略模式新建一台引擎并布好同一套负载。
// 两种模式必须传入完全相同的 Config（含 Seed），访问序列才逐次一致。
func NewRun(cfg Config, mode PolicyMode, spec RunSpec, verify bool) *Engine {
	e := NewEngine(cfg, mode, verify)
	wl := NewWorkload(e)
	wl.Bootstrap(spec.expand())
	return e
}

// Comparison 双模式对比结果。
type Comparison struct {
	Managed  Report `json:"managed"`
	Baseline Report `json:"baseline"`
}

// RunComparison 同种子跑两遍并返回对比报告。verify 打开内容不变量校验。
func RunComparison(cfg Config, spec RunSpec, verify bool) (*Comparison, error) {
	managed := NewRun(cfg, PolicyManaged, spec, verify)
	managed.Run()
	baseline := NewRun(cfg, PolicyBaseline, spec, verify)
	baseline.Run()
	mr := managed.BuildReport()
	br := baseline.BuildReport()
	if verify && (!mr.InvariantOK || !br.InvariantOK) {
		return nil, fmt.Errorf("内容不变量校验失败 managed=%v baseline=%v", mr.InvariantOK, br.InvariantOK)
	}
	return &Comparison{Managed: mr, Baseline: br}, nil
}
