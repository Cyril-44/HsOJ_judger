package runtime

import (
	"context"
	"os"
	"testing"

	"github.com/cyril/HsOJ_judger/internal/compiler"
	"github.com/cyril/HsOJ_judger/internal/job"
	"github.com/cyril/HsOJ_judger/internal/result"
)

func TestServiceJudgeGoProgram(t *testing.T) {
	work := ".judge-runtime-test"
	_ = os.RemoveAll(work)
	defer os.RemoveAll(work)
	s := Service{Compiler: compiler.Service{WorkDir: work}}
	j := job.Job{
		ID: "runtime-test", ProblemID: "echo", Language: "go",
		Source: "package main\nimport \"fmt\"\nfunc main(){fmt.Println(\"ok\")}",
		Tests:  []job.TestCase{{ID: "1", ExpectedOutput: "ok\n"}},
		Limits: job.Limits{Wall: 5000, OutputBytes: 1024},
	}
	got := s.Judge(context.Background(), j)
	if got.Status != result.StatusAccepted {
		t.Fatalf("status=%s message=%s compile=%s tests=%+v", got.Status, got.Message, got.CompileError, got.Tests)
	}
}
