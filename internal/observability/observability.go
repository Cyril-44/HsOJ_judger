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
	Jobs       atomic.Int64
	Accepted   atomic.Int64
	Failures   atomic.Int64
	CompileErr atomic.Int64
}
