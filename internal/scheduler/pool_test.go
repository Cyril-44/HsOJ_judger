package scheduler

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestPoolSharesExecutionAndAtomicallyReservesSandboxPairs(t *testing.T) {
	for _, fixture := range []struct{ workers, boxes, cost, peak int }{{2, 16, 1, 2}, {3, 4, 2, 2}, {1, 16, 1, 1}} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		pool := NewPool(ctx, fixture.workers, fixture.boxes, 8<<30)
		started := make(chan struct{}, 4)
		release := make(chan struct{})
		done := make(chan error, 4)
		var mu sync.Mutex
		active, peak := 0, 0
		for range 4 {
			go func() {
				done <- pool.Do(ctx, fixture.cost, 512<<20, func(ctx context.Context) {
					mu.Lock()
					active++
					peak = max(peak, active)
					mu.Unlock()
					started <- struct{}{}
					select {
					case <-release:
					case <-ctx.Done():
					}
					mu.Lock()
					active--
					mu.Unlock()
				})
			}()
		}
		for range fixture.peak {
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("sandbox reservation stalled")
			}
		}
		select {
		case <-started:
			t.Error("pool exceeded execution or sandbox capacity")
		case <-time.After(20 * time.Millisecond):
		}
		close(release)
		for range 4 {
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
		pool.Close()
		cancel()
		if peak != fixture.peak || active != 0 || pool.available != fixture.boxes {
			t.Fatalf("peak=%d active=%d boxes=%d", peak, active, pool.available)
		}
	}
}

func TestPoolCancellationJoinsAcceptedWorkAndPanicReleasesCapacity(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pool := NewPool(ctx, 1, 2, 8<<30)
	defer pool.Close()
	jobCtx, stopJob := context.WithCancel(ctx)
	started, stopping, exit := make(chan struct{}), make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- pool.Do(jobCtx, 2, 512<<20, func(ctx context.Context) {
			close(started)
			<-ctx.Done()
			close(stopping)
			// Cleanup must finish before the caller deletes workspace files.
			select {
			case <-exit:
			case <-ctx.Done():
				<-exit
			}
		})
	}()
	<-started
	stopJob()
	<-stopping
	select {
	case <-done:
		t.Fatal("cancelled call returned before its execution finished")
	case <-time.After(20 * time.Millisecond):
	}
	close(exit)
	<-done
	if err := pool.Do(ctx, 2, 512<<20, func(context.Context) { panic("fixture") }); err == nil {
		t.Fatal("execution panic was lost")
	}
	if err := pool.Do(ctx, 2, 512<<20, func(context.Context) {}); err != nil {
		t.Fatal("panic leaked sandbox capacity", err)
	}
	cancelled, stop := context.WithCancel(ctx)
	stop()
	if err := pool.Do(cancelled, 2, 512<<20, func(context.Context) { t.Error("cancelled task ran") }); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled task: %v", err)
	}
}

func TestMemoryReservationAcrossTasks(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	p := NewPool(ctx, 4, 8, 8<<30)
	defer p.Close()
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- p.Do(ctx, 2, 6<<30, func(ctx context.Context) {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
			}
		})
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	wait, stop := context.WithTimeout(ctx, 25*time.Millisecond)
	defer stop()
	if err := p.Do(wait, 1, 3<<30, func(context.Context) { t.Error("exceeded memory budget") }); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if err := p.Do(ctx, 1, 2<<30, func(context.Context) {}); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := p.Do(ctx, 1, 9<<30, func(context.Context) { t.Error("oversized task ran") }); !errors.Is(err, ErrMemoryBudget) {
		t.Fatal(err)
	}
	if err := p.Do(ctx, 2, 8<<30, func(context.Context) { panic("test") }); err == nil {
		t.Fatal("missing panic")
	}
	if err := p.Do(ctx, 1, 8<<30, func(context.Context) {}); err != nil {
		t.Fatal("memory leak", err)
	}
}
