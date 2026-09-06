package stream

import (
	"context"
	"errors"
	"sync"
	"time"
)

type Message struct {
	ID      string
	Body    []byte
	Headers map[string]string
}

type Consumer interface {
	Receive(ctx context.Context) (Message, error)
	Ack(ctx context.Context, message Message) error
}

type Publisher interface {
	Publish(ctx context.Context, message Message) error
}

type ResultPublisher interface {
	PublishResult(ctx context.Context, messageType string, payload any) error
}

var ErrClosed = errors.New("stream closed")

// MemoryStream is a small, concurrency-safe stream useful for local workers and tests.
type MemoryStream struct {
	mu     sync.Mutex
	notify chan struct{}
	queue  []Message
	closed bool
	seq    uint64
}

func NewMemoryStream() *MemoryStream { return &MemoryStream{notify: make(chan struct{}, 1)} }

func (s *MemoryStream) Publish(ctx context.Context, m Message) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrClosed
	}
	s.seq++
	if m.ID == "" {
		m.ID = time.Now().UTC().Format("20060102150405.000000000") + "-" + itoa(s.seq)
	}
	s.queue = append(s.queue, m)
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
	return nil
}

func (s *MemoryStream) Receive(ctx context.Context) (Message, error) {
	for {
		s.mu.Lock()
		if len(s.queue) > 0 {
			m := s.queue[0]
			s.queue = s.queue[1:]
			s.mu.Unlock()
			return m, nil
		}
		closed := s.closed
		s.mu.Unlock()
		if closed {
			return Message{}, ErrClosed
		}
		select {
		case <-ctx.Done():
			return Message{}, ctx.Err()
		case <-s.notify:
		}
	}
}

func (s *MemoryStream) Ack(context.Context, Message) error { return nil }

func (s *MemoryStream) Close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func itoa(n uint64) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
