package executor

import (
	"testing"

	"github.com/cyril/HsOJ_judger/internal/judge"
)

// TestGroupScoringSemantics exercises protocol-v3 group semantics: sum groups
// run every case and average their percentages, min groups skip the remaining
// cases once one scores 0, and a failed dependency group skips its dependents.
func TestGroupScoringSemantics(t *testing.T) {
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
	// Group 2 (min): the first case fails, the second must be skipped.
	minFail := judge.TestCase{CaseID: "c", Group: 2, Scoring: judge.ScoringMin}
	minFail.Input = b.addFile(judge.FileInput, []byte("no\n"))
	minFail.Answer = b.addFile(judge.FileAnswer, []byte("yes"))
	minSkip := judge.TestCase{CaseID: "d", Group: 2, Scoring: judge.ScoringMin}
	minSkip.Input = b.addFile(judge.FileInput, []byte("ok\n"))
	minSkip.Answer = b.addFile(judge.FileAnswer, []byte("ok"))
	// Group 3 depends on group 2; with group 2 lost it skips entirely.
	dep := judge.TestCase{CaseID: "e", Group: 3, Scoring: judge.ScoringSum, DependsOn: []int{2}}
	dep.Input = b.addFile(judge.FileInput, []byte("ok\n"))
	dep.Answer = b.addFile(judge.FileAnswer, []byte("ok"))
	b.job.Tests = []judge.TestCase{pass, fail, minFail, minSkip, dep}
	got := runRequest(t, b.job2(), b.store)
	if got.Verdict != judge.VerdictWrongAnswer {
		t.Fatalf("verdict=%v", got.Verdict)
	}
	if got.Score != 20 {
		t.Fatalf("group score: got %d want 20", got.Score)
	}
	byCase := map[string]judge.CaseResult{}
	for _, item := range got.CaseResults {
		byCase[item.CaseID] = item
	}
	if byCase["d"].Verdict != judge.VerdictSkipped {
		t.Fatalf("min group tail must be skipped: %+v", byCase["d"])
	}
	if byCase["e"].Verdict != judge.VerdictSkipped {
		t.Fatalf("dependent group must be skipped: %+v", byCase["e"])
	}
}
