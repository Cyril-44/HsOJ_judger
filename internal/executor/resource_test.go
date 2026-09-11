package executor

import (
	"context"
	"testing"
	"time"

	"github.com/cyril/HsOJ_judger/internal/compiler"
	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/object"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
	"github.com/cyril/HsOJ_judger/internal/scheduler"
)

func TestMemoryLimitClassification(t *testing.T) {
	job := jobFixture(`print("ok")`, "", "ok")
	runner := memoryLimitRunner{}
	got := (TraditionalExecutor{}).Execute(context.Background(), Request{
		Context: context.Background(), Job: job, WorkRoot: t.TempDir(),
		Loader: object.NewRegistry(object.TempDirectoryLoader{}),
		Compiler: compiler.FileService{Runner: runner, Languages: map[string]compiler.Language{
			"python": {Name: "Python", Extension: ".py", Run: []string{"python3", "{source}"}, Interpreted: true},
		}},
		Runner: runner, Allocator: scheduler.NewCPUAllocator([]int{0}),
	})
	if got.Verdict != judge.VerdictMemoryLimit || got.CaseResults[0].Verdict != judge.VerdictMemoryLimit {
		t.Fatalf("result=%+v case=%+v", got, got.CaseResults[0])
	}
}

type memoryLimitRunner struct{}

func (memoryLimitRunner) Name() string { return "memory-fake" }

func (memoryLimitRunner) Run(context.Context, sandbox.Command) sandbox.Result {
	return sandbox.Result{
		Elapsed: time.Millisecond, MaxMemoryKB: 123456, MemoryLimit: true,
		ExitCode: -1, Err: context.DeadlineExceeded,
	}
}
