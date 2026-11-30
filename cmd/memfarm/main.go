package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"memfarm/internal/sim"
)

func main() {
	mode := flag.String("mode", "compare", "managed | baseline | compare")
	seed := flag.Uint64("seed", 20261201, "固定随机种子")
	ticks := flag.Int64("ticks", 20000, "模拟 tick 总数")
	hostFrames := flag.Int("frames", 4096, "宿主机物理帧数")
	out := flag.String("out", "", "报告输出 JSON 文件（可选）")
	flag.Parse()

	cfg := sim.DefaultConfig()
	cfg.Seed = *seed
	cfg.Ticks = *ticks
	cfg.HostFrames = *hostFrames
	spec := sim.DefaultRunSpec()

	switch *mode {
	case "managed", "baseline":
		m := sim.PolicyManaged
		if *mode == "baseline" {
			m = sim.PolicyBaseline
		}
		e := sim.NewRun(cfg, m, spec, true)
		e.Run()
		r := e.BuildReport()
		printReport(r)
		if *out != "" {
			writeJSON(*out, r)
		}
	case "compare":
		cmp, err := sim.RunComparison(cfg, spec, true)
		if err != nil {
			fmt.Fprintln(os.Stderr, "错误:", err)
			os.Exit(1)
		}
		printComparison(cmp)
		if *out != "" {
			writeJSON(*out, cmp)
		}
	default:
		fmt.Fprintln(os.Stderr, "未知模式:", *mode)
		os.Exit(2)
	}
}

func printReport(r sim.Report) {
	fmt.Printf("==== %s 模式 (seed=%d, ticks=%d) ====\n", r.Mode, r.Seed, r.Ticks)
	fmt.Printf("账面/物理 超分比: %.2fx  空闲帧: %d  交换区占用: %d/%d\n",
		r.Overcommit, r.FreeFrames, r.SwapUsed, r.HostFrames)
	h := r.Host
	fmt.Printf("主机换出: %d  主机换入: %d  KSM 扫描页: %d (CPU %d ticks) 合并: %d\n",
		h.HostSwapOuts, h.HostSwapIns, h.KsmPagesScanned, h.KsmCPUTicks, h.KsmMerges)
	fmt.Printf("气球交出: %d  零双换: %d  基线双I/O: %d  回收轮次: %d  大页决策: %d\n",
		h.BalloonInflated, h.DoubleIOAvoided, h.BaselineDoubleIO, h.ReclaimRuns, h.SplitDecisions)
	fmt.Println("-- 各档 vCPU 停顿 --")
	for _, t := range r.TierStalls {
		fmt.Printf("  %-13s vCPU=%2d 磁盘停顿=%8d 管理停顿=%8d (换入=%8d 客户机IO=%7d 气球=%6d COW=%5d) 单vCPU峰值=%8d\n",
			t.Tier, t.VCPUs, t.StallDisk, t.StallMgmt, t.StallSwap, t.StallIO, t.StallBalloon, t.StallCow, t.MaxVCPUStall)
	}
	fmt.Println("-- 每台 VM --")
	for _, vm := range r.VMs {
		fmt.Printf("  %-14s 账面=%4d 驻留=%4d 共享=%4d 主机换出=%4d 气球=%4d 客户机自换=%4d\n",
			vm.Name, vm.BookedPages, vm.ResidentPages, vm.SharedPages,
			vm.Stats.HostSwapOuts, vm.BalloonPages, vm.GuestSwapPages)
	}
	fmt.Printf("内容不变量: %v\n", r.InvariantOK)
}

func printComparison(c *sim.Comparison) {
	printReport(c.Baseline)
	fmt.Println()
	printReport(c.Managed)
	fmt.Println()
	m, b := c.Managed.Host, c.Baseline.Host
	fmt.Println("==== 对比（managed 相对 baseline）====")
	fmt.Printf("主机换出量   %8d -> %8d  (%.1f%%)\n",
		b.HostSwapOuts, m.HostSwapOuts, pctDelta(b.HostSwapOuts, m.HostSwapOuts))
	fmt.Printf("主机换入量   %8d -> %8d  (%.1f%%)\n",
		b.HostSwapIns, m.HostSwapIns, pctDelta(b.HostSwapIns, m.HostSwapIns))
	fmt.Printf("磁盘写时间   %8d -> %8d  (%.1f%%)\n",
		b.DiskWriteTicks, m.DiskWriteTicks, pctDelta(b.DiskWriteTicks, m.DiskWriteTicks))
	fmt.Printf("KSM 扫描开销 %8d -> %8d ticks（受每周期预算硬上限约束）\n",
		b.KsmCPUTicks, m.KsmCPUTicks)
	fmt.Println("各档 vCPU 磁盘类停顿（真正反映卡死；管理类停顿另列）:")
	for i := range c.Managed.TierStalls {
		mt, bt := c.Managed.TierStalls[i], c.Baseline.TierStalls[i]
		fmt.Printf("  %-13s 磁盘 %10d -> %10d  (%.1f%%)  管理 %8d -> %8d  单vCPU峰值 %d -> %d\n",
			mt.Tier, bt.StallDisk, mt.StallDisk, pctDelta(bt.StallDisk, mt.StallDisk),
			bt.StallMgmt, mt.StallMgmt, bt.MaxVCPUStall, mt.MaxVCPUStall)
	}
	fmt.Printf("零双换避免次数: %d   基线实际双 I/O 次数: %d\n",
		m.DoubleIOAvoided, b.BaselineDoubleIO)
}

func pctDelta(base, now int64) float64 {
	if base == 0 {
		return 0
	}
	return 100 * float64(now-base) / float64(base)
}

func writeJSON(path string, v any) {
	f, err := os.Create(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "写文件失败:", err)
		os.Exit(1)
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		fmt.Fprintln(os.Stderr, "编码失败:", err)
		os.Exit(1)
	}
	fmt.Println("JSON 报告已写入", path)
}
