package scheduler

import (
	"context"
	"testing"
	"time"
)

func TestCPUAllocatorNoDuplicate(t *testing.T) {
	a := NewCPUAllocator([]int{3, 1, 3, 2})
	ctx := context.Background()
	one, _ := a.Acquire(ctx)
	two, _ := a.Acquire(ctx)
	if one == two {
		t.Fatalf("duplicate cpu %d", one)
	}
	if err := a.Release(one); err != nil {
		t.Fatal(err)
	}
	if err := a.Release(one); err == nil {
		t.Fatal("expected duplicate release error")
	}
}

func TestCPUAllocatorCancellation(t *testing.T) {
	a := NewCPUAllocator([]int{0})
	_, _ = a.Acquire(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, err := a.Acquire(ctx); err == nil {
		t.Fatal("expected cancellation")
	}
}

func TestPairsPreferIdleCoresAndReleaseBothCPUs(t *testing.T) {
	a := NewCPUAllocator([]int{2, 3, 4, 5})
	a.siblings = map[int]string{2: "2-3", 3: "2-3", 4: "4-5", 5: "4-5"}
	ctx := context.Background()
	l, err := a.LeasePair(ctx)
	if err != nil || l.CPU != 2 || l.PeerCPU != 4 {
		t.Fatalf("bad interactor pair: %+v %v", l, err)
	}
	single, err := a.Lease(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wait, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	if _, err := a.LeasePair(wait); err != context.DeadlineExceeded || a.Available() != 1 {
		t.Fatal("partial lease on timeout", err)
	}
	if l.Release() != nil || l.Release() != nil || single.Release() != nil || a.Available() != 4 {
		t.Fatal("leaked CPU")
	}
	a = NewCPUAllocator([]int{7})
	l, err = a.LeasePair(ctx)
	if err != nil || l.CPU != 7 || l.PeerCPU != 7 || l.Release() != nil || a.Available() != 1 {
		t.Fatal("single-CPU interaction failed")
	}
}
