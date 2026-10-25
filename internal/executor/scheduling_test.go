package executor

import (
	"testing"

	"github.com/cyril/HsOJ_judger/internal/judge"
)

// Every case executes; dependency gating belongs to API scoring. The worker's
// diagnostic percentage still respects a min group's zero, even after an AC.
func TestAllSubtasksExecuteRegardlessOfScoringDependencies(t *testing.T) {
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
	// Group 2 (min): a later AC must not overwrite the earlier zero score.
	minFail := judge.TestCase{CaseID: "c", Group: 2, Scoring: judge.ScoringMin}
	minFail.Input = b.addFile(judge.FileInput, []byte("no\n"))
	minFail.Answer = b.addFile(judge.FileAnswer, []byte("yes"))
	minSkip := judge.TestCase{CaseID: "d", Group: 2, Scoring: judge.ScoringMin}
	minSkip.Input = b.addFile(judge.FileInput, []byte("ok\n"))
	minSkip.Answer = b.addFile(judge.FileAnswer, []byte("ok"))
	// Group 3 executes even though its dependency will prevent API scoring.
	dep := judge.TestCase{CaseID: "e", Group: 3, Scoring: judge.ScoringSum, DependsOn: []int{2}}
	dep.Input = b.addFile(judge.FileInput, []byte("ok\n"))
	dep.Answer = b.addFile(judge.FileAnswer, []byte("ok"))
	b.job.Tests = []judge.TestCase{pass, fail, minFail, minSkip, dep}
	got := runRequest(t, b.job2(), b.store)
	if got.Verdict != judge.VerdictWrongAnswer {
		t.Fatalf("verdict=%v", got.Verdict)
	}
	if got.Score != 40 {
		t.Fatalf("raw group score: got %d want 40", got.Score)
	}
	byCase := map[string]judge.CaseResult{}
	for _, item := range got.CaseResults {
		byCase[item.CaseID] = item
	}
	if byCase["d"].Verdict != judge.VerdictAccepted {
		t.Fatalf("min group tail did not execute: %+v", byCase["d"])
	}
	if byCase["e"].Verdict != judge.VerdictAccepted {
		t.Fatalf("dependent group did not execute: %+v", byCase["e"])
	}
}
