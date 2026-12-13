package executor

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
	"github.com/cyril/HsOJ_judger/internal/scheduler"
)

func TestTraditionalSkipsMinTailAndDependentGroup(t *testing.T) {
	b := newJobBuilder(judge.ProblemTraditional, "python")
	b.source([]byte("print(input(), end='')\n"))
	b.job.Tests = nil
	// Group 1 (sum): one passing case and one failing case.
	pass := judge.TestCase{CaseID: "a", Group: 1, Scoring: judge.ScoringSum}
	pass.Input = b.addFile(judge.FileInput, []byte("ok\n"))
	pass.Answer = b.addFile(judge.FileAnswer, []byte("ok"))
	fail := judge.TestCase{CaseID: "b", Group: 1, Scoring: judge.ScoringSum}
	fail.Input = b.addFile(judge.FileInput, []byte("no\n"))
	fail.Answer = b.addFile(judge.FileAnswer, []byte("yes"))
	// Group 2 (min): a zero leaves nothing for its queued tail to earn.
	minFail := judge.TestCase{CaseID: "c", Group: 2, Scoring: judge.ScoringMin}
	minFail.Input = b.addFile(judge.FileInput, []byte("no\n"))
	minFail.Answer = b.addFile(judge.FileAnswer, []byte("yes"))
	minSkip := judge.TestCase{CaseID: "d", Group: 2, Scoring: judge.ScoringMin}
	minSkip.Input = b.addFile(judge.FileInput, []byte("ok\n"))
	minSkip.Answer = b.addFile(judge.FileAnswer, []byte("ok"))
	// Group 3 is still queued when its prerequisite fails.
	dep := judge.TestCase{CaseID: "e", Group: 3, Scoring: judge.ScoringSum, DependsOn: []int{2}}
	dep.Input = b.addFile(judge.FileInput, []byte("ok\n"))
	dep.Answer = b.addFile(judge.FileAnswer, []byte("ok"))
	b.job.Tests = []judge.TestCase{pass, fail, minFail, minSkip, dep}
	got := runRequest(t, b.job2(), b.store)
	if got.Verdict != judge.VerdictWrongAnswer {
		t.Fatalf("verdict=%v", got.Verdict)
	}
	if got.Score != 20 {
		t.Fatalf("raw group score: got %d want 20", got.Score)
	}
	byCase := map[string]judge.CaseResult{}
	for _, item := range got.CaseResults {
		byCase[item.CaseID] = item
	}
	if byCase["a"].Verdict != judge.VerdictAccepted || byCase["b"].Verdict != judge.VerdictWrongAnswer {
		t.Fatalf("unrelated group did not execute: %+v", byCase)
	}
	for _, id := range []string{"d", "e"} {
		item := byCase[id]
		if item.Verdict != judge.VerdictSkipped || item.Score != 0 || item.Message == "" {
			t.Fatalf("case %s should be skipped with a reason: %+v", id, item)
		}
	}
	if err := got.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestCaseMemoryUsesActualOverlapAndGroupLimit(t *testing.T) {
	for _, kind := range []string{judge.ProblemTraditional, judge.ProblemInteractive, judge.ProblemCommunication} {
		job := judge.Job{ProblemType: kind, Limits: judge.Limits{MemoryBytes: 2 << 30}}
		test := judge.TestCase{Limits: &judge.Limits{MemoryBytes: 256 << 20}}
		want := int64(256 << 20)
		if kind != judge.ProblemTraditional {
			want += 512 << 20
		}
		if got := caseMemory(job, test); got != want {
			t.Errorf("%s: got %d want %d", kind, got, want)
		}
	}
}

func TestCheckerMemoryReservedOnlyWhenRun(t *testing.T) {
	job := judge.Job{ProblemType: judge.ProblemTraditional, Limits: judge.Limits{MemoryBytes: 64 << 20}}
	if got := caseMemory(job, judge.TestCase{}); got != 64<<20 {
		t.Fatalf("default comparison reserved %d bytes", got)
	}
	job.Config.Checker = &judge.CheckerConfig{Kind: judge.CheckerTestlib}
	if got := caseMemory(job, judge.TestCase{}); got != 256<<20 {
		t.Fatalf("special checker reserved %d bytes", got)
	}
	job.RunOnly = true
	if got := caseMemory(job, judge.TestCase{}); got != 64<<20 {
		t.Fatalf("run-only reserved %d bytes", got)
	}
}

type programRecorder struct {
	sandbox.Runner
	commands chan sandbox.Command
}

func (r programRecorder) Run(ctx context.Context, c sandbox.Command) sandbox.Result {
	r.commands <- c
	return r.Runner.Run(ctx, c)
}

func TestParallelCasesShareOnlyReadOnlyProgram(t *testing.T) {
	b := newJobBuilder(judge.ProblemTraditional, "cpp")
	b.source([]byte("int main() {}"))
	b.job.Tests = nil
	for _, id := range []string{"a", "b"} {
		b.job.Tests = append(b.job.Tests, judge.TestCase{CaseID: id, Group: 1, Scoring: judge.ScoringSum, Input: b.addFile(judge.FileInput, nil), Answer: b.addFile(judge.FileAnswer, nil)})
	}
	r := testRequest(t, b.job2(), b.store)
	r.MaxConcurrent = 2
	r.Allocator = scheduler.NewCPUAllocator([]int{0, 1})
	commands := make(chan sandbox.Command, 2)
	r.Runner = programRecorder{r.Runner, commands}
	result := (TraditionalExecutor{}).Execute(context.Background(), r)
	if result.Verdict != judge.VerdictAccepted || len(commands) != 2 {
		t.Fatalf("verdict %v, cases %d", result.Verdict, len(commands))
	}
	a, c := <-commands, <-commands
	if a.Dir == c.Dir || a.Program != c.Program {
		t.Fatal("expected distinct workspaces and one shared executable")
	}
	for _, cmd := range []sandbox.Command{a, c} {
		if len(cmd.Mounts) != 1 || !cmd.Mounts[0].ReadOnly || cmd.Mounts[0].Host != filepath.Dir(cmd.Program) || cmd.Mounts[0].Host == r.WorkRoot {
			t.Fatalf("incorrect program mount: %+v", cmd.Mounts)
		}
	}
}
