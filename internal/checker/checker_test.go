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
	out := (Evaluator{Config: Config{Kind: KindToken}}).Check(context.Background(), FileRequest{ActualPath: actual, ExpectedPath: expected})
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
	out := (Evaluator{Config: Config{Kind: KindToken}}).Check(context.Background(), FileRequest{ActualPath: actual, ExpectedPath: expected})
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
