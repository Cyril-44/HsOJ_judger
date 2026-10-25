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
				if result.CaseResults[i].Verdict != verdict || result.CaseResults[i].Output != []string{"10\n", "20\n", "20\n"}[i] {
					t.Fatalf("case %d: %+v", i, result.CaseResults[i])
				}
			}
			if result.Verdict != judge.VerdictWrongAnswer || strings.Contains(result.Message, "compile") {
				t.Fatalf("result: %+v", result)
			}
		})
	}
}
