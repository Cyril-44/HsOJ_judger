package executor

import (
	"context"
	"testing"

	"github.com/cyril/HsOJ_judger/internal/compiler"
	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/object"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
	"github.com/cyril/HsOJ_judger/internal/scheduler"
)

func TestMemoryLimitClassification(t *testing.T) {
	b := newJobBuilder(judge.ProblemTraditional, "python")
	b.source([]byte("print('ok')\n"))
	b.testCase("case-1", "", "ok\n")
	runner := memoryLimitRunner{}
	workRoot := t.TempDir()
	got := (TraditionalExecutor{}).Execute(context.Background(), Request{
		Context: context.Background(), Job: b.job2(), WorkRoot: workRoot,
		Loader: object.NewRegistry(b.store), Files: NewFileStore(b.job2(), object.NewRegistry(b.store), workRoot),
		Compiler: compiler.FileService{Runner: runner, Languages: map[string]compiler.Language{
			"python": {Name: "Python", Extension: ".py", Run: []string{"python3", "{source}"}, Interpreted: true},
		}},
		Runner: runner, Allocator: scheduler.NewCPUAllocator([]int{0}),
		TestlibDir: testlibDirForTest(), TestlibSHA: testlibSHAForTest(),
	})
	if got.Verdict != judge.VerdictMemoryLimit || got.CaseResults[0].Verdict != judge.VerdictMemoryLimit {
		t.Fatalf("result=%+v case=%+v", got, got.CaseResults[0])
	}
}

type memoryLimitRunner struct{}

func (memoryLimitRunner) Name() string { return "memory-fake" }

func (memoryLimitRunner) Run(context.Context, sandbox.Command) sandbox.Result {
	return sandbox.Result{MemoryLimit: true}
}
