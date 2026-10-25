package checker

import (
	"context"
	"os"
	"path/filepath"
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
