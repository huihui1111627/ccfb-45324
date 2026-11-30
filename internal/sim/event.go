package sim

import "container/heap"

// EventKind 模拟事件类型。
type EventKind uint8

const (
	EvAccess     EventKind = iota // vCPU 发起一次页访问
	EvWakeup                      // 停顿的 vCPU 醒来重试访问
	EvIOComplete                  // 磁盘 I/O 完成
	EvReclaim                     // 周期性回收
	EvBalloon                     // 气球推进 / 宽限期检查
	EvKsm                         // KSM 扫描周期
	EvSample                      // 空闲抽样周期
	EvFrameFreed                  // 有帧被释放，唤醒等帧的 vCPU
)

// Event 离散事件。
type Event struct {
	At    int64
	Kind  EventKind
	VM    int
	VCPU  int
	VPN   int
	Write bool
	// I/O 完成事件附带
	IOCB *IORequest
	Seq  int64 // 同 tick 内稳定排序
}

type EventHeap []*Event

func (h EventHeap) Len() int { return len(h) }
func (h EventHeap) Less(i, j int) bool {
	if h[i].At != h[j].At {
		return h[i].At < h[j].At
	}
	return h[i].Seq < h[j].Seq
}
func (h EventHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *EventHeap) Push(x any)   { *h = append(*h, x.(*Event)) }
func (h *EventHeap) Pop() any {
	old := *h
	n := len(old)
	it := old[n-1]
	*h = old[:n-1]
	return it
}

var eventSeq int64

func (e *Engine) push(ev *Event) {
	eventSeq++
	ev.Seq = eventSeq
	heap.Push(e.Evts, ev)
}

// ScheduleAt 供外部（工作负载、测试）安排事件。
func (e *Engine) ScheduleAt(ev *Event) { e.push(ev) }

func (e *Engine) pop() *Event {
	if e.Evts.Len() == 0 {
		return nil
	}
	return heap.Pop(e.Evts).(*Event)
}
