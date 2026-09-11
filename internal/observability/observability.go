package observability

import (
	"log"
	"sync/atomic"
)

type Logger interface {
	Info(message string, keyValues ...any)
	Error(message string, keyValues ...any)
}

type StdLogger struct{ Logger *log.Logger }

func (l StdLogger) Info(message string, kv ...any) {
	if l.Logger != nil {
		l.Logger.Printf("INFO %s %v", message, kv)
	}
}
func (l StdLogger) Error(message string, kv ...any) {
	if l.Logger != nil {
		l.Logger.Printf("ERROR %s %v", message, kv)
	}
}

type Metrics struct {
	Jobs          atomic.Int64
	Accepted      atomic.Int64
	WrongAnswers  atomic.Int64
	TimeLimits    atomic.Int64
	MemoryLimits  atomic.Int64
	OutputLimits  atomic.Int64
	RuntimeErrors atomic.Int64
	CompileErr    atomic.Int64
	SystemErrors  atomic.Int64
	DeadLettered  atomic.Int64
	PublishFails  atomic.Int64
	Reclaimed     atomic.Int64
}

type MetricsSnapshot struct {
	Jobs          int64 `json:"jobs"`
	Accepted      int64 `json:"accepted"`
	WrongAnswers  int64 `json:"wrong_answers"`
	TimeLimits    int64 `json:"time_limits"`
	MemoryLimits  int64 `json:"memory_limits"`
	OutputLimits  int64 `json:"output_limits"`
	RuntimeErrors int64 `json:"runtime_errors"`
	CompileErrors int64 `json:"compile_errors"`
	SystemErrors  int64 `json:"system_errors"`
	DeadLettered  int64 `json:"dead_lettered"`
	PublishFails  int64 `json:"publish_failures"`
	Reclaimed     int64 `json:"reclaimed"`
}

func (m *Metrics) Snapshot() MetricsSnapshot {
	if m == nil {
		return MetricsSnapshot{}
	}
	return MetricsSnapshot{
		Jobs: m.Jobs.Load(), Accepted: m.Accepted.Load(), WrongAnswers: m.WrongAnswers.Load(),
		TimeLimits: m.TimeLimits.Load(), MemoryLimits: m.MemoryLimits.Load(),
		OutputLimits: m.OutputLimits.Load(), RuntimeErrors: m.RuntimeErrors.Load(),
		CompileErrors: m.CompileErr.Load(), SystemErrors: m.SystemErrors.Load(),
		DeadLettered: m.DeadLettered.Load(), PublishFails: m.PublishFails.Load(),
		Reclaimed: m.Reclaimed.Load(),
	}
}
