package executor

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
)

const twoPhaseInteractor = `#include "testlib.h"
#include <fstream>
#include <iostream>
int main(int argc, char** argv) {
 if(argc != 6) return 3;
 registerInteraction(4, argv);
 int value = inf.readInt();
 std::cout << "A " << value << std::endl;
 int first = ouf.readInt();
 if(first != value*2) quitf(_wa,"wrong A");
 std::ifstream fromB(argv[4]);
 std::ofstream toB(argv[5]);
 toB << "B " << first << std::endl;
 int result;
 if(!(fromB >> result)) quitf(_wa,"missing B reply");
 if(result != ans.readInt()) quitf(_wa,"wrong B");
 quitf(_ok,"A and B accepted");
}`
const sharedProgram = `#include <fstream>
#include <iostream>
int main(){
 if(std::ifstream("phase-local").good()) return 9;
 std::ofstream("phase-local") << "fresh workspace";
 char phase; int n;
 if(!(std::cin >> phase >> n)) return 8;
 std::cerr << phase << " diagnostic\n";
 std::cout << (phase=='A' ? n*2 : n+1) << std::endl;
}`

type observedRunner struct {
	sandbox.LocalRunner
	compiles, phases int
	directories      []string
}

func (r *observedRunner) Run(ctx context.Context, c sandbox.Command) sandbox.Result {
	if strings.HasSuffix(c.Program, "g++") {
		for _, arg := range c.Args {
			if strings.HasSuffix(arg, ".cpp") {
				data, _ := os.ReadFile(arg)
				if string(data) == sharedProgram {
					r.compiles++
				}
			}
		}
	}
	return r.LocalRunner.Run(ctx, c)
}
func (r *observedRunner) RunGroup(ctx context.Context, specs []sandbox.ProcessSpec) []sandbox.ProcessResult {
	for _, spec := range specs {
		if spec.Name != "interactor" {
			r.phases++
			r.directories = append(r.directories, spec.Command.Dir)
		}
	}
	return r.LocalRunner.RunGroup(ctx, specs)
}
func TestSharedSourceRunsTwiceCompilesOnceAndKeepsArtifacts(t *testing.T) {
	b := newJobBuilder(judge.ProblemCommunication, "cpp")
	b.source([]byte(sharedProgram))
	b.testCase("case-1", "5\n", "11\n")
	b.job.Config.Interactor = &judge.FileRef{FileID: b.addFile(judge.FileInteractor, []byte(twoPhaseInteractor))}
	b.job.Config.Communication = &judge.CommunicationConfig{Mode: judge.CommunicationSharedSource}
	b.job.SubmissionID = uuidOf("submission", nil)
	job := b.job2()
	if err := job.Validate(); err != nil {
		t.Fatal(err)
	}
	request := testRequest(t, job, b.store)
	runner := &observedRunner{LocalRunner: sandbox.LocalRunner{AllowInsecure: true}}
	request.Runner = runner
	request.Compiler.Runner = runner
	request.GroupRunner = runner
	result := (CommunicationExecutor{}).Execute(context.Background(), request)
	if result.Verdict != judge.VerdictAccepted {
		t.Fatalf("result=%+v", result)
	}
	c := result.CaseResults[0]
	if string(b.store.artifact(c.StageAOutputFile)) != "10\n" || string(b.store.artifact(c.OutputFile)) != "11\n" || c.FeedFile != nil || !strings.Contains(string(b.store.artifact(c.StderrFile)), "A diagnostic") || !strings.Contains(string(b.store.artifact(c.StderrFile)), "B diagnostic") {
		t.Fatalf("artifacts=%+v", c)
	}
	if b.store.upload(c.StageAOutputFile).kind != "stageAOutput" || b.store.upload(c.OutputFile).kind != "output" {
		t.Fatalf("communication artifacts used unexpected kinds: A=%+v B=%+v", b.store.upload(c.StageAOutputFile), b.store.upload(c.OutputFile))
	}
	if runner.compiles != 1 || runner.phases != 2 || runner.directories[0] == runner.directories[1] {
		t.Fatalf("compiles=%d phases=%d directories=%v", runner.compiles, runner.phases, runner.directories)
	}
	if err := result.Validate(); err != nil {
		t.Fatal(err)
	}
}
func TestCommunicationStopsAfterFailedA(t *testing.T) {
	b := newJobBuilder(judge.ProblemCommunication, "python")
	b.source([]byte("import sys\nsys.stdin.readline()\nprint(0, flush=True)\n"))
	b.testCase("case-1", "5\n", "11\n")
	b.job.Config.Interactor = &judge.FileRef{FileID: b.addFile(judge.FileInteractor, []byte(twoPhaseInteractor))}
	b.job.Config.Communication = &judge.CommunicationConfig{Mode: judge.CommunicationSharedSource}
	job := b.job2()
	request := testRequest(t, job, b.store)
	runner := &observedRunner{LocalRunner: sandbox.LocalRunner{AllowInsecure: true}}
	request.Runner = runner
	request.Compiler.Runner = runner
	request.GroupRunner = runner
	result := (CommunicationExecutor{}).Execute(context.Background(), request)
	if result.Verdict != judge.VerdictWrongAnswer || string(b.store.artifact(result.CaseResults[0].StageAOutputFile)) != "0\n" {
		t.Fatalf("phases=%d result=%+v", runner.phases, result)
	}
}
func TestLinkedSourceCompilationReturnsCE(t *testing.T) {
	b := newJobBuilder(judge.ProblemCommunication, "cpp")
	b.source([]byte("this source does not compile"))
	b.testCase("case-1", "5\n", "11\n")
	b.job.Config.Interactor = &judge.FileRef{FileID: b.addFile(judge.FileInteractor, []byte(twoPhaseInteractor))}
	b.job.Config.Communication = &judge.CommunicationConfig{Mode: judge.CommunicationSingleSource, Harness: &judge.FileRef{FileID: b.addFile(judge.FileHarness, []byte("int main(){}"))}}
	result := runRequest(t, b.job2(), b.store)
	if result.Verdict != judge.VerdictCompileError || result.CompileFile == nil || result.CaseResults[0].CheckerMessage != "" {
		t.Fatalf("result=%+v", result)
	}
}

