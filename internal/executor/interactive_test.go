package executor

import (
	"strings"
	"testing"

	"github.com/cyril/HsOJ_judger/internal/judge"
)

func pingInteractorSource() string {
	return strings.Join([]string{
		"#include \"testlib.h\"",
		"#include <bits/stdc++.h>",
		"using namespace std;",
		"int main(int argc, char** argv) {",
		"  registerInteraction(argc, argv);",
		"  cout << \"PING\" << endl << flush;",
		"  string line;",
		"  if (!getline(cin, line)) quitf(_wa, \"user closed the pipe\");",
		"  if (line != \"PING\") quitf(_wa, \"unexpected reply\");",
		"  quitf(_ok, \"echo received\");",
		"}",
	}, "\n")
}

func TestInteractiveExecutor(t *testing.T) {
	b := newJobBuilder(judge.ProblemInteractive, "python")
	b.source([]byte("import sys\nsys.stdout.write(sys.stdin.readline())\n"))
	b.testCase("case-1", "GO\n", "")
	b.job.Config.Interactor = &judge.FileRef{FileID: b.addFile(judge.FileInteractor, []byte(pingInteractorSource()))}
	got := runRequest(t, b.job2(), b.store)
	if got.Verdict != judge.VerdictAccepted {
		t.Fatalf("result=%+v case=%+v", got, got.CaseResults[0])
	}
	if string(b.store.artifact(got.CaseResults[0].OutputFile)) != "PING\n" || string(b.store.artifact(got.CaseResults[0].FeedFile)) != "PING\n" {
		t.Fatalf("artifacts output=%q feed=%q", b.store.artifact(got.CaseResults[0].OutputFile), b.store.artifact(got.CaseResults[0].FeedFile))
	}
}

func TestInteractiveWrongAnswer(t *testing.T) {
	b := newJobBuilder(judge.ProblemInteractive, "python")
	b.source([]byte("import sys\nsys.stdin.readline()\nsys.stdout.write('NO\\n')\n"))
	b.testCase("case-1", "GO\n", "")
	b.job.Config.Interactor = &judge.FileRef{FileID: b.addFile(judge.FileInteractor, []byte(pingInteractorSource()))}
	got := runRequest(t, b.job2(), b.store)
	if got.Verdict != judge.VerdictWrongAnswer {
		t.Fatalf("result=%+v case=%+v", got, got.CaseResults[0])
	}
}

func TestCommunicationDualSource(t *testing.T) {
	// One interactor retains A's result and exchanges with B on separate pipes.
	interactor := `#include "testlib.h"
#include <fstream>
#include <iostream>
int main(int argc,char** argv){
 registerInteraction(4,argv);
 std::cout<<"SEND"<<std::endl;
 std::string first;std::cin>>first;
 if(first!="42")quitf(_wa,"bad A reply");
 std::ifstream fromB(argv[4]);std::ofstream toB(argv[5]);
 toB<<first<<std::endl;
 std::string second;fromB>>second;
 if(second!=first)quitf(_wa,"bad B reply");
 quitf(_ok,"both programs accepted");
}`
	b := newJobBuilder(judge.ProblemCommunication, "python")
	b.addSource(judge.RoleMain, []byte("import sys\nline = sys.stdin.readline().rstrip('\\n')\nif line.endswith('SEND'):\n    print('42', flush=True)\n"))
	b.addSource(judge.RolePartner, []byte("import sys\nvalue = sys.stdin.readline().rstrip('\\n')\nprint(value, flush=True)\n"))
	b.testCase("case-1", "", "")
	b.job.Config.Interactor = &judge.FileRef{FileID: b.addFile(judge.FileInteractor, []byte(interactor))}
	b.job.Config.Communication = &judge.CommunicationConfig{Mode: judge.CommunicationDualSource}
	got := runRequest(t, b.job2(), b.store)
	if got.Verdict != judge.VerdictAccepted {
		t.Fatalf("result=%+v case=%+v", got, got.CaseResults[0])
	}
}

