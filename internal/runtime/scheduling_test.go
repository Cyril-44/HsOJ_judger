package runtime

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/cyril/HsOJ_judger/internal/executor"
	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
	"github.com/cyril/HsOJ_judger/internal/scheduler"
	"github.com/cyril/HsOJ_judger/internal/stream"
)

type queuedConsumer struct {
	jobs  chan stream.Message
	acked chan string
}

func (q queuedConsumer) Receive(ctx context.Context) (stream.Message, error) {
	select {
	case message := <-q.jobs:
		return message, nil
	case <-ctx.Done():
		return stream.Message{}, ctx.Err()
	}
}
func (q queuedConsumer) Ack(_ context.Context, message stream.Message) error {
	q.acked <- message.ID
	return nil
}

type concurrentPublisher struct{ results chan judge.JobResult }

func (p concurrentPublisher) PublishResult(_ context.Context, _ string, payload any) error {
	p.results <- payload.(judge.JobResult)
	return nil
}

type casePoolProbe struct {
	t        *testing.T
	started  chan string
	releases map[string]chan struct{}
	mu       sync.Mutex
	active   map[int]bool
	peak     int
}

func (*casePoolProbe) Kind() string { return judge.ProblemOutputOnly }
func (p *casePoolProbe) Execute(ctx context.Context, request executor.Request) judge.JobResult {
	if request.Pool == nil {
		p.t.Error("worker did not supply the global case pool")
		return judge.JobResult{}
	}
	if err := request.Pool.Do(ctx, 1, 512<<20, func(ctx context.Context) {
		lease, err := request.Allocator.Lease(ctx)
		if err != nil {
			p.t.Error(err)
			return
		}
		defer lease.Release()
		p.mu.Lock()
		if p.active[lease.CPU] || (lease.CPU != 2 && lease.CPU != 5) {
			p.t.Error("submissions overlapped on the same or an unconfigured CPU")
		}
		p.active[lease.CPU] = true
		p.peak = max(p.peak, len(p.active))
		p.mu.Unlock()
		p.started <- request.Job.JobID
		select {
		case <-ctx.Done():
		case <-p.releases[request.Job.JobID]:
		}
		p.mu.Lock()
		delete(p.active, lease.CPU)
		p.mu.Unlock()
	}); err != nil && ctx.Err() == nil {
		p.t.Error(err)
	}
	return (fakeExecutor{}).Execute(ctx, request)
}

func TestWorkerSharesCaseSlotsAcrossSubmissions(t *testing.T) {
	for _, parallel := range []int{1, 2} {
		t.Run(fmt.Sprint(parallel), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			consumer := queuedConsumer{jobs: make(chan stream.Message, 3), acked: make(chan string, 3)}
			publisher := concurrentPublisher{results: make(chan judge.JobResult, 3)}
			probe := &casePoolProbe{t: t, started: make(chan string, 3), releases: map[string]chan struct{}{}, active: map[int]bool{}}
			for _, id := range []string{"first", "second", "third"} {
				job := outputOnlyJob()
				job.JobID, job.RunID = id, "run-"+id
				message := jobMessage(t, job)
				message.ID = id
				consumer.jobs <- message
				probe.releases[id] = make(chan struct{})
			}
			registry := executor.NewRegistry()
			if err := registry.Register(probe); err != nil {
				t.Fatal(err)
			}
			allocator := scheduler.NewCPUAllocator([]int{2, 5})
			worker := Worker{Consumer: consumer, Publisher: publisher, Service: JudgeService{
				Executors: registry, WorkRoot: t.TempDir(), MaxConcurrent: parallel, Allocator: allocator,
			}}
			done := make(chan error, 1)
			go func() { done <- worker.Run(ctx) }()
			wait := func(channel <-chan string) string {
				t.Helper()
				select {
				case id := <-channel:
					return id
				case <-ctx.Done():
					t.Fatal("submission scheduling stalled")
					return ""
				}
			}
			first := wait(probe.started)
			if parallel == 2 {
				second := wait(probe.started)
				close(probe.releases[second])
				if wait(consumer.acked) != second {
					t.Fatal("unfinished submission was acknowledged")
				}
				third := wait(probe.started)
				if third == first || third == second {
					t.Fatal("submission executed twice")
				}
				close(probe.releases[third])
				wait(consumer.acked)
				close(probe.releases[first])
				wait(consumer.acked)
			} else {
				select {
				case <-probe.started:
					t.Fatal("single-core mode overlapped submissions")
				case <-time.After(20 * time.Millisecond):
				}
				close(probe.releases[first])
				wait(consumer.acked)
				for range 2 {
					close(probe.releases[wait(probe.started)])
					wait(consumer.acked)
				}
			}
			cancel()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if probe.peak != parallel || allocator.Available() != 2 || len(publisher.results) != 3 {
				t.Fatalf("peak=%d CPUs=%d results=%d", probe.peak, allocator.Available(), len(publisher.results))
			}
		})
	}
}

type compilerCPUProbe struct{ command sandbox.Command }

func (*compilerCPUProbe) Name() string { return "compiler-cpu-fixture" }
func (p *compilerCPUProbe) Run(_ context.Context, command sandbox.Command) sandbox.Result {
	p.command = command
	return sandbox.Result{}
}

func TestCompilerSharesGlobalCaseSlotAndCPULease(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pool := scheduler.NewPool(ctx, 1, 16, 8<<30)
	defer pool.Close()
	allocator := scheduler.NewCPUAllocator([]int{5})
	entered, release := make(chan struct{}), make(chan struct{})
	caseDone := make(chan error, 1)
	go func() {
		caseDone <- pool.Do(ctx, 1, 512<<20, func(ctx context.Context) {
			lease, err := allocator.Lease(ctx)
			if err != nil {
				t.Error(err)
				return
			}
			defer lease.Release()
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
			}
		})
	}()
	<-entered
	probe := &compilerCPUProbe{}
	service := JudgeService{Pool: pool, Allocator: allocator}
	service.Compiler.Runner = probe
	compiler := service.scheduledCompiler()
	done := make(chan sandbox.Result, 1)
	go func() { done <- compiler.Run(ctx, sandbox.Command{}) }()
	select {
	case <-done:
		t.Fatal("compilation bypassed the occupied case slot")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	if err := <-caseDone; err != nil {
		t.Fatal(err)
	}
	if result := <-done; result.Err != nil || !probe.command.HasCPU || probe.command.CPU != 5 || allocator.Available() != 1 {
		t.Fatal("compiler CPU lease was missing or not released")
	}
	service.CompileAllocator = scheduler.NewCPUAllocator([]int{0})
	result := service.scheduledCompiler().Run(ctx, sandbox.Command{})
	if result.Err != nil || !probe.command.HasCPU || probe.command.CPU != 0 || service.CompileAllocator.Available() != 1 {
		t.Fatal("compiler failed to use and release its dedicated CPU")
	}
}
