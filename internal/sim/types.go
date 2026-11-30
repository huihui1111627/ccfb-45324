package sim

import (
	"container/heap"
	"hash/fnv"
)

// PageState 是客户机虚拟页在宿主机页表项中的状态。
type PageState uint8

const (
	PSPresent   PageState = iota // 在物理帧中
	PSSwapped                    // 已被宿主机换出（主机交换槽）
	PSBalloon                    // 已通过气球交回宿主机
	PSGuestSwap                  // 客户机自己换到了它的虚拟磁盘
	PSFree                       // 客户机未使用（空闲链上）
	PSAlloc                      // 已预留但首次访问前未分配物理帧
)

// PTE 一条宿主机维护的二级页表项（基页粒度）。
type PTE struct {
	State     PageState
	Frame     int // PSPresent 时的物理帧号；-1 表示无
	SwapSlot  int // PSSwapped 时主机交换槽号；-1
	GuestSlot int // PSGuestSwap 时客户机交换槽号；-1
	Huge      *HugeGroup
	Hash      uint64 // 最近一次已知内容哈希（KSM 用）
	Touched   bool   // 访问位：两次抽样之间是否被碰过（需求4）
	LastTouch int64  // 最后一次访问的 tick
	MergeTick int64  // 最近一次被 KSM 合并的 tick（抖动冷却用，需求2）
	Writeback bool   // 帧正在写出，期间不可被选作受害者
}

// HugeGroup 一个大页覆盖的连续基页区域。
type HugeGroup struct {
	ID        int
	Base      int // 起始 VPN
	Size      int // 基页数（= Config.HugeSize）
	Split     bool
	SplitTick int64
	// 拆分依据（需求6，供网页展示）
	SplitReason string
	SplitGain   int // 拆分当时估计的可共享份数
	SplitHot    float64
}

// Frame 宿主机物理帧（基页粒度）。
type Frame struct {
	Huge      bool // 作为大页的一部分分配（连续帧，帧号对齐）
	HugeID    int
	Refs      int // 共享引用数（KSM 合并后 >1）
	Owner     int // 单一属主时的 VM id；共享帧为 -1
	FirstVPN  int // 属主内首个 VPN（统计展示用）
	Hash      uint64
	content   []byte
	Writeback bool // 正在写出到主机交换区
	Free      bool
}

// SwapSlot 主机交换槽（基页单位）。
type SwapSlot struct {
	Used      bool
	Content   []byte
	Hash      uint64
	OwnerVM   int
	OwnerVPN  int
	FromGuest bool // 内容直接来自客户机自换盘（零双换交接，需求5）
}

type StallKind uint8

const (
	StallNone    StallKind = iota
	StallSwapIn            // 碰了被宿主机拿走的页，等磁盘读
	StallCow               // 共享页写时复制
	StallGuestIO           // 客户机自己的虚拟磁盘 I/O
	StallNoFrame           // 等空闲帧（直接回收）
	StallBalloon           // 碰气球页：本地零页重新分配，无磁盘 I/O，最便宜
)

// VCPU 一台虚拟机里的一个虚拟处理器。
// 关键约束（需求1）：停顿只挂在 vCPU 上，不挂在整台 VM 上。
type VCPU struct {
	ID           int
	VMID         int
	ReadyAt      int64 // 在此 tick 之前该 vCPU 处于停顿
	Stall        StallKind
	StallTime    int64 // 累计停顿 tick（分原因另计）
	StallSwap    int64
	StallCow     int64
	StallIO      int64
	StallAlloc   int64
	StallBalloon int64
	Accesses     int64
	Writes       int64
	Dead         bool
	// 负载随机数持久流：种子只依赖 (Seed, vmID, vcpuID)，
	// 与宿主机策略和事件时序完全无关 → 两种模式访问序列逐次一致。
	workRNG *PCG
}

// VMStats 每台虚拟机的累计统计。
type VMStats struct {
	PageFaults       int64 `json:"pageFaults"`
	SwapIns          int64 `json:"swapIns"`
	HostSwapOuts     int64 `json:"hostSwapOuts"`
	BalloonPages     int64 `json:"balloonPages"`
	BalloonTotal     int64 `json:"balloonTotal"`
	GuestSwapOuts    int64 `json:"guestSwapOuts"`
	GuestSwapIns     int64 `json:"guestSwapIns"`
	DoubleIOAvoided  int64 `json:"doubleIOAvoided"`
	BaselineDoubleIO int64 `json:"baselineDoubleIO"`
	Merges           int64 `json:"merges"`
	CowBreaks        int64 `json:"cowBreaks"`
	HugeSplits       int64 `json:"hugeSplits"`
}

