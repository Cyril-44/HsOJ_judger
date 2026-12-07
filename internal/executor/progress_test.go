package executor

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/cyril/HsOJ_judger/internal/checker"
	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
	"github.com/cyril/HsOJ_judger/internal/scheduler"
	"os"
	"path/filepath"
)

func TestLiveCasesRespectParallelismAndCPUOwnership(t *testing.T) {
	for _, parallel := range []int{1, 2} {
		t.Run(fmt.Sprint(parallel), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			request := Request{Job: judge.Job{JobID: "job", RunID: "run", Attempt: 1}, MaxConcurrent: parallel, Allocator: scheduler.NewCPUAllocator([]int{2, 5})}
			for i := 0; i < 4; i++ {
				request.Job.Tests = append(request.Job.Tests, judge.TestCase{CaseID: fmt.Sprint(i), Group: i/2 + 1})
			}
			events := make(chan judge.JobProgress, 16)
			request.Progress = func(event judge.JobProgress) { events <- event }
			releases := make([]chan struct{}, 4)
			for i := range releases {
				releases[i] = make(chan struct{})
			}
			started := make(chan int, 4)
			var mu sync.Mutex
			active, peak := map[int]bool{}, 0
			done := make(chan []judge.CaseResult, 1)
			go func() {
				done <- runCases(ctx, request, func(ctx context.Context, index int) judge.CaseResult {
					lease, err := request.Allocator.Lease(ctx)
					if err != nil {
						return caseResult(request.Job, index, request.Job.Tests[index], judge.VerdictSystemError, 0)
					}
					defer lease.Release()
					mu.Lock()
					if active[lease.CPU] || (lease.CPU != 2 && lease.CPU != 5) {
						t.Error("case CPU was shared or outside the configured set")
					}
					active[lease.CPU] = true
					if len(active) > peak {
						peak = len(active)
					}
					mu.Unlock()
					started <- index
					select {
					case <-releases[index]:
					case <-ctx.Done():
					}
					mu.Lock()
					delete(active, lease.CPU)
					mu.Unlock()
					return caseResult(request.Job, index, request.Job.Tests[index], judge.VerdictAccepted, 100)
				})
			}()
			waitStarted := func() int {
				t.Helper()
				select {
				case i := <-started:
					return i
				case <-ctx.Done():
					t.Fatal("case pool stalled")
					return -1
				}
			}
			first := waitStarted()
			if parallel == 2 {
				second := waitStarted()
				if request.Job.Tests[first].Group == request.Job.Tests[second].Group {
					t.Fatal("another subtask waited for the first group to finish")
				}
				close(releases[second]) // Complete out of order while the first case is held.
				third := waitStarted()
				close(releases[third])
				fourth := waitStarted()
				close(releases[fourth])
				close(releases[first])
			} else {
				select {
				case <-started:
					t.Fatal("single-core mode overlapped cases")
				case <-time.After(20 * time.Millisecond):
				}
				close(releases[first])
				for i := 0; i < 3; i++ {
					close(releases[waitStarted()])
				}
			}
			var results []judge.CaseResult
			select {
			case results = <-done:
			case <-ctx.Done():
				t.Fatal("pool did not finish")
			}
			if peak != parallel || request.Allocator.Available() != 2 {
				t.Fatalf("peak=%d, CPUs available=%d", peak, request.Allocator.Available())
			}
			close(events)
			states := map[int]string{}
			for event := range events {
				if err := event.Validate(); err != nil {
					t.Fatal(err)
				}
				i := event.Case.CaseNo - 1
				if event.Case.CaseID != request.Job.Tests[i].CaseID {
					t.Fatal("progress changed the case identity")
				}
				if event.Phase == judge.ProgressCaseStarted && states[i] != "" {
					t.Fatal("duplicate start")
				}
				if event.Phase == judge.ProgressCaseFinished && states[i] != judge.ProgressCaseStarted {
					t.Fatal("finish without start")
				}
				states[i] = event.Phase
			}
			for i, result := range results {
				if result.CaseNo != i+1 || result.Verdict != judge.VerdictAccepted || states[i] != judge.ProgressCaseFinished {
					t.Fatal("out-of-order completion corrupted results")
				}
			}
		})
	}
}

func TestLiveProgressFinishesSkippedCasesWithoutStartingThem(t *testing.T) {
	job := judge.Job{JobID: "job", RunID: "run", Attempt: 1, Tests: []judge.TestCase{
		{CaseID: "first", Group: 1, Scoring: judge.ScoringMin},
		{CaseID: "tail", Group: 1, Scoring: judge.ScoringMin},
		{CaseID: "dependent", Group: 2, DependsOn: []int{1}},
	}}
	var events []judge.JobProgress
	request := Request{Job: job, MaxConcurrent: 1, Progress: func(p judge.JobProgress) { events = append(events, p) }}
	results := runCases(context.Background(), request, func(_ context.Context, index int) judge.CaseResult {
		if index == 0 {
			return caseResult(job, index, job.Tests[index], judge.VerdictWrongAnswer, 0)
		}
		return caseResult(job, index, job.Tests[index], judge.VerdictAccepted, 100)
	})
	if len(events) != 4 || events[0].Phase != judge.ProgressCaseStarted || events[0].Case.CaseNo != 1 {
		t.Fatalf("unexpected progress: %+v", events)
	}
	seen := map[int]bool{}
	for _, event := range events[1:] {
		if err := event.Validate(); err != nil {
			t.Fatal(err)
		}
		i := event.Case.CaseNo
		if event.Phase != judge.ProgressCaseFinished || seen[i] ||
			event.Case.Verdict != string(results[i-1].Verdict) {
			t.Fatalf("case progress was lost or mixed: %+v", event)
		}
		seen[i] = true
	}
	for i := 1; i < 3; i++ {
		if results[i].Verdict != judge.VerdictSkipped {
			t.Fatal("case was not skipped")
		}
	}
}

