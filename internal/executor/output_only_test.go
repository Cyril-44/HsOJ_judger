package executor

import (
	"strings"
	"testing"

	"github.com/cyril/HsOJ_judger/internal/judge"
)

func TestOutputOnlyUsesEachSubmittedFileAndSharedChecker(t *testing.T) {
	for _, kind := range []string{judge.CheckerDefault, judge.CheckerToken, judge.CheckerTestlib} {
		t.Run(kind, func(t *testing.T) {
			b := newJobBuilder(judge.ProblemOutputOnly, "")
			b.source([]byte("10\n"))
			b.testCase("first", "10", "10\n")
			b.source([]byte("20\n"))
			b.testCase("second", "20", "20\n")
			b.testCase("third-wrong", "30", "30\n")
			b.job.Tests[0].Group, b.job.Tests[1].Group, b.job.Tests[2].Group = 1, 2, 1
			b.job.Config.Checker = &judge.CheckerConfig{Kind: kind}
			if kind == judge.CheckerTestlib {
				// Reading all three streams verifies parity with traditional SPJ.
				code := `#include "testlib.h"
int main(int argc, char **argv) {
  registerTestlibCmd(argc, argv);
  int input = inf.readInt(), expected = ans.readInt(), actual = ouf.readInt();
  if (expected != input) quitf(_fail, "fixture input mismatch");
  if (actual != expected) quitf(_wa, "different file");
  quitf(_ok, "matched submitted file");
}`
				b.job.Config.Checker.Source = &judge.FileRef{FileID: b.addFile(judge.FileChecker, []byte(code))}
			}
			if err := b.job.Validate(); err != nil {
				t.Fatal(err)
			}
			request := testRequest(t, b.job, b.store)
			request.MaxConcurrent = 3
			result := (OutputOnlyExecutor{}).Execute(request.Context, request)
			want := []judge.Verdict{judge.VerdictAccepted, judge.VerdictAccepted, judge.VerdictWrongAnswer}
			for i, verdict := range want {
				if result.CaseResults[i].Verdict != verdict || string(b.store.artifact(result.CaseResults[i].OutputFile)) != []string{"10\n", "20\n", "20\n"}[i] {
					t.Fatalf("case %d: %+v", i, result.CaseResults[i])
				}
			}
			if kind == judge.CheckerDefault {
				if result.CaseResults[0].CheckerMessage != "output and answer are identical." || result.CaseResults[0].Message != "" {
					t.Fatalf("accepted default checker diagnostic: %+v", result.CaseResults[0])
				}
				if result.CaseResults[2].CheckerMessage != "wrong answer on line 1, word 1." || result.CaseResults[2].Message != "" {
					t.Fatalf("wrong-answer default checker diagnostic: %+v", result.CaseResults[2])
				}
			}
			if result.Verdict != judge.VerdictWrongAnswer || strings.Contains(result.Message, "compile") {
				t.Fatalf("result: %+v", result)
			}
		})
	}
}

func TestOutputOnlyMissingAnswerIsWrongAnswerNotEmptyFile(t *testing.T) {
	b := newJobBuilder(judge.ProblemOutputOnly, "")
	b.source(nil)
	b.testCase("submitted-empty", "", "")
	b.source([]byte("kept\n"))
	b.testCase("submitted", "", "kept\n")
	b.testCase("missing-empty", "", "")
	b.testCase("missing", "", "new\n")
	b.job.Tests[2].Submission, b.job.Tests[3].Submission = "", ""
	b.job.Tests[2].Group, b.job.Tests[3].Group = 2, 3
	if err := b.job.Validate(); err != nil {
		t.Fatal(err)
	}
	request := testRequest(t, b.job, b.store)
	request.MaxConcurrent = 3
	result := (OutputOnlyExecutor{}).Execute(request.Context, request)
	if result.Verdict != judge.VerdictWrongAnswer || len(result.CaseResults) != 4 {
		t.Fatalf("missing answers stopped the job: %+v", result)
	}
	for i, want := range []judge.Verdict{judge.VerdictAccepted, judge.VerdictAccepted, judge.VerdictWrongAnswer, judge.VerdictWrongAnswer} {
		item := result.CaseResults[i]
		if item.Verdict != want {
			t.Fatalf("case %d: %+v", i, item)
		}
		if i >= 2 && (item.Score != 0 || item.OutputFile != nil || item.Message != "required answer file was not submitted") {
			t.Fatalf("missing answer produced fabricated output: %+v", item)
		}
	}
}
