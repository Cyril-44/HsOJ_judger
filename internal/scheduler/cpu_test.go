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