type parallelProgramFixture struct {
	mu       sync.Mutex
	active   map[int]bool
	entered  int
	together chan struct{}
	invalid  bool
}

func (r *parallelProgramFixture) Name() string { return "local-parallel-fixture" }
func (r *parallelProgramFixture) Run(ctx context.Context, command sandbox.Command) sandbox.Result {
	r.mu.Lock()
	if !command.HasCPU || (command.CPU != 2 && command.CPU != 5) || r.active[command.CPU] {
		r.invalid = true
	}
	r.active[command.CPU] = true
	r.entered++
	if r.entered == 2 {
		close(r.together)
	}
	r.mu.Unlock()
	defer func() { r.mu.Lock(); delete(r.active, command.CPU); r.mu.Unlock() }()
	select {
	case <-r.together:
	case <-ctx.Done():
		return sandbox.Result{SandboxError: true, Err: ctx.Err()}
	}
	result := (sandbox.LocalRunner{AllowInsecure: true}).Run(ctx, command)
	// Distinguish measured CPU time from elapsed time in both live and final rows.
	result.CPUTime = 7 * time.Millisecond
	result.Elapsed = 53 * time.Millisecond
	return result
}
func TestTraditionalParallelExecutionKeepsOutputsCPUsAndLiveTimingSeparate(t *testing.T) {
	b := newJobBuilder(judge.ProblemTraditional, "python")
	b.source([]byte("import sys; print(sys.stdin.read(), end='')\n"))
	b.testCase("first", "one\n", "one\n")
	b.testCase("second", "two\n", "two\n")
	b.job.Tests[0].Group = 1
	b.job.Tests[1].Group = 2
	b.job.Tests[1].DependsOn = []int{1}
	request := testRequest(t, b.job, b.store)
	request.MaxConcurrent = 2
	request.Allocator = scheduler.NewCPUAllocator([]int{2, 5})
	runner := &parallelProgramFixture{active: map[int]bool{}, together: make(chan struct{})}
	request.Runner = runner
	var live []judge.JobProgress
	request.Progress = func(p judge.JobProgress) { live = append(live, p) }
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	request.Pool = scheduler.NewPool(ctx, 2, 16)
	defer request.Pool.Close()
	result := (TraditionalExecutor{}).Execute(ctx, request)
	if result.Verdict != judge.VerdictAccepted || len(result.CaseResults) != 2 || runner.invalid || runner.entered != 2 {
		t.Fatalf("parallel execution: %+v", result)
	}
	for i, c := range result.CaseResults {
		expected := []string{"one\n", "two\n"}[i]
		if string(b.store.artifact(c.OutputFile)) != expected || c.TimeMS != 7 || c.WallTimeMS != 53 {
			t.Fatalf("case output/timing was mixed: %+v", c)
		}
	}
	for _, event := range live {
		if event.Phase == judge.ProgressCaseFinished && (event.Case.TimeMS != 7 || event.Case.WallTimeMS != 53) {
			t.Fatal("live timing differs from the final result")
		}
	}
	if len(live) != 5 || live[0].Phase != judge.ProgressCompiled || request.Allocator.Available() != 2 {
		t.Fatal("live events or CPU leases were lost")
	}
}

type outputCheckerCPUFixture struct{ command sandbox.Command }

func (*outputCheckerCPUFixture) Name() string { return "output-checker-cpu-fixture" }
func (r *outputCheckerCPUFixture) Run(_ context.Context, c sandbox.Command) sandbox.Result {
	r.command = c
	return sandbox.Result{}
}
func TestOutputOnlyCustomCheckerLeasesAndReturnsConfiguredCPU(t *testing.T) {
	b := newJobBuilder(judge.ProblemOutputOnly, "")
	b.source([]byte("42\n"))
	b.testCase("case", "", "42\n")
	request := testRequest(t, b.job, b.store)
	request.Allocator = scheduler.NewCPUAllocator([]int{5})
	runner := &outputCheckerCPUFixture{}
	request.Runner = runner
	answer := filepath.Join(request.WorkRoot, "submission.answer")
	if err := os.WriteFile(answer, []byte("42\n"), 0600); err != nil {
		t.Fatal(err)
	}
	result := gradeOutputOnlyCase(context.Background(), request, &checkerPlan{config: checker.Config{Kind: checker.KindTestlib}, executable: "/fixture/checker"}, 0, answer)
	if result.Verdict != judge.VerdictAccepted || !runner.command.HasCPU || runner.command.CPU != 5 || request.Allocator.Available() != 1 {
		t.Fatalf("output checker CPU lease: %+v", result)
	}
}
