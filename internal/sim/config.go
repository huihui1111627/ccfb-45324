package sim

// Cost 定义模拟的“时间成本”（tick）。所有计时都是确定性的常数模型，
// 便于统计处理器开销和各档虚拟机停顿时间。
type Cost struct {
	BaseAccess       int64 // 基页访问（多一次翻译的平均开销）
	HugeAccess       int64 // 大页访问：无额外翻译开销
	FaultEnter       int64 // 缺页陷入/页表处理（vCPU 停顿）
	CowBreak         int64 // COW 断开（vCPU 停顿）
	SwapInTicks      int64 // 主机换入：磁盘读期间 vCPU 停顿
	HostSwapOut      int64 // 主机换出：磁盘写（后台 I/O，vCPU 不停，宿主机带宽受限）
	BalloonTickCPU   int64 // 客户机交出一页（气球 inflate）客户机侧开销
	BalloonTickStall int64 // 气球 inflate 期间 vCPU 停顿部分
	GuestSwapWrite   int64 // 客户机把一页写到自己的虚拟磁盘
	GuestSwapRead    int64 // 客户机从自己的虚拟磁盘读回
	KsmPerPage       int64 // KSM 扫描/哈希一页的处理器开销
	ReclaimPerPage   int64 // 回收路径每页宿主机管理开销
}

// DefaultCost 赶片夜晚模型：共享宿主机盘争用严重，比客户机本地虚盘慢一个量级；
// 气球回收（客户机主动释放空闲页）最便宜，KSM 扫描是纯处理器开销。
func DefaultCost() Cost {
	return Cost{
		BaseAccess:       1,
		HugeAccess:       0,
		FaultEnter:       30,
		CowBreak:         8,
		SwapInTicks:      300, // 宿主机共享盘换入：读阻塞 vCPU，最贵
		HostSwapOut:      120, // 后台写可批量刷盘，单位成本低
		BalloonTickCPU:   4,
		BalloonTickStall: 1,  // 气球只是客户机还回已知空闲页，几乎无停顿
		GuestSwapWrite:   60, // 客户机本地虚盘 I/O，显著快于共享盘
		GuestSwapRead:    60,
		KsmPerPage:       2,
		ReclaimPerPage:   3,
	}
}

// PolicyMode 选择宿主机内存策略。
type PolicyMode int

const (
	PolicyManaged  PolicyMode = iota // 气球 + 抽样空闲 + KSM + 大页 + 零双换
	PolicyBaseline                   // 什么都不做，光靠宿主机换页
)

func (m PolicyMode) String() string {
	if m == PolicyManaged {
		return "managed"
	}
	return "baseline"
}

// Config 宿主机与全局模拟参数。
type Config struct {
	HostFrames  int   // 宿主机基页物理帧总数
	HugeSize    int   // 一个大页包含的基页数（16 个）
	SwapFrames  int   // 宿主机换出区容量（基页单位）
	GuestSwap   int   // 每台客户机自换盘容量（基页单位）
	ContentSize int   // 每页模拟内容字节数（哈希合并依据）
	Ticks       int64 // 模拟总时长

	// 水位线（占总帧比例）
	WarnRatio float64 // 低于该值开始温和回收（先气球）
	HighRatio float64 // 低于该值进入直接回收（气球 + 强行换出）
	MinFree   int     // 保留空闲帧

	// KSM
	KsmInterval      int64 // 扫描周期
	KsmBudget        int64 // 每周期宿主机处理器时间上限（tick）——需求2的硬上限
	KsmChurnCooldown int64 // 合并后被改写的页再次纳入扫描的冷却期
	SplitGain        int   // 大页拆分阈值：预计共享份数 ≥ 该值才拆

	// 气球
	BalloonInterval int64
	BalloonDeadline int64 // 客户机交出内存的宽限期，超时宿主机强换（需求3）
	BalloonPerRound int   // 每轮每 VM 最多 inflate 页数

	// 空闲抽样（需求4）
	SampleInterval int64
	IdleEWMA       float64 // 空闲分 EWMA 系数
	IdleColdThresh float64 // 低于该空闲分即视为冷页候选

	// 回收
	ReclaimInterval int64

	Cost Cost
	Seed uint64
}

// DefaultConfig 账面内存 ≈ 物理内存 2.5 倍的赶片夜晚配置。
func DefaultConfig() Config {
	return Config{
		HostFrames:       4096,
		HugeSize:         16,
		SwapFrames:       6144,
		GuestSwap:        384,
		ContentSize:      32,
		Ticks:            20000,
		WarnRatio:        0.20,
		HighRatio:        0.10,
		MinFree:          32,
		KsmInterval:      250,
		KsmBudget:        600, // 每周期最多 300 页的扫描量
		KsmChurnCooldown: 800,
		SplitGain:        3,
		BalloonInterval:  60,
		BalloonDeadline:  200,
		BalloonPerRound:  40,
		SampleInterval:   80,
		IdleEWMA:         0.4,
		IdleColdThresh:   0.4, // 空闲分 ≥0.6 即视为冷页，气球候选更充足
		ReclaimInterval:  80,
		Cost:             DefaultCost(),
		Seed:             20261201,
	}
}

// Tier 虚拟机档位。
type Tier struct {
	Name         string
	VCPUs        int
	BookedPages  int // 账面分配（基页单位）
	WorkingPages int // 稳态实际工作集（基页单位）
	HotPages     int // 热集大小
	Weight       int // 出现权重
}

// DefaultTiers 三档渲染机：重渲染节点 / 合成节点 / 轻量辅助机。
func DefaultTiers() []Tier {
	return []Tier{
		{Name: "heavy-render", VCPUs: 4, BookedPages: 1024, WorkingPages: 760, HotPages: 120, Weight: 4},
		{Name: "compositor", VCPUs: 2, BookedPages: 512, WorkingPages: 300, HotPages: 60, Weight: 5},
		{Name: "light-aux", VCPUs: 1, BookedPages: 256, WorkingPages: 120, HotPages: 24, Weight: 3},
	}
}
