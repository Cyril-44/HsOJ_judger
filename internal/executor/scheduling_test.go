package executor

import (
	"testing"

	"github.com/cyril/HsOJ_judger/internal/judge"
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