func TestSequentialPhaseResourceAccounting(t *testing.T) {
	b := newJobBuilder(judge.ProblemCommunication, "python")
	b.source([]byte("pass"))
	b.testCase("case-1", "", "")
	job := b.job2()
	request := testRequest(t, job, b.store)
	// A deterministic runner checks sums and peaks independently of host timing.
	runner := &phaseUsageRunner{}
	request.GroupRunner = runner
	executable := request.WorkRoot + "/interactor-stub"
	if err := os.WriteFile(executable, []byte("stub"), 0700); err != nil {
		t.Fatal(err)
	}
	stage := linkedProgramFactory(executable)
	result := runCommunicationCase(context.Background(), request, 0, map[string]programFactory{judge.RoleMain: stage, judge.RolePartner: stage}, executable)
	if result.StageATimeMS == nil || *result.StageATimeMS != 10 || result.StageBTimeMS == nil || *result.StageBTimeMS != 20 || result.TimeMS != 30 || result.WallTimeMS != 60 || result.MemoryKB != 200 || result.Verdict != judge.VerdictAccepted {
		t.Fatalf("usage=%+v", result)
	}
}

type phaseUsageRunner struct {
	sandbox.LocalRunner
	phases int
}

func (r *phaseUsageRunner) RunGroup(_ context.Context, specs []sandbox.ProcessSpec) []sandbox.ProcessResult {
	for _, spec := range specs {
		if spec.OnExit != nil {
			spec.OnExit()
		}
	}
	return []sandbox.ProcessResult{
		{Name: judge.RoleMain, Result: sandbox.Result{CPUTime: 10 * time.Millisecond, Elapsed: 20 * time.Millisecond, MaxMemoryKB: 100}},
		{Name: judge.RolePartner, Result: sandbox.Result{CPUTime: 20 * time.Millisecond, Elapsed: 40 * time.Millisecond, MaxMemoryKB: 200}},
		{Name: "interactor", Result: sandbox.Result{CPUTime: time.Second, MaxMemoryKB: 900}},
	}
}
func (*phaseUsageRunner) Name() string { return "phase-usage-fixture" }

func TestLiveInteractorPreservesLargeAStateForB(t *testing.T) {
	payload := strings.Repeat("transfer", 20000)
	b := newJobBuilder(judge.ProblemCommunication, "cpp")
	b.source([]byte(`#include <iostream>
#include <string>
int main(){char phase;std::string value;if(!(std::cin>>phase>>value))return 1;if(phase=='A')std::cout<<value<<std::endl;else std::cout<<value.size()<<std::endl;}`))
	b.testCase("large", payload+"\n", fmt.Sprint(len(payload))+"\n")
	b.job.Config.Communication = &judge.CommunicationConfig{Mode: judge.CommunicationSharedSource}
	b.job.Config.Interactor = &judge.FileRef{FileID: b.addFile(judge.FileInteractor, []byte(`#include "testlib.h"
#include <iostream>
#include <fstream>
int main(int argc,char** argv){registerInteraction(4,argv);std::string expected=inf.readToken();std::cout<<"A "<<expected<<std::endl;std::string actual=ouf.readToken();if(actual!=expected)quitf(_wa,"A lost data");std::ifstream fromB(argv[4]);std::ofstream toB(argv[5]);toB<<"B "<<actual<<std::endl;int result;if(!(fromB>>result)||result!=ans.readInt())quitf(_wa,"B lost data");quitf(_ok,"complete state transferred");}`))}
	result := runRequest(t, b.job2(), b.store)
	if result.Verdict != judge.VerdictAccepted || string(b.store.artifact(result.CaseResults[0].StageAOutputFile)) != payload+"\n" {
		t.Fatalf("large transfer failed: %+v", result)
	}
}

func TestRealIsolateCommunicationPipes(t *testing.T) {
	if os.Getenv("JUDGE_SECURITY_REAL_ISOLATE") != "1" {
		t.Skip("requires an isolate judge host")
	}
	b := newJobBuilder(judge.ProblemCommunication, "cpp")
	b.source([]byte(sharedProgram))
	b.testCase("isolated", "5\n", "11\n")
	b.job.Config.Interactor = &judge.FileRef{FileID: b.addFile(judge.FileInteractor, []byte(twoPhaseInteractor))}
	b.job.Config.Communication = &judge.CommunicationConfig{Mode: judge.CommunicationSharedSource}
	request := testRequest(t, b.job2(), b.store)
	runner := sandbox.NewIsolateRunner("/usr/bin/isolate", 960)
	request.Runner = runner
	request.GroupRunner = sandbox.NewGroupRunner(runner)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	result := (CommunicationExecutor{}).Execute(ctx, request)
	if result.Verdict != judge.VerdictAccepted || len(result.CaseResults) != 1 {
		t.Fatalf("isolated communication failed: %+v", result)
	}
	c := result.CaseResults[0]
	if string(b.store.artifact(c.StageAOutputFile)) != "10\n" || string(b.store.artifact(c.OutputFile)) != "11\n" || c.StageATimeMS == nil || c.StageBTimeMS == nil {
		t.Fatalf("isolated streams missing: %+v", c)
	}
}
