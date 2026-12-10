package security

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/cyril/HsOJ_judger/internal/checker"
)

func TestCheckerMemoryDoesNotGrowWithLongTokensOrLineCount(t *testing.T) {
	for _, shape := range []string{strings.Repeat("x", 4<<20), strings.Repeat("x\n", 10000), strings.Repeat("\n", 200000)} {
		for _, kind := range []string{checker.KindDefault, checker.KindToken} {
			root := t.TempDir()
			actual := filepath.Join(root, "actual")
			answer := filepath.Join(root, "answer")
			if err := os.WriteFile(actual, []byte(shape), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(answer, []byte(shape), 0600); err != nil {
				t.Fatal(err)
			}
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			out := (checker.Evaluator{Config: checker.Config{Kind: kind}}).Check(context.Background(), checker.FileRequest{ActualPath: actual, AnswerPath: answer})
			runtime.ReadMemStats(&after)
			if !out.Accepted {
				t.Fatalf("checker %s lost valid long/blank output: %+v", kind, out)
			}
			if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 2<<20 {
				t.Fatalf("checker %s allocated %d bytes for %d output bytes", kind, allocated, len(shape))
			}
		}
	}
}

func TestDefaultCheckerPreservesInternalWhitespaceAndBlankLines(t *testing.T) {
	root := t.TempDir()
	actual := filepath.Join(root, "actual")
	answer := filepath.Join(root, "answer")
	for _, pair := range []struct {
		a, b     string
		accepted bool
	}{
		{"a \t\r\n", "a\n", true},
		{"a \t\r\n\n", "a\n", false},
		{"a\n\nb", "a\nb", false},
		{"\na", "a", false},
		{"a b", "ab", false},
		{"\t\r\n", "", false},
		{strings.Repeat("x", 65536) + " \t\n", strings.Repeat("x", 65536), true},
		{"a" + strings.Repeat(" ", 65536) + "b", "ab", false},
	} {
		os.WriteFile(actual, []byte(pair.a), 0600)
		os.WriteFile(answer, []byte(pair.b), 0600)
		out := (checker.Evaluator{Config: checker.Config{Kind: checker.KindDefault}}).Check(context.Background(), checker.FileRequest{ActualPath: actual, AnswerPath: answer})
		if out.Accepted != pair.accepted {
			t.Fatalf("whitespace comparison accepted=%t want=%t", out.Accepted, pair.accepted)
		}
	}
}
