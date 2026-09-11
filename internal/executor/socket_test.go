package executor

import (
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/cyril/HsOJ_judger/internal/judge"
)

func TestCommunicationExecutorSocket(t *testing.T) {
	probeDir := t.TempDir()
	probe, err := net.Listen("unix", filepath.Join(probeDir, "probe.sock"))
	if err != nil {
		t.Skipf("this environment forbids UNIX domain sockets: %v", err)
	}
	_ = probe.Close()
	root := filepath.Join(os.TempDir(), "problem", "socket-submission", "1")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(filepath.Join(os.TempDir(), "problem", "socket-submission"))
	source := `import socket, sys
args = dict(zip(sys.argv[1::2], sys.argv[2::2]))
sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
sock.connect(args['--oj-socket'])
file = sock.makefile('rw')
file.write('HELLO ' + args['--oj-role'] + '\n')
file.flush()
if args['--oj-role'] == 'a':
    file.write('ping\n'); file.flush()
    assert file.readline().strip() == 'pong'
else:
    assert file.readline().strip() == 'ping'
    file.write('pong\n'); file.flush()
`
	a := writeObject(t, root, "a.py", []byte(source))
	b := writeObject(t, root, "b.py", []byte(source))
	job := baseJob(judge.ProblemCommunication, a)
	job.SubmissionID = "socket-submission"
	job.Transfer.RootPath = root
	job.ExecutorConfig = mustJSON(t, judge.CommunicationConfig{
		Participants: 2, Transport: "socket", Handshake: "hello", HandshakeTimeoutMs: 2000, Turns: 2,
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
