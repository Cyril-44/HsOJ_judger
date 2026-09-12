package executor

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/cyril/HsOJ_judger/internal/judge"
)

func TestInteractiveExecutor(t *testing.T) {
	root := filepath.Join(os.TempDir(), "problem", "interactive-submission", "1")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(filepath.Join(os.TempDir(), "problem", "interactive-submission"))
	user := writeObject(t, root, "user.py", []byte("import sys\nsys.stdout.write('HI\\n')\n"))
	interactor := writeObject(t, root, "interactor.py", []byte("import sys\nline=sys.stdin.readline()\nsys.exit(42 if line == 'HI\\n' else 1)\n"))
	job := baseJob(judge.ProblemInteractive, user)
	job.SubmissionID = "interactive-submission"
	job.Transfer.RootPath = root
	job.ExecutorConfig = mustJSON(t, judge.InteractiveConfig{
		Interactor: interactor, Language: "python", Protocol: "stdio", InputTo: "none", HandshakeTimeoutMs: 2000,
	})
	job.Tests = []judge.TestCase{{CaseID: "case"}}
	got := run(t, job, judge.ProblemInteractive)
	if got.Verdict != judge.VerdictAccepted {
		t.Fatalf("result=%+v case=%+v", got, got.CaseResults[0])
	}
}

func TestInteractiveWrongAnswer(t *testing.T) {
	root := filepath.Join(os.TempDir(), "problem", "interactive-wrong", "1")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(filepath.Join(os.TempDir(), "problem", "interactive-wrong"))
	user := writeObject(t, root, "user.py", []byte("import sys\nsys.stdout.write('NO\\n')\n"))
	interactor := writeObject(t, root, "interactor.py", []byte("import sys\nline=sys.stdin.readline()\nsys.exit(42 if line == 'HI\\n' else 1)\n"))
	job := baseJob(judge.ProblemInteractive, user)
	job.SubmissionID = "interactive-wrong"
	job.Transfer.RootPath = root
	job.ExecutorConfig = mustJSON(t, judge.InteractiveConfig{Interactor: interactor, Language: "python", Protocol: "stdio", InputTo: "none", HandshakeTimeoutMs: 2000})
	job.Tests = []judge.TestCase{{CaseID: "case"}}
	got := run(t, job, judge.ProblemInteractive)
	if got.Verdict != judge.VerdictWrongAnswer {
		t.Fatalf("result=%+v case=%+v", got, got.CaseResults[0])
	}
}

func TestCommunicationExecutorPipes(t *testing.T) {
	root := filepath.Join(os.TempDir(), "problem", "communication-submission", "1")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(filepath.Join(os.TempDir(), "problem", "communication-submission"))
	a := writeObject(t, root, "a.py", []byte("print('HELLO a', flush=True)\nassert input() == 'HELLO b'\nprint('ping', flush=True)\nassert input() == 'pong'\n"))
	b := writeObject(t, root, "b.py", []byte("print('HELLO b', flush=True)\nassert input() == 'HELLO a'\nassert input() == 'ping'\nprint('pong', flush=True)\n"))
	job := baseJob(judge.ProblemCommunication, a)
	job.SubmissionID = "communication-submission"
	job.Transfer.RootPath = root
	job.ExecutorConfig = mustJSON(t, judge.CommunicationConfig{
		Participants: 2, Transport: "pipes", Handshake: "hello", HandshakeTimeoutMs: 500, Turns: 2,
		Roles: []judge.ParticipantSpec{
			{Role: "a", Language: "python", Source: a},
			{Role: "b", Language: "python", Source: b},
		},
	})
	job.Tests = []judge.TestCase{{CaseID: "case"}}
	got := run(t, job, judge.ProblemCommunication)
	if got.Verdict != judge.VerdictAccepted {
		t.Fatalf("result=%+v case=%+v", got, got.CaseResults[0])
	}
}

func TestCommunicationPipeHandshakeFailure(t *testing.T) {
	root := filepath.Join(os.TempDir(), "problem", "communication-handshake", "1")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(filepath.Join(os.TempDir(), "problem", "communication-handshake"))
	source := []byte("input()\n")
	a := writeObject(t, root, "a.py", source)
	b := writeObject(t, root, "b.py", source)
	job := baseJob(judge.ProblemCommunication, a)
	job.SubmissionID = "communication-handshake"
	job.Transfer.RootPath = root
	job.Limits.WallMs = 1000
	job.ExecutorConfig = mustJSON(t, judge.CommunicationConfig{
		Participants: 2, Transport: "pipes", Handshake: "hello", HandshakeTimeoutMs: 100, Turns: 2,
		Roles: []judge.ParticipantSpec{
			{Role: "a", Language: "python", Source: a},
			{Role: "b", Language: "python", Source: b},
		},
	})
	job.Tests = []judge.TestCase{{CaseID: "case"}}
	got := run(t, job, judge.ProblemCommunication)
	if got.Verdict != judge.VerdictSystemError {
		t.Fatalf("result=%+v case=%+v", got, got.CaseResults[0])
	}
}

func TestInteractiveReportsOutputAndFeedArtifacts(t *testing.T) {
	root := filepath.Join(os.TempDir(), "problem", "interactive-feed", "1")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(filepath.Join(os.TempDir(), "problem", "interactive-feed"))
	user := writeObject(t, root, "user.py", []byte("import sys\nsys.stdin.readline()\nsys.stdout.write(sys.stdin.readline())\n"))
	interactor := writeObject(t, root, "interactor.py", []byte("import sys\nsys.stdout.write('PING\\n')\nsys.stdout.flush()\nreply = sys.stdin.readline()\nsys.exit(42 if reply == 'PING\\n' else 1)\n"))
	input := writeObject(t, root, "input.txt", []byte("GO\n"))
	job := baseJob(judge.ProblemInteractive, user)
	job.SubmissionID = "interactive-feed"
	job.Transfer.RootPath = root
	job.ExecutorConfig = mustJSON(t, judge.InteractiveConfig{
		Interactor: interactor, Language: "python", Protocol: "stdio", InputTo: "user", HandshakeTimeoutMs: 2000,
	})
	job.Tests = []judge.TestCase{{CaseID: "case", Input: &input}}
	got := run(t, job, judge.ProblemInteractive)
	if got.Verdict != judge.VerdictAccepted {
		t.Fatalf("result=%+v case=%+v", got, got.CaseResults[0])
	}
	if got.CaseResults[0].Output != "PING\n" {
		t.Fatalf("output artifact: %q", got.CaseResults[0].Output)
	}
	if got.CaseResults[0].Feed != "PING\n" {
		t.Fatalf("feed artifact: %q", got.CaseResults[0].Feed)
	}
}
