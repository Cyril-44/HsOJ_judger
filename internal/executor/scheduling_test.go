package executor

import (
	"io"
	"os"
	"testing"

	"github.com/cyril/HsOJ_judger/internal/judge"
)

// TestGroupWeights exercises per-case weights flowing into the final score.
func TestGroupWeights(t *testing.T) {
	b := newJobBuilder(judge.ProblemTraditional, "python")
	b.source([]byte("print(input(), end='')\n"))
	b.job.Tests = nil
	first := judge.TestCase{CaseID: "a", Weight: 3}
	first.Input = b.addFile(judge.FileInput, []byte("ok\n"))
	first.Answer = b.addFile(judge.FileAnswer, []byte("ok"))
	second := judge.TestCase{CaseID: "b", Weight: 1}
	second.Input = b.addFile(judge.FileInput, []byte("no\n"))
	second.Answer = b.addFile(judge.FileAnswer, []byte("yes"))
	b.job.Tests = []judge.TestCase{first, second}
	got := runRequest(t, b.job2(), b.store)
	if got.Verdict != judge.VerdictWrongAnswer {
		t.Fatalf("verdict=%v", got.Verdict)
	}
	if got.Score != 75 {
		t.Fatalf("weighted score: got %d want 75", got.Score)
	}
}

// TestMuxBrokerRoutesLines checks the dual_source multiplexing primitive.
func TestMuxBrokerRoutesLines(t *testing.T) {
	roles := []string{"main", "partner"}
	broker := newMuxBroker(roles)
	mainInR, mainInW := mustPipe(t)
	mainOutR, mainOutW := mustPipe(t)
	partnerInR, partnerInW := mustPipe(t)
	partnerOutR, partnerOutW := mustPipe(t)
	interactorInR, interactorInW := mustPipe(t)
	interactorOutR, interactorOutW := mustPipe(t)
	broker.attach("main", mainInW, mainOutR)
	broker.attach("partner", partnerInW, partnerOutR)
	broker.attachInteractor(interactorInW, interactorOutR)
	broker.run()

	// main emits a line; the interactor side should see it prefixed.
	if _, err := mainOutW.Write([]byte("hello\n")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, err := readFullLine(interactorInR, buf)
	if err != nil || string(buf[:n]) != "main\thello\n" {
		t.Fatalf("interactor received %q err=%v", buf[:n], err)
	}
	// The interactor routes a line back to partner.
	if _, err := interactorOutW.Write([]byte("partner\tworld\n")); err != nil {
		t.Fatal(err)
	}
	n, err = readFullLine(partnerInR, buf)
	if err != nil || string(buf[:n]) != "world\n" {
		t.Fatalf("partner received %q err=%v", buf[:n], err)
	}
	// Close the sources the broker reads from so its scanners see EOF, then
	// wait, then close whatever is left.
	closeAll(mainOutW, partnerOutW, interactorOutW)
	if err := broker.wait(); err != nil {
		t.Fatalf("broker error: %v", err)
	}
	closeAll(mainInR, mainInW, mainOutR, partnerInR, partnerInW, partnerOutR, partnerOutW, interactorInR, interactorInW, interactorOutR)
}

func mustPipe(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	return reader, writer
}

func readFullLine(reader io.Reader, buf []byte) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := reader.Read(buf[total : total+1])
		if n > 0 {
			total += n
			if buf[total-1] == '\n' {
				return total, nil
			}
		}
		if err != nil {
			return total, err
		}
	}
	return total, nil
}
