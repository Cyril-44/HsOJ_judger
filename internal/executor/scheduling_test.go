package executor

import (
	"io"
	"os"
	"testing"

	"github.com/cyril/HsOJ_judger/internal/judge"
)

// TestGroupScoringSemantics exercises protocol-v3 group semantics: sum groups
// run every case and average their percentages, min groups skip the remaining
// cases once one scores 0, and a failed dependency group skips its dependents.
func TestGroupScoringSemantics(t *testing.T) {
	b := newJobBuilder(judge.ProblemTraditional, "python")
	b.source([]byte("print(input(), end='')\n"))
	b.job.Tests = nil
	// Group 1 (sum): one passing case and one failing case.
	pass := judge.TestCase{CaseID: "a", Group: 1, Scoring: judge.ScoringSum}
	pass.Input = b.addFile(judge.FileInput, []byte("ok\n"))
	pass.Answer = b.addFile(judge.FileAnswer, []byte("ok"))
	fail := judge.TestCase{CaseID: "b", Group: 1, Scoring: judge.ScoringSum}
	fail.Input = b.addFile(judge.FileInput, []byte("no\n"))
	fail.Answer = b.addFile(judge.FileAnswer, []byte("yes"))
	// Group 2 (min): the first case fails, the second must be skipped.
	minFail := judge.TestCase{CaseID: "c", Group: 2, Scoring: judge.ScoringMin}
	minFail.Input = b.addFile(judge.FileInput, []byte("no\n"))
	minFail.Answer = b.addFile(judge.FileAnswer, []byte("yes"))
	minSkip := judge.TestCase{CaseID: "d", Group: 2, Scoring: judge.ScoringMin}
	minSkip.Input = b.addFile(judge.FileInput, []byte("ok\n"))
	minSkip.Answer = b.addFile(judge.FileAnswer, []byte("ok"))
	// Group 3 depends on group 2; with group 2 lost it skips entirely.
	dep := judge.TestCase{CaseID: "e", Group: 3, Scoring: judge.ScoringSum, DependsOn: []int{2}}
	dep.Input = b.addFile(judge.FileInput, []byte("ok\n"))
	dep.Answer = b.addFile(judge.FileAnswer, []byte("ok"))
	b.job.Tests = []judge.TestCase{pass, fail, minFail, minSkip, dep}
	got := runRequest(t, b.job2(), b.store)
	if got.Verdict != judge.VerdictWrongAnswer {
		t.Fatalf("verdict=%v", got.Verdict)
	}
	if got.Score != 20 {
		t.Fatalf("group score: got %d want 20", got.Score)
	}
	byCase := map[string]judge.CaseResult{}
	for _, item := range got.CaseResults {
		byCase[item.CaseID] = item
	}
	if byCase["d"].Verdict != judge.VerdictSkipped {
		t.Fatalf("min group tail must be skipped: %+v", byCase["d"])
	}
	if byCase["e"].Verdict != judge.VerdictSkipped {
		t.Fatalf("dependent group must be skipped: %+v", byCase["e"])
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
