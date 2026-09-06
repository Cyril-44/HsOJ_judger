package runtime

import (
	"context"
	"fmt"
	"time"

	"github.com/cyril/HsOJ_judger/internal/checker"
	"github.com/cyril/HsOJ_judger/internal/compiler"
	"github.com/cyril/HsOJ_judger/internal/job"
	"github.com/cyril/HsOJ_judger/internal/result"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
	"github.com/cyril/HsOJ_judger/internal/scheduler"
	"github.com/cyril/HsOJ_judger/internal/storage"
)

type Service struct {
	Compiler    compiler.Service
	Runner      sandbox.Runner
	Allocator   *scheduler.CPUAllocator
	Idempotency storage.IdempotencyStore
}

func (s Service) Judge(ctx context.Context, j job.Job) result.JobResult {
	start := time.Now()
	out := result.JobResult{JobID: j.ID, ProblemID: j.ProblemID, StartedAt: start}
	if err := j.Validate(); err != nil {
		out.Status, out.Message, out.FinishedAt = result.StatusSystemError, err.Error(), time.Now()
		return out
	}
	if s.Idempotency != nil {
		ok, err := s.Idempotency.Claim(ctx, j.ID)
		if err != nil {
			out.Status, out.Message = result.StatusSystemError, err.Error()
			out.FinishedAt = time.Now()
			return out
		}
		if !ok {
			out.Status, out.Message = result.StatusSkipped, "job already claimed"
			out.FinishedAt = time.Now()
			return out
		}
		defer func() { _ = s.Idempotency.Complete(context.Background(), j.ID) }()
	}
	runner := s.Runner
	if runner == nil {
		runner = sandbox.LocalRunner{}
	}
	build, compileMessage, err := s.Compiler.Compile(ctx, j)
	if err != nil {
		out.Status, out.CompileError, out.Message = result.StatusCompileError, compileMessage, err.Error()
		out.FinishedAt = time.Now()
		return out
	}
	defer func() { _ = build.Cleanup() }()
	handler := Handler{Service: s, runner: runner}
	out.Tests = handler.run(ctx, j, build)
	out.Score = score(out.Tests)
	out.Status = result.StatusAccepted
	for _, tr := range out.Tests {
		if tr.Status != result.StatusAccepted {
			out.Status = tr.Status
			break
		}
	}
	out.FinishedAt = time.Now()
	return out
}

type Handler struct {
	Service Service
	runner  sandbox.Runner
}

func (h Handler) run(ctx context.Context, j job.Job, build compiler.Build) []result.TestResult {
	results := make([]result.TestResult, 0, len(j.Tests))
	policy := job.HandlerFor(j.ProblemType)
	for _, test := range j.Tests {
		tr := h.runTest(ctx, j, test, build)
		results = append(results, tr)
		if !policy.ContinueAfterFailure() && tr.Status != result.StatusAccepted {
			// Preserve deterministic ordering while avoiding needless executions.
			for _, skipped := range j.Tests[len(results):] {
				results = append(results, result.TestResult{TestID: skipped.ID, Status: result.StatusSkipped})
			}
			break
		}
	}
	return results
}

func (h Handler) runTest(ctx context.Context, j job.Job, test job.TestCase, build compiler.Build) result.TestResult {
	tr := result.TestResult{TestID: test.ID}
	var lease *scheduler.Lease
	if h.Service.Allocator != nil {
		var err error
		lease, err = h.Service.Allocator.Lease(ctx)
		if err != nil {
			tr.Status, tr.Error = result.StatusSystemError, err.Error()
			return tr
		}
		defer lease.Release()
	}
	args := build.Run
	if len(args) == 0 {
		tr.Status, tr.Error = result.StatusSystemError, "empty run command"
		return tr
	}
	limits := sandbox.Limits{Wall: j.Limits.WallDuration(), MemoryBytes: j.Limits.MemoryBytes, OutputBytes: j.Limits.OutputBytes, Processes: j.Limits.Processes}
	cmd := sandbox.Command{Program: args[0], Args: args[1:], Dir: build.Dir, Stdin: []byte(test.Input), Limits: limits}
	if lease != nil {
		cmd.Env = []string{fmt.Sprintf("OJ_CPU=%d", lease.CPU)}
		cmd.CPU = lease.CPU
	}
	res := h.runner.Run(ctx, cmd)
	tr.Time = res.Elapsed
	tr.Output = string(res.Stdout)
	if res.TimedOut {
		tr.Status, tr.Error = result.StatusTimeLimitExceeded, "time limit exceeded"
		return tr
	}
	if res.OutputLimit {
		tr.Status, tr.Error = result.StatusOutputLimit, "output limit exceeded"
		return tr
	}
	if res.Err != nil || res.ExitCode != 0 {
		tr.Status, tr.Error = result.StatusRuntimeError, string(res.Stderr)
		if tr.Error == "" && res.Err != nil {
			tr.Error = res.Err.Error()
		}
		return tr
	}
	ch := checker.For(j, h.runner)
	expected := []byte(test.ExpectedOutput)
	outcome := ch.Check(ctx, checker.Request{Job: j, Test: test, Actual: res.Stdout, Expected: expected})
	if outcome.Accepted {
		tr.Status = result.StatusAccepted
	} else {
		tr.Status, tr.Error = result.StatusWrongAnswer, outcome.Message
	}
	return tr
}

func score(tests []result.TestResult) int {
	if len(tests) == 0 {
		return 0
	}
	accepted := 0
	for _, t := range tests {
		if t.Status == result.StatusAccepted {
			accepted++
		}
	}
	return accepted * 100 / len(tests)
}
