package scheduler

import (
	"context"
	"errors"
	"runtime"
	"sort"
	"sync"
)

var ErrInvalidCPU = errors.New("invalid cpu")

type CPUAllocator struct {
	mu      sync.Mutex
	free    []int
	owned   map[int]bool
	changed chan struct{}
}

func NewCPUAllocator(cpus []int) *CPUAllocator {
	if len(cpus) == 0 {
		cpus = make([]int, runtime.NumCPU())
		for i := range cpus {
			cpus[i] = i
		}
	}
	seen := make(map[int]bool, len(cpus))
	unique := make([]int, 0, len(cpus))
	for _, cpu := range cpus {
		if cpu >= 0 && !seen[cpu] {
			seen[cpu] = true
			unique = append(unique, cpu)
		}
	}
	sort.Ints(unique)
	return &CPUAllocator{free: unique, owned: make(map[int]bool), changed: make(chan struct{}, 1)}
}

func (a *CPUAllocator) Acquire(ctx context.Context) (int, error) {
	for {
		a.mu.Lock()
		if len(a.free) > 0 {
			cpu := a.free[0]
			a.free = a.free[1:]
			a.owned[cpu] = true
			a.mu.Unlock()
			return cpu, nil
		}
		a.mu.Unlock()
		select {
		case <-ctx.Done():
			return -1, ctx.Err()
		case <-a.changed:
		}
	}
}

func (a *CPUAllocator) Release(cpu int) error {
	a.mu.Lock()
	if !a.owned[cpu] {
		a.mu.Unlock()
		return ErrInvalidCPU
	}
	delete(a.owned, cpu)
	a.free = append(a.free, cpu)
	sort.Ints(a.free)
	a.mu.Unlock()
	select {
	case a.changed <- struct{}{}:
	default:
	}
	return nil
}

func (a *CPUAllocator) Available() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.free)
}

func (a *CPUAllocator) Total() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.free) + len(a.owned)
}

type Lease struct {
	allocator *CPUAllocator
	CPU       int
	once      sync.Once
}

func (a *CPUAllocator) Lease(ctx context.Context) (*Lease, error) {
	cpu, err := a.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	return &Lease{allocator: a, CPU: cpu}, nil
}
func (l *Lease) Release() error {
	var err error
	l.once.Do(func() { err = l.allocator.Release(l.CPU) })
	return err
}
