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
	if got.CaseResults[0].Output != "PING\n" || got.CaseResults[0].Feed != "PING\n" {
		t.Fatalf("artifacts output=%q feed=%q", got.CaseResults[0].Output, got.CaseResults[0].Feed)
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
	// The interactor asks main for a value, forwards it to partner, and
	// requires partner to echo it back.
	interactor := strings.Join([]string{
		"#include \"testlib.h\"",
		"#include <bits/stdc++.h>",
		"using namespace std;",
		"int main(int argc, char** argv) {",
		"  registerInteraction(argc, argv);",
		"  cout << \"main\\tSEND\" << endl << flush;",
		"  string line;",
		"  if (!getline(cin, line)) quitf(_wa, \"no main reply\");",
		"  string role, body;",
		"  stringstream ss(line);",
		"  getline(ss, role, '\\t'); getline(ss, body);",
		"  if (role != \"main\" || body != \"42\") quitf(_wa, \"bad main reply\");",
		"  cout << \"partner\\t42\" << endl << flush;",
		"  if (!getline(cin, line)) quitf(_wa, \"no partner reply\");",
		"  stringstream ss2(line);",
		"  getline(ss2, role, '\\t'); getline(ss2, body);",
		"  if (role != \"partner\" || body != \"42\") quitf(_wa, \"bad partner reply\");",
		"  quitf(_ok, \"exchange complete\");",
		"}",
	}, "\n")
	b := newJobBuilder(judge.ProblemCommunication, "python")
	b.addSource(judge.RoleMain, []byte("import sys\nline = sys.stdin.readline().rstrip('\\n')\nif line.endswith('SEND'):\n    print('42', flush=True)\n"))
	b.addSource(judge.RolePartner, []byte("import sys\nvalue = sys.stdin.readline().rstrip('\\n').split('\\t')[-1]\nprint(value, flush=True)\n"))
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
		"  registerInteraction(argc, argv);",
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
	got := runRequest(t, b.job2(), b.store)
	if got.Verdict != judge.VerdictAccepted {
		t.Fatalf("result=%+v case=%+v", got, got.CaseResults[0])
	}
}