func TestCommunicationSingleSource(t *testing.T) {
	interactor := strings.Join([]string{
		"#include \"testlib.h\"",
		"#include <bits/stdc++.h>",
		"using namespace std;",
		"int main(int argc, char** argv) {",
		"  registerInteraction(4, argv);",
		"  cout << \"VALUE\" << endl << flush;",
		"  string line;",
		"  if (!getline(cin, line)) quitf(_wa, \"no reply\");",
		"  if (line != \"84\") quitf(_wa, \"wrong value\");",
		"  quitf(_ok, \"value ok\");",
		"}",
	}, "\n")
	harness := strings.Join([]string{
		"#include <cstdio>",
		"int solve(const char* prompt);",
		"int main() {",
		"  printf(\"%d\\n\", solve(\"VALUE\"));",
		"  fflush(stdout);",
		"  return 0;",
		"}",
	}, "\n")
	userSource := strings.Join([]string{
		"#if !defined(HSOJ) || HSOJ != 1",
		"#error HSOJ macro missing from single-source link",
		"#endif",
		"#include <cstring>",
		"#include <cstdio>",
		"int solve(const char* prompt) {",
		"  return std::strcmp(prompt, \"VALUE\") == 0 ? 84 : 0;",
		"}",
	}, "\n")
	b := newJobBuilder(judge.ProblemCommunication, "cpp")
	b.source([]byte(userSource))
	b.testCase("case-1", "", "")
	b.job.Config.Interactor = &judge.FileRef{FileID: b.addFile(judge.FileInteractor, []byte(interactor))}
	b.job.Config.Communication = &judge.CommunicationConfig{
		Mode:    judge.CommunicationSingleSource,
		Harness: &judge.FileRef{FileID: b.addFile(judge.FileHarness, []byte(harness))},
	}
	for _, options := range []string{"", "-DHSOJ"} {
		t.Run("options="+options, func(t *testing.T) {
			b.job.LanguageOptions = options
			got := runRequest(t, b.job2(), b.store)
			if got.Verdict != judge.VerdictAccepted {
				t.Fatalf("result=%+v case=%+v", got, got.CaseResults[0])
			}
		})
	}
}

func TestInteractiveOptionalCheckerUsesCompleteInteractorResult(t *testing.T) {
	interactor := strings.Replace(pingInteractorSource(), `quitf(_ok, "echo received");`, `tout << std::string(4096, 'x') << " 42\n"; tout.flush(); quitf(_ok, "exchange complete");`, 1)
	checkerSource := `#include "testlib.h"
int main(int argc,char**argv){registerTestlibCmd(argc,argv);ouf.readToken();int actual=ouf.readInt();int expected=ans.readInt();if(actual!=expected)quitf(_wa,"result differs");quitf(_ok,"full result checked");}`
	b := newJobBuilder(judge.ProblemInteractive, "python")
	b.source([]byte("import sys\nsys.stdout.write(sys.stdin.readline())\n"))
	b.testCase("accepted", "", "42\n")
	b.testCase("wrong", "", "43\n")
	b.job.Config.Interactor = &judge.FileRef{FileID: b.addFile(judge.FileInteractor, []byte(interactor))}
	b.job.Config.Checker = &judge.CheckerConfig{Kind: judge.CheckerTestlib, Source: &judge.FileRef{FileID: b.addFile(judge.FileChecker, []byte(checkerSource))}}
	got := runRequest(t, b.job2(), b.store)
	if got.CaseResults[0].Verdict != judge.VerdictAccepted || got.CaseResults[1].Verdict != judge.VerdictWrongAnswer {
		t.Fatalf("cases=%+v", got.CaseResults)
	}
	if got.CaseResults[0].CheckerMessage != "ok full result checked" {
		t.Fatalf("checker output=%q", got.CaseResults[0].CheckerMessage)
	}
}

func TestInteractiveDefaultCheckerMessagesReachCaseResult(t *testing.T) {
	interactor := strings.Replace(pingInteractorSource(), `quitf(_ok, "echo received");`, `tout << "42\n"; tout.flush(); quitf(_ok, "exchange complete");`, 1)
	b := newJobBuilder(judge.ProblemInteractive, "python")
	b.source([]byte("import sys\nsys.stdout.write(sys.stdin.readline())\n"))
	b.testCase("accepted", "", "42\n")
	b.testCase("wrong", "", "43\n")
	b.job.Config.Interactor = &judge.FileRef{FileID: b.addFile(judge.FileInteractor, []byte(interactor))}
	b.job.Config.Checker = &judge.CheckerConfig{Kind: judge.CheckerDefault}
	got := runRequest(t, b.job2(), b.store)
	if got.CaseResults[0].Verdict != judge.VerdictAccepted || got.CaseResults[0].CheckerMessage != "output and answer are identical." {
		t.Fatalf("accepted case did not retain default checker message: %+v", got.CaseResults[0])
	}
	if got.CaseResults[1].Verdict != judge.VerdictWrongAnswer || got.CaseResults[1].CheckerMessage != "wrong answer on line 1, word 1." || got.CaseResults[1].Message != "" {
		t.Fatalf("wrong-answer case did not retain default checker message: %+v", got.CaseResults[1])
	}
}
