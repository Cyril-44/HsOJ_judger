package scheduler

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
)

var ErrInvalidCPU = errors.New("invalid cpu")

type CPUAllocator struct {
	mu       sync.Mutex
	free     []int
	owned    map[int]bool
	siblings map[int]string
	changed  chan struct{}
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
	// Prefer an idle physical core when the guest exposes SMT topology.
	siblings := make(map[int]string, len(unique))
	for _, cpu := range unique {
		if data, err := os.ReadFile(fmt.Sprintf("/sys/devices/system/cpu/cpu%d/topology/thread_siblings_list", cpu)); err == nil {
			siblings[cpu] = strings.TrimSpace(string(data))
		}
	}
	return &CPUAllocator{free: unique, owned: make(map[int]bool), siblings: siblings, changed: make(chan struct{})}
}

func (a *CPUAllocator) takeLocked() int {
	index := 0
outer:
	for i, cpu := range a.free {
		if group := a.siblings[cpu]; group != "" {
			for active := range a.owned {
				if a.siblings[active] == group {
					continue outer
				}
			}
		}
		index = i
		break
	}
	cpu := a.free[index]
	a.free = append(a.free[:index], a.free[index+1:]...)
	a.owned[cpu] = true
	return cpu
}

// Reserve both CPUs together so two interactions cannot each hold the last
// CPU needed by the other. Single-CPU configurations keep the two roles on it.
func (a *CPUAllocator) acquire(ctx context.Context, pair bool) (int, int, error) {
	for {
		if err := ctx.Err(); err != nil {
			return -1, -1, err
		}
		a.mu.Lock()
		needTwo := pair && len(a.free)+len(a.owned) > 1
		if len(a.free) > 0 && (!needTwo || len(a.free) >= 2) {
			cpu := a.takeLocked()
			peer := cpu
			if needTwo {
				peer = a.takeLocked()
			}
			a.mu.Unlock()
			return cpu, peer, nil
		}
		changed := a.changed
		a.mu.Unlock()
		select {
		case <-ctx.Done():
			return -1, -1, ctx.Err()
		case <-changed:
		}
	}
}

func (a *CPUAllocator) Acquire(ctx context.Context) (int, error) {
	cpu, _, err := a.acquire(ctx, false)
	return cpu, err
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
	close(a.changed)
	a.changed = make(chan struct{})
	a.mu.Unlock()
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
	PeerCPU   int
	once      sync.Once
}

func (a *CPUAllocator) Lease(ctx context.Context) (*Lease, error) {
	return a.lease(ctx, false)
}

func (a *CPUAllocator) LeasePair(ctx context.Context) (*Lease, error) {
	return a.lease(ctx, true)
}

func (a *CPUAllocator) lease(ctx context.Context, pair bool) (*Lease, error) {
	cpu, peer, err := a.acquire(ctx, pair)
	if err != nil {
		return nil, err
	}
	return &Lease{allocator: a, CPU: cpu, PeerCPU: peer}, nil
}

func (l *Lease) Release() error {
	var err error
	l.once.Do(func() {
		err = l.allocator.Release(l.CPU)
		if l.PeerCPU != l.CPU {
			err = errors.Join(err, l.allocator.Release(l.PeerCPU))
		}
	})
	return err
}