// VM 一台虚拟机。
type VM struct {
	ID    int
	Name  string
	Tier  Tier
	PTEs  []*PTE
	VCPUs []*VCPU
	Huges []*HugeGroup
	Stats VMStats

	// 气球（需求3）
	BalloonTarget  int // 宿主机当前要求交出的页数
	BalloonHolding int // 已在气球中的页数
	BalloonSince   int64
	BalloonPending bool // 宽限期计时中

	// 客户机自己知道的空闲页（self-reported，不可全信——需求4）
	GuestFree []int // VPN 列表

	// 客户机虚拟磁盘交换槽：slot -> VPN，-1 为空
	GuestSwapMap []int
	// 客户机虚拟磁盘上的槽内容（与 GuestSwapMap 平行）
	guestSlots [][]byte

	// 空闲抽样估计（需求4）
	IdleEWMA   []float64 // 每 VPN 的空闲分 EWMA（越高越闲）
	SampleHits []int64   // 抽样窗口内命中（真碰过）次数
	SampleSeen []int64   // 抽样窗口内被抽次数

	// KSM 抖动记录：VPN -> 合并后被改写的次数
	Churn map[int]int
	// 每页持久写序号：写入内容只由 (seed, vmID, vpn, writeSeq) 决定，
	// 与 tick 无关，保证换出/换入/气球回收后重放内容逐字节一致
	WriteSeq []int64
	// 客户机最近一次自换盘 tick（限速，模拟内核批量后台回收）
	lastGuestSwap int64
}

// Engine 模拟引擎。单线程事件驱动，保证确定性。
type Engine struct {
	Cfg        Config
	Mode       PolicyMode
	Now        int64
	rng        *PCG // 策略随机数（与负载随机数分流）
	load       *PCG // 负载随机数（两种模式同种子同序列）
	Frames     []*Frame
	freeFrames []int // 空闲帧栈
	Swap       []*SwapSlot
	freeSwap   []int
	VMs        []*VM
	Evts       *EventHeap
	Disk       *DiskQueue
	Log        *RingLog
	Decisions  *RingLog

	KsmCursor  map[int]int // 每 VM 的 KSM 扫描游标
	KsmCPU     int64       // 当前周期已消耗扫描处理器时间
	IdleCursor map[int]int
	pending    []pendingIO  // 挂起的换入 I/O
	splitLog   []SplitBasis // 大页拆分决策依据（需求6）

	// 宿主机总量统计
	HostStat HostStat
	// 内容校验器：记录每个 (VM,VPN) 最后一次写入的内容（自测不变量）
	verify      bool
	lastWritten map[int]map[int][]byte

	nextHugeID int
	stopped    bool
}

// HostStat 宿主机级统计。
type HostStat struct {
	HostSwapOuts     int64 `json:"hostSwapOuts"`
	HostSwapIns      int64 `json:"hostSwapIns"`
	KsmPagesScanned  int64 `json:"ksmPagesScanned"`
	KsmCPUTicks      int64 `json:"ksmCPUTicks"`
	KsmMerges        int64 `json:"ksmMerges"`
	BalloonInflated  int64 `json:"balloonInflated"`
	ReclaimRuns      int64 `json:"reclaimRuns"`
	IdleSamples      int64 `json:"idleSamples"`
	DoubleIOAvoided  int64 `json:"doubleIOAvoided"`
	BaselineDoubleIO int64 `json:"baselineDoubleIO"`
	SplitDecisions   int64 `json:"splitDecisions"`
	DiskWriteTicks   int64 `json:"diskWriteTicks"`
	DiskReadTicks    int64 `json:"diskReadTicks"`
	MaxSwapUsed      int   `json:"maxSwapUsed"`
}

func hashContent(b []byte) uint64 {
	h := fnv.New64a()
	h.Write(b)
	return h.Sum64()
}

// NewEngine 构造引擎并分配宿主机资源。
func NewEngine(cfg Config, mode PolicyMode, verify bool) *Engine {
	e := &Engine{
		Cfg:         cfg,
		Mode:        mode,
		Frames:      make([]*Frame, cfg.HostFrames),
		Swap:        make([]*SwapSlot, cfg.SwapFrames),
		Evts:        &EventHeap{},
		Log:         NewRingLog(400),
		Decisions:   NewRingLog(200),
		KsmCursor:   map[int]int{},
		IdleCursor:  map[int]int{},
		verify:      verify,
		lastWritten: map[int]map[int][]byte{},
		nextHugeID:  1,
	}
	heap.Init(e.Evts)
	for i := range e.Frames {
		e.Frames[i] = &Frame{Free: true}
		e.freeFrames = append(e.freeFrames, i)
	}
	for i := range e.Swap {
		e.Swap[i] = &SwapSlot{Content: make([]byte, cfg.ContentSize)}
		e.freeSwap = append(e.freeSwap, i)
	}
	e.rng = NewPCG(cfg.Seed ^ 0x5eed)
	e.load = NewPCG(cfg.Seed ^ 0x10ad)
	e.Disk = NewDiskQueue(e)
	// 周期性后台事件在引擎构造时就入队，Run 和 AdvanceTo 都能消费，
	// 否则网页步进模式下 KSM/抽样/回收/气球永远不会触发。
	e.schedulePeriodic()
	return e
}
