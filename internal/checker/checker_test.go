package checker

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/cyril/HsOJ_judger/internal/sandbox"
)

func TestTokenChecker(t *testing.T) {
	dir := t.TempDir()
	actual := filepath.Join(dir, "actual")
	expected := filepath.Join(dir, "expected")
	write(t, actual, "1  2\n")
	write(t, expected, "1 2")
	out := (Evaluator{Config: Config{Kind: KindToken}}).Check(context.Background(), FileRequest{ActualPath: actual, AnswerPath: expected})
	if !out.Accepted {
		t.Fatal(out.Message)
	}
}

func TestTokenCheckerCountsRemainingTokens(t *testing.T) {
	dir := t.TempDir()
	actual := filepath.Join(dir, "actual")
	expected := filepath.Join(dir, "expected")
	write(t, actual, "1 2\n")
	write(t, expected, "1 2 3 4\n")
	out := (Evaluator{Config: Config{Kind: KindToken}}).Check(context.Background(), FileRequest{ActualPath: actual, AnswerPath: expected})
	if out.Accepted || out.Message != "expected 4 tokens, got 2" {
		t.Fatalf("outcome=%+v", out)
	}
}

func write(t *testing.T, path, value string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestDefaultCheckerIgnoresTrailing(t *testing.T) {
	dir := t.TempDir()
	actual := filepath.Join(dir, "actual")
	answer := filepath.Join(dir, "answer")
	write(t, actual, "42 \n")
	write(t, answer, "42\n\n")
	out := (Evaluator{Config: Config{Kind: KindDefault}}).Check(context.Background(), FileRequest{ActualPath: actual, AnswerPath: answer})
	if !out.Accepted {
		t.Fatalf("outcome=%+v", out)
	}
	write(t, actual, "43\n")
	out = (Evaluator{Config: Config{Kind: KindDefault}}).Check(context.Background(), FileRequest{ActualPath: actual, AnswerPath: answer})
	if out.Accepted {
		t.Fatal("differing content was accepted")
	}
}

func TestDefaultCheckerDiagnostics(t *testing.T) {
	tests := []struct {
		name, actual, answer, wantMessage string
		wantAccepted                      bool
	}{
		{name: "normalized identical", actual: "alpha \t\r\n\n \t\n", answer: "alpha\n", wantAccepted: true, wantMessage: "output and answer are identical."},
		{name: "empty after trailing whitespace", actual: " \t\r\n\n", answer: "", wantAccepted: true, wantMessage: "output and answer are identical."},
		{name: "first differing token", actual: "one wrong three", answer: "one right three", wantMessage: "wrong answer on line 1, word 2."},
		{name: "later line token", actual: "first\nx y wrong\n", answer: "first\nx y right\n", wantMessage: "wrong answer on line 2, word 3."},
		{name: "shorter token list", actual: "one", answer: "one two", wantMessage: "wrong answer on line 1, word 2."},
		{name: "longer token list", actual: "one two", answer: "one", wantMessage: "wrong answer on line 1, word 2."},
		{name: "missing line", actual: "first", answer: "first\nextra", wantMessage: "wrong answer on line 2, word 1."},
		{name: "extra line", actual: "first\nextra", answer: "first", wantMessage: "wrong answer on line 2, word 1."},
		{name: "surplus blank before later answer line", actual: "first\n", answer: "first\n\nextra", wantMessage: "wrong answer on line 2, word 1."},
		{name: "surplus blank before later output line", actual: "first\n\nextra", answer: "first\n", wantMessage: "wrong answer on line 2, word 1."},
		{name: "internal spacing", actual: "one  two\n", answer: "one two\n", wantMessage: "wrong answer on line 1, word 2."},
		{name: "line boundary remains significant", actual: "one\n\nthree", answer: "one\nthree", wantMessage: "wrong answer on line 2, word 1."},
		{name: "CRLF", actual: "one\r\ntwo\r\n", answer: "one\ntwo", wantAccepted: true, wantMessage: "output and answer are identical."},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			actual, answer := filepath.Join(dir, "actual"), filepath.Join(dir, "answer")
			write(t, actual, test.actual)
			write(t, answer, test.answer)
			out := (Evaluator{Config: Config{Kind: KindDefault}}).Check(context.Background(), FileRequest{ActualPath: actual, AnswerPath: answer})
			if out.Accepted != test.wantAccepted || out.Message != test.wantMessage || out.Fatal {
				t.Fatalf("outcome=%+v, want accepted=%t message=%q", out, test.wantAccepted, test.wantMessage)
			}
		})
	}
}

func TestDefaultCheckerIgnoresManyTrailingBlankLines(t *testing.T) {
	dir := t.TempDir()
	actual, answer := filepath.Join(dir, "actual"), filepath.Join(dir, "answer")
	write(t, actual, "first\n")
	write(t, answer, "first\n"+strings.Repeat(" \t\r\n", 10000))
	out := (Evaluator{Config: Config{Kind: KindDefault}}).Check(context.Background(), FileRequest{ActualPath: actual, AnswerPath: answer})
	if !out.Accepted || out.Message != "output and answer are identical." || out.Fatal {
		t.Fatalf("trailing blank lines were not ignored: %+v", out)
	}
}

