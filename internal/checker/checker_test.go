package checker

import (
	"context"
	"os"
	"path/filepath"
	"testing"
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
