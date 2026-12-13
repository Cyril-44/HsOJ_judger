package executor

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
	"github.com/cyril/HsOJ_judger/internal/scheduler"
	"golang.org/x/sys/unix"
)

// Use a real sandbox UID and the production umask; a same-UID local runner
// cannot detect an executable hidden behind a worker-only nested directory.
func TestRealIsolateInteractivePrivateUmask(t *testing.T) {
	if os.Getenv("JUDGE_SECURITY_REAL_ISOLATE") != "1" {
		t.Skip("requires isolate; set JUDGE_SECURITY_REAL_ISOLATE=1")
	}
	if os.Getenv("HSOJ_TEST_INTERACTIVE_UMASK") != "1" {
		command := exec.Command(os.Args[0], "-test.run=^TestRealIsolateInteractivePrivateUmask$", "-test.v")
		command.Env = append(os.Environ(), "HSOJ_TEST_INTERACTIVE_UMASK=1")
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("interactive private umask: %v\n%s", err, output)
		}
		return
	}
	syscall.Umask(0077)
	var allowed unix.CPUSet
	if err := unix.SchedGetaffinity(0, &allowed); err != nil {
		t.Fatal(err)
	}
	cpu := 0
	for !allowed.IsSet(cpu) {
		cpu++
	}
	runner := sandbox.NewIsolateRunner("/usr/bin/isolate", 980)
	for _, fixture := range []struct {
		name, language, source string
		want                   judge.Verdict
		record                 bool
		checker                bool
	}{
		{"cpp", "cpp", "#include <iostream>\nint main(){std::string s;std::getline(std::cin,s);std::cout<<s<<std::endl;}", judge.VerdictAccepted, true, false},
		{"python", "python", "import sys\nprint(sys.stdin.readline().strip(),flush=True)\n", judge.VerdictAccepted, true, false},
		{"wrong reply", "cpp", "#include <iostream>\nint main(){std::string s;std::getline(std::cin,s);std::cout<<\"NO\"<<std::endl;}", judge.VerdictWrongAnswer, true, false},
		{"record disabled", "python", "import sys\nprint(sys.stdin.readline().strip(),flush=True)\n", judge.VerdictAccepted, false, false}, {"checker accepts", "python", "import sys\nprint(sys.stdin.readline().strip(),flush=True)\n", judge.VerdictAccepted, true, true},
		{"checker rejects", "python", "import sys\nprint(sys.stdin.readline().strip(),flush=True)\n", judge.VerdictWrongAnswer, true, true},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			b := newJobBuilder(judge.ProblemInteractive, fixture.language)
			b.source([]byte(fixture.source))
			b.testCase("ping", "GO\n", "")
			b.job.Tests[0].RecordInteraction = &fixture.record
			interactor := pingInteractorSource()
			if fixture.checker {
				interactor = strings.Replace(interactor, `quitf(_ok, "echo received");`, `tout << std::string(4096, 'x') << " 42\n"; tout.flush(); quitf(_ok, "exchange complete");`, 1)
				b.job.Config.Checker = &judge.CheckerConfig{Kind: judge.CheckerTestlib, Source: &judge.FileRef{FileID: b.addFile(judge.FileChecker, []byte(`#include "testlib.h"
int main(int argc,char**argv){registerTestlibCmd(argc,argv);ouf.readToken();int n=ouf.readInt();int expected=ans.readInt();if(n!=expected)quitf(_wa,"result differs");quitf(_ok,"full result checked");}`))}}
				answer := "42"
				if fixture.name == "checker rejects" {
					answer = "43"
				}
				b.job.Tests[0].Answer = b.addFile(judge.FileAnswer, []byte(answer))
			}
			b.job.Config.Interactor = &judge.FileRef{FileID: b.addFile(judge.FileInteractor, []byte(interactor))}
			b.job.Limits = judge.Limits{CPUMs: 1000, WallMs: 4000, MemoryBytes: 256 << 20, OutputBytes: 1 << 20, Processes: 32}
			request := testRequest(t, b.job2(), b.store)
			request.Runner = runner
			request.GroupRunner = sandbox.NewGroupRunner(runner)
			request.Allocator = scheduler.NewCPUAllocator([]int{cpu})
			// Compilation is an ordinary local fixture operation; contestant and
			// interactor execution both use real isolate and disjoint test box IDs.
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			result := (InteractiveExecutor{}).Execute(ctx, request)
			if result.Verdict != fixture.want {
				t.Fatalf("result=%+v cases=%+v", result, result.CaseResults)
			}
			point := result.CaseResults[0]
			if fixture.want == judge.VerdictAccepted && fixture.record && (previewText(point.OutputPreview) != "PING\n" || previewText(point.FeedPreview) != "PING\n") {
				t.Fatalf("missing interaction: %+v", point)
			}
			if point.OutputFile != nil || point.FeedFile != nil || (point.OutputPreview != nil) != fixture.record || (point.FeedPreview != nil) != fixture.record {
				t.Fatalf("interactive transcript did not respect recording settings: %+v", point)
			}
		})
	}
}