func TestDefaultCheckerHandlesLongLinesAndWhitespaceAcrossBuffer(t *testing.T) {
	dir := t.TempDir()
	actual, answer := filepath.Join(dir, "actual"), filepath.Join(dir, "answer")
	prefix := strings.Repeat("x", 65<<10)
	write(t, actual, prefix+"\tvalue\n")
	write(t, answer, prefix+"\tother\n")
	out := (Evaluator{Config: Config{Kind: KindDefault}}).Check(context.Background(), FileRequest{ActualPath: actual, AnswerPath: answer})
	if out.Accepted || out.Fatal || out.Message != "wrong answer on line 1, word 2." {
		t.Fatalf("long token diagnostic=%+v", out)
	}

	// Whitespace ending the first 64 KiB reader chunk is internal because a
	// later token follows it, so it remains significant in the raw comparison.
	prefix = "first second" + strings.Repeat("x", (64<<10)-5-len("first second"))
	write(t, actual, prefix+"     value\n")
	write(t, answer, prefix+" value\n")
	out = (Evaluator{Config: Config{Kind: KindDefault}}).Check(context.Background(), FileRequest{ActualPath: actual, AnswerPath: answer})
	if out.Accepted || out.Fatal || out.Message != "wrong answer on line 1, word 3." {
		t.Fatalf("buffer-boundary whitespace diagnostic=%+v", out)
	}
}

func TestDefaultCheckerReadFailureAndCancellationAreFatal(t *testing.T) {
	dir := t.TempDir()
	actual, answer := filepath.Join(dir, "actual"), filepath.Join(dir, "answer")
	write(t, actual, "answer\n")
	write(t, answer, "answer\n")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out := (Evaluator{Config: Config{Kind: KindDefault}}).Check(ctx, FileRequest{ActualPath: actual, AnswerPath: answer})
	if !out.Fatal || out.Accepted {
		t.Fatalf("cancellation was treated as an answer verdict: %+v", out)
	}

	out = (Evaluator{Config: Config{Kind: KindDefault}}).Check(context.Background(), FileRequest{ActualPath: actual, AnswerPath: filepath.Join(dir, "missing")})
	if !out.Fatal || out.Accepted || out.Message != "read answer failed" {
		t.Fatalf("read failure was treated as an answer verdict: %+v", out)
	}
}

func TestDefaultCheckerComparisonMemoryIsBounded(t *testing.T) {
	dir := t.TempDir()
	actual, answer := filepath.Join(dir, "actual"), filepath.Join(dir, "answer")
	const size = int64(16 << 20)
	for _, path := range []string{actual, answer} {
		file, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := file.Truncate(size); err != nil {
			file.Close()
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
	}
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	out := (Evaluator{Config: Config{Kind: KindDefault}}).Check(context.Background(), FileRequest{ActualPath: actual, AnswerPath: answer})
	runtime.ReadMemStats(&after)
	if !out.Accepted {
		t.Fatalf("large identical output rejected: %+v", out)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 4<<20 {
		t.Fatalf("comparison allocated %d bytes for a %d-byte line", allocated, size)
	}
}

type cpuBoundCheckerFixture struct{ command sandbox.Command }

func (*cpuBoundCheckerFixture) Name() string { return "checker-cpu-fixture" }
func (r *cpuBoundCheckerFixture) Run(_ context.Context, c sandbox.Command) sandbox.Result {
	r.command = c
	return sandbox.Result{}
}
func TestCustomCheckerUsesItsCaseCPU(t *testing.T) {
	for _, cpu := range []int{0, 7} {
		runner := &cpuBoundCheckerFixture{}
		root := t.TempDir()
		input, actual, answer := filepath.Join(root, "input"), filepath.Join(root, "actual"), filepath.Join(root, "answer")
		for _, path := range []string{input, actual, answer} {
			write(t, path, "")
		}
		outcome := (Evaluator{Config: Config{Kind: KindTestlib}, Runner: runner}).Check(context.Background(), FileRequest{WorkDir: root, PrivateDir: root, InputPath: input, ActualPath: actual, AnswerPath: answer, ExecutablePath: "/fixture/checker", CPU: cpu, HasCPU: true})
		if !outcome.Accepted || !runner.command.HasCPU || runner.command.CPU != cpu {
			t.Fatal("checker escaped the configured testcase CPU")
		}
	}
}

func TestTestlibRejectsUnavailableOrLinkedFiles(t *testing.T) {
	for _, kind := range []string{"missing", "symlink", "hardlink"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			input, actual, answer := filepath.Join(root, "input"), filepath.Join(root, "actual"), filepath.Join(root, "answer")
			write(t, input, "1")
			write(t, answer, "1")
			sentinel := filepath.Join(t.TempDir(), "private")
			write(t, sentinel, "private")
			var err error
			switch kind {
			case "symlink":
				err = os.Symlink(sentinel, actual)
			case "hardlink":
				err = os.Link(sentinel, actual)
			}
			if err != nil {
				t.Fatal(err)
			}
			runner := &cpuBoundCheckerFixture{}
			outcome := (Evaluator{Config: Config{Kind: KindTestlib}, Runner: runner}).Check(context.Background(), FileRequest{
				WorkDir: root, PrivateDir: root, InputPath: input, ActualPath: actual, AnswerPath: answer, ExecutablePath: "/fixture/checker",
			})
			if !outcome.Fatal || outcome.Accepted || runner.command.Program != "" {
				t.Fatalf("unavailable checker files must be a system failure before execution: %+v", outcome)
			}
			info, err := os.Stat(sentinel)
			if err != nil || info.Mode().Perm() != 0600 {
				t.Fatal("checker preparation changed another file's permissions")
			}
		})
	}
}
