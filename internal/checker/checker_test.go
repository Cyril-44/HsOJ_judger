package checker

import (
	"bytes"
	"context"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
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

func TestDefaultCheckerDiagnostics(t *testing.T) {
	tests := []struct {
		name, actual, answer, wantMessage string
		wantAccepted                      bool
	}{
		{name: "normalized identical", actual: "alpha \t\r\n", answer: "alpha", wantAccepted: true, wantMessage: "ok output and answer are identical."},
		{name: "empty files", actual: "", answer: "", wantAccepted: true, wantMessage: "ok output and answer are identical."},
		{name: "one blank line differs from empty", actual: "\n", answer: "", wantMessage: "wrong answer on line 1, word 1."},
		{name: "final newline ignored", actual: "alpha\n", answer: "alpha", wantAccepted: true, wantMessage: "ok output and answer are identical."},
		{name: "extra blank line significant", actual: "alpha\n\n", answer: "alpha\n", wantMessage: "wrong answer on line 2, word 1."},
		{name: "space-only extra line significant", actual: "alpha\n \t\n", answer: "alpha\n", wantMessage: "wrong answer on line 2, word 1."},
		{name: "leading spaces exact", actual: " alpha", answer: "alpha", wantMessage: "wrong answer on line 1, word 1."},
		{name: "interior spaces exact", actual: "one  two", answer: "one two", wantMessage: "wrong answer on line 1, word 2."},
		{name: "unicode nonbreaking space is significant", actual: "alpha\u00a0", answer: "alpha", wantMessage: "wrong answer on line 1, word 1."},
		{name: "unicode em space is significant", actual: "alpha\u2003", answer: "alpha", wantMessage: "wrong answer on line 1, word 1."},
		{name: "nul in initial block uses binary verdict", actual: "a\x00b", answer: "a\x00c", wantMessage: "wrong answer binary files differ."},
		{name: "nul in actual initial block uses binary verdict", actual: "a\x00b", answer: "abc", wantMessage: "wrong answer binary files differ."},
		{name: "nul in answer initial block uses binary verdict", actual: "abc", answer: "a\x00c", wantMessage: "wrong answer binary files differ."},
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
		{name: "CRLF", actual: "one\r\ntwo\r\n", answer: "one\ntwo", wantAccepted: true, wantMessage: "ok output and answer are identical."},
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

// GNU diff -Z is the behavioral oracle for text mode. Keep locale explicit so
// the result is stable across host locale configuration.
func TestDefaultCheckerMatchesGNUdiffZ(t *testing.T) {
	diff, err := exec.LookPath("diff")
	if err != nil {
		t.Skip("GNU diff unavailable")
	}
	version, err := exec.Command(diff, "--version").Output()
	if err != nil || !strings.Contains(string(version), "diff (GNU diffutils)") {
		t.Skip("GNU diff unavailable")
	}
	dir := t.TempDir()
	actual, answer := filepath.Join(dir, "actual"), filepath.Join(dir, "answer")
	check := func(label string, a, e []byte) {
		t.Helper()
		if err := os.WriteFile(actual, a, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(answer, e, 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(diff, "-Z", actual, answer)
		cmd.Env = append(os.Environ(), "LC_ALL=C")
		err := cmd.Run()
		wantEqual := err == nil
		if exit, ok := err.(*exec.ExitError); ok && exit.ExitCode() == 1 {
			wantEqual = false
		} else if err != nil {
			t.Fatalf("diff oracle failed (%s): %v", label, err)
		}
		out := (Evaluator{Config: Config{Kind: KindDefault}}).Check(context.Background(), FileRequest{ActualPath: actual, AnswerPath: answer})
		if out.Accepted != wantEqual {
			t.Fatalf("%s: bytes %q vs %q: accepted=%t, GNU diff -Z equal=%t, outcome=%+v", label, a, e, out.Accepted, wantEqual, out)
		}
	}
	cases := [][2][]byte{
		{[]byte(""), []byte("")}, {[]byte("\n"), []byte("")},
		{[]byte("x\n"), []byte("x")}, {[]byte("x\n\n"), []byte("x\n")},
		{[]byte("x \t\r\v\f\n"), []byte("x")}, {[]byte(" x"), []byte("x")},
		{[]byte("x\u00a0"), []byte("x")}, {[]byte("x\u2003"), []byte("x")},
		{[]byte("a  \n"), []byte("a\n")}, {[]byte("a\n"), []byte("a  \n")},
		{[]byte(strings.Repeat("a", 65530) + "\f\v\t\r\n"), []byte(strings.Repeat("a", 65530))},
		{[]byte(strings.Repeat("a", 65530) + "\f\vx\n"), []byte(strings.Repeat("a", 65530) + " x\n")},
		{[]byte(strings.Repeat("a", 65530) + "\u2003\n"), []byte(strings.Repeat("a", 65530))},
		{[]byte(strings.Repeat("a", 65530) + "\u2003x\n"), []byte(strings.Repeat("a", 65530) + " x\n")},
		{[]byte("a\nb"), []byte("a b")},
		{[]byte(strings.Repeat("a", 65535) + " \tb\n"), []byte(strings.Repeat("a", 65535) + " b\n")},
	}
	for i, pair := range cases {
		check(fmt.Sprintf("normative-%d", i), pair[0], pair[1])
	}
	rng := rand.New(rand.NewSource(0x5eed12))
	alphabet := []string{"a", "b", " ", "\t", "\r", "\v", "\f", "\n", "\u00a0", "\u2003", "é", "�", string([]byte{0xff}), string([]byte{0xc0, 0xaf}), string([]byte{0xed, 0xa0, 0x80})}
	for i := 0; i < 240; i++ {
		var a, e strings.Builder
		for j := 0; j < rng.Intn(180)+1; j++ {
			a.WriteString(alphabet[rng.Intn(len(alphabet))])
			e.WriteString(alphabet[rng.Intn(len(alphabet))])
		}
		check(fmt.Sprintf("seed-0x5eed12-sample-%d", i), []byte(a.String()), []byte(e.String()))
	}
}

func TestDefaultCheckerNULAfterInitialBlockRemainsText(t *testing.T) {
	dir := t.TempDir()
	actual, answer := filepath.Join(dir, "actual"), filepath.Join(dir, "answer")
	write(t, actual, "")
	info, err := os.Stat(actual)
	if err != nil {
		t.Fatal(err)
	}
	blockSize := int(info.Sys().(*syscall.Stat_t).Blksize)
	if blockSize < 512 {
		t.Fatalf("unexpected st_blksize: %d", blockSize)
	}
	for _, side := range []string{"actual", "answer"} {
		t.Run("late in "+side, func(t *testing.T) {
			left := append([]byte(strings.Repeat("x", blockSize+1)), 0, 'a')
			right := append([]byte(strings.Repeat("x", blockSize+1)), 0, 'b')
			if side == "actual" {
				writeBytes(t, actual, left)
				writeBytes(t, answer, right)
			} else {
				writeBytes(t, actual, right)
				writeBytes(t, answer, left)
			}
			out := (Evaluator{Config: Config{Kind: KindDefault}}).Check(context.Background(), FileRequest{ActualPath: actual, AnswerPath: answer})
			if out.Accepted || out.Fatal || out.Message != "wrong answer on line 1, word 1." {
				t.Fatalf("late NUL was treated as binary: %+v", out)
			}
		})
	}
}

func writeBytes(t *testing.T, path string, value []byte) {
	t.Helper()
	if err := os.WriteFile(path, value, 0600); err != nil {
		t.Fatal(err)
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
	if !out.Fatal || out.Accepted || !strings.HasPrefix(out.Message, "FAIL ") || !strings.Contains(out.Message, "read answer failed") {
		t.Fatalf("read failure was treated as an answer verdict: %+v", out)
	}
}

func BenchmarkDefaultCheckerManyShortLines(b *testing.B) {
	dir := b.TempDir()
	actual, answer, variant := filepath.Join(dir, "actual"), filepath.Join(dir, "answer"), filepath.Join(dir, "variant")
	var base strings.Builder
	for i := 0; i < (4<<20)/12; i++ {
		fmt.Fprintf(&base, "%010d\n", i)
	}
	identical := []byte(base.String())
	trailing := []byte(strings.ReplaceAll(base.String(), "\n", " \t\n"))
	if err := os.WriteFile(actual, identical, 0600); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(answer, identical, 0600); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(variant, trailing, 0600); err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(identical)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		actualPath := actual
		if i&1 != 0 {
			actualPath = variant
		}
		out := (Evaluator{Config: Config{Kind: KindDefault}}).Check(context.Background(), FileRequest{ActualPath: actualPath, AnswerPath: answer})
		if !out.Accepted {
			b.Fatalf("valid output rejected: %+v", out)
		}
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
		chunk := bytes.Repeat([]byte{'x'}, 64<<10)
		for written := int64(0); written < size; written += int64(len(chunk)) {
			if _, err := file.Write(chunk); err != nil {
				file.Close()
				t.Fatal(err)
			}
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
