package sim

// IOKind 磁盘请求类别。
type IOKind uint8

const (
	IOHostRead   IOKind = iota // 主机换入（读，vCPU 停顿）
	IOHostWrite                // 主机换出（写，后台）
	IOGuestRead                // 客户机自换盘读
	IOGuestWrite               // 客户机自换盘写
)

// IORequest 一次磁盘 I/O。
type IORequest struct {
	Kind      IOKind
	VMID      int
	VCPU      int
	VPN       int
	Frame     int
	SwapSlot  int
	GuestSlot int
	Enqueue   int64
	Complete  int64
	// 零双换交接：该写请求携带的内容直接进入主机交换槽，不落客户机盘
	Handoff bool
	// 基线双 I/O 记账：客户机写出时先把主机槽内容读回
	DoubleIOPrefix bool
	Huge           bool
	HugeID         int
	// I/O 发起时的内容快照：换入完成时槽可能已被回收复用，
	// 必须以快照为准恢复帧，不能回头读交换槽
	Snapshot []byte
}

// diskParallelism 磁盘并发通道数（模拟现代存储的多队列并行带宽）。
const diskParallelism = 32

// DiskQueue 有界并发带宽磁盘模型。
// 最多 diskParallelism 个 I/O 同时在途；新请求在 FIFO 队列等待空通道。
// 队列深度通过 serviceTicks 的争用惩罚体现共享盘拥塞：
// 换页风暴时等待时间暴涨——这正是“赶片晚上全员卡死”的机理。
type DiskQueue struct {
	e        *Engine
	pending  []*IORequest
	inFlight int
}

func NewDiskQueue(e *Engine) *DiskQueue { return &DiskQueue{e: e} }

func (d *DiskQueue) baseTicks(k IOKind) int64 {
	c := d.e.Cfg.Cost
	switch k {
	case IOHostRead:
		return c.SwapInTicks
	case IOHostWrite:
		return c.HostSwapOut
	case IOGuestRead:
		return c.GuestSwapRead
	default:
		return c.GuestSwapWrite
	}
}

// serviceTicks = 基础服务时间 × 拥塞系数。
// 队列每深 8 级，延迟上浮一档（15%），上限 4 倍，模拟寻道/带宽分摊/排队。
func (d *DiskQueue) serviceTicks(k IOKind) int64 {
	base := d.baseTicks(k)
	q := len(d.pending) + d.inFlight
	mult := int64(100 + (q/8)*15)
	if mult > 400 {
		mult = 400
	}
	return base * mult / 100
}

// Submit 入队并尝试占用空闲通道立即开始服务。
func (d *DiskQueue) Submit(r *IORequest) {
	r.Enqueue = d.e.Now
	d.pending = append(d.pending, r)
	d.pump()
}

// pump 尽可能多地把排队请求送上并行通道。
func (d *DiskQueue) pump() {
	for d.inFlight < diskParallelism && len(d.pending) > 0 {
		r := d.pending[0]
		d.pending = d.pending[1:]
		d.inFlight++
		r.Complete = d.e.Now + d.serviceTicks(r.Kind)
		if r.Kind == IOHostRead || r.Kind == IOGuestRead {
			d.e.HostStat.DiskReadTicks += r.Complete - r.Enqueue
		} else {
			d.e.HostStat.DiskWriteTicks += r.Complete - r.Enqueue
		}
		d.e.push(&Event{At: r.Complete, Kind: EvIOComplete, IOCB: r, VM: r.VMID, VCPU: r.VCPU, VPN: r.VPN})
	}
}

// onComplete 一个通道空出，立刻补上下一个排队请求。
func (d *DiskQueue) onComplete() {
	if d.inFlight > 0 {
		d.inFlight--
	}
	d.pump()
}

// Pending 当前未完成请求总数（排队 + 在途）。
func (d *DiskQueue) Pending() int { return len(d.pending) + d.inFlight }
