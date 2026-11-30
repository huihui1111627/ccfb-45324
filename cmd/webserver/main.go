package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"

	"memfarm/internal/sim"
	"memfarm/internal/web"
)

func main() {
	addr := flag.String("addr", ":8080", "HTTP 监听地址")
	mode := flag.String("mode", "managed", "托管策略 managed | baseline")
	seed := flag.Uint64("seed", 20261201, "固定随机种子")
	ticks := flag.Int64("ticks", 20000, "模拟总 tick")
	frames := flag.Int("frames", 4096, "宿主机物理帧数")
	flag.Parse()

	cfg := sim.DefaultConfig()
	cfg.Seed = *seed
	cfg.Ticks = *ticks
	cfg.HostFrames = *frames
	policy := sim.PolicyManaged
	if *mode == "baseline" {
		policy = sim.PolicyBaseline
	}
	eng := sim.NewRun(cfg, policy, sim.DefaultRunSpec(), true)

	srv := web.New(eng)
	fmt.Printf("内存超分管理器 Web 控制台: http://localhost%s （模式=%s 种子=%d）\n",
		*addr, policy.String(), *seed)
	log.Fatal(http.ListenAndServe(*addr, srv))
}
