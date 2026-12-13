package scheduler

import (
	"context"
	"errors"
	"sync"
)

const DefaultMemoryBudget int64 = 8 << 30

var ErrMemoryBudget = errors.New("requested memory exceeds worker scheduling budget")

// Pool schedules individual cases and compiler invocations across submissions.
// A two-process interaction reserves both sandbox slots before it starts.
type Pool struct {
	ctx         context.Context
	cancel      context.CancelFunc
	tasks       chan task
	workers     sync.WaitGroup
	mu          sync.Mutex
	boxes       int
	available   int
	memoryLimit int64
	memoryFree  int64
	changed     chan struct{}
}

type task struct {
	ctx    context.Context
	boxes  int
	memory int64
	run    func(context.Context)
	done   chan error
}

func NewPool(ctx context.Context, parallelism, boxes int, memoryBudget int64) *Pool {
	if parallelism < 1 {
		parallelism = 1
	}
	if boxes < 1 {
		boxes = parallelism * 2
	}
	if memoryBudget == 0 {
		memoryBudget = DefaultMemoryBudget
	}
	ctx, cancel := context.WithCancel(ctx)
	p := &Pool{ctx: ctx, cancel: cancel, tasks: make(chan task), boxes: boxes, available: boxes, memoryLimit: memoryBudget, memoryFree: memoryBudget, changed: make(chan struct{})}
	for range parallelism {
		p.workers.Add(1)
		go func() {
			defer p.workers.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case t := <-p.tasks:
					t.done <- p.execute(t)
				}
			}
		}()
	}
	return p
}

func (p *Pool) Close() {
	p.cancel()
	p.workers.Wait()
}

func (p *Pool) Do(ctx context.Context, boxes int, memory int64, run func(context.Context)) error {
	if boxes < 1 || boxes > p.boxes {
		return errors.New("invalid sandbox reservation")
	}
	if memory <= 0 || memory > p.memoryLimit {
		return ErrMemoryBudget
	}
	t := task{ctx: ctx, boxes: boxes, memory: memory, run: run, done: make(chan error, 1)}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.ctx.Done():
		return p.ctx.Err()
	case p.tasks <- t:
	}
	// Join accepted work even after cancellation: the caller owns its workspace.
	return <-t.done
}

func (p *Pool) execute(t task) (err error) {
	ctx, cancel := context.WithCancel(t.ctx)
	stop := context.AfterFunc(p.ctx, cancel)
	defer func() {
		stop()
		cancel()
		if recover() != nil {
			err = errors.New("scheduled execution failed")
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		p.mu.Lock()
		if p.available >= t.boxes && p.memoryFree >= t.memory {
			p.memoryFree -= t.memory
			p.available -= t.boxes
			p.mu.Unlock()
			break
		}
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
	defer func() {
		p.mu.Lock()
		p.available += t.boxes
		p.memoryFree += t.memory
		close(p.changed)
		p.changed = make(chan struct{})
		p.mu.Unlock()
	}()
	t.run(ctx)
	return nil
}
