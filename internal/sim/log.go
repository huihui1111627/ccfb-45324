package sim

import "fmt"

// RingLog 固定容量环形日志，供网页展示宿主机决策与告警。
type RingLog struct {
	Entries []LogEntry
	cap     int
}

type LogEntry struct {
	Tick    int64  `json:"tick"`
	Level   string `json:"level"` // info / warn / decision
	Message string `json:"message"`
}

func NewRingLog(capacity int) *RingLog { return &RingLog{cap: capacity} }

func (r *RingLog) add(level, msg string, now int64) {
	r.Entries = append(r.Entries, LogEntry{Tick: now, Level: level, Message: msg})
	if len(r.Entries) > r.cap {
		r.Entries = r.Entries[len(r.Entries)-r.cap:]
	}
}

func (e *Engine) Logf(format string, args ...any) {
	e.Log.add("info", fmt.Sprintf(format, args...), e.Now)
}

func (e *Engine) Warnf(format string, args ...any) {
	e.Log.add("warn", fmt.Sprintf(format, args...), e.Now)
}

func (e *Engine) Decisionf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	e.Log.add("decision", msg, e.Now)
	e.Decisions.add("decision", msg, e.Now)
}
