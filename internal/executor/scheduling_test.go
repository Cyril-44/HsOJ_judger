package executor

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/cyril/HsOJ_judger/internal/judge"
)

func TestGroupsWeightsAndDependencies(t *testing.T) {
	root := filepath.Join(os.TempDir(), "problem", "group-submission", "1")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(filepath.Join(os.TempDir(), "problem", "group-submission"))
	source := writeObject(t, root, "source.py", []byte("print(input(), end='')\n"))
	job := baseJob(judge.ProblemTraditional, source)
	job.SubmissionID = "group-submission"
	job.Transfer.RootPath = root
	makeCase := func(name, input, expected, group string, weight float64, dependencies ...string) judge.TestCase {
		inputRef := writeObject(t, root, name+".in", []byte(input))
		expectedRef := writeObject(t, root, name+".expected", []byte(expected))
		return judge.TestCase{
			CaseID: name, Group: group, Weight: weight, DependsOn: dependencies,
			Input: &inputRef, ExpectedOutput: &expectedRef,
		}
	}
	job.Tests = []judge.TestCase{
		makeCase("one", "1\n", "wrong", "group-a", 2),
		makeCase("two", "2\n", "2", "group-a", 2),
		makeCase("three", "3\n", "3", "group-b", 1, "one"),
	}
	got := run(t, job, judge.ProblemTraditional)
	if got.Score != 0 {
		t.Fatalf("dependent group score: %+v", got)
	}
	if got.CaseResults[2].Verdict != judge.VerdictSkippedDependency {
		t.Fatalf("dependency was not skipped: %+v", got.CaseResults)
	}
	fixed := writeObject(t, root, "one.fixed", []byte("1"))
	job.Tests[0].ExpectedOutput = &fixed
	got = run(t, job, judge.ProblemTraditional)
	if got.Score != 100 {
		t.Fatalf("all group score: %+v", got)
	}
}
