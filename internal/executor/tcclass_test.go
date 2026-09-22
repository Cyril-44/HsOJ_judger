package executor

import (
	"strings"
	"testing"

	"github.com/cyril/HsOJ_judger/internal/judge"
)

const sumSignature = "int sum(int a, int b)"

func TestTcClassCpp(t *testing.T) {
	b := newJobBuilder(judge.ProblemTcClass, "cpp")
	b.source([]byte("class Solution {\npublic:\n  int sum(int a, int b) { return a + b; }\n};\n"))
	b.job.Config.GraderSignature = sumSignature
	b.testCase("easy", "2\n40\n", "42")
	b.testCase("neg", "-5\n-2\n", "-7")
	got := runRequest(t, b.job2(), b.store)
	if got.Verdict != judge.VerdictAccepted {
		t.Fatalf("result=%+v case=%+v", got, got.CaseResults[0])
	}
	if strings.TrimRight(got.CaseResults[0].Output, "\n") != "42" {
		t.Fatalf("output=%q", got.CaseResults[0].Output)
	}
}

func TestTcClassCppVectorAndString(t *testing.T) {
	b := newJobBuilder(judge.ProblemTcClass, "cpp")
	b.source([]byte(`#include <string>
#include <vector>
class Solver {
public:
  int total(std::vector<int> xs, std::string label) {
    int s = 0;
    for (int x : xs) s += x;
    return s + (int)label.size();
  }
};
`))
	b.job.Config.GraderSignature = "int total(vector<int> xs, string label)"
	b.testCase("case", "{1,2,3}\n\"abc\"\n", "9")
	got := runRequest(t, b.job2(), b.store)
	if got.Verdict != judge.VerdictAccepted {
		t.Fatalf("result=%+v case=%+v", got, got.CaseResults[0])
	}
}

func TestTcClassCppGraderFile(t *testing.T) {
	grader := `#include <cstdio>
#include "tc_user_source.inc"
int main() {
  int a, b;
  scanf("%d %d", &a, &b);
  printf("%d\n", Solution().sum(a, b));
  return 0;
}
`
	b := newJobBuilder(judge.ProblemTcClass, "cpp")
	b.source([]byte("struct Solution {\n  int sum(int a, int b) { return a + b; }\n};\n"))
	b.testCase("case", "5 6\n", "11")
	b.job.Config.Grader = &judge.FileRef{FileID: b.addFile(judge.FileHarness, []byte(grader))}
	got := runRequest(t, b.job2(), b.store)
	if got.Verdict != judge.VerdictAccepted {
		t.Fatalf("result=%+v case=%+v", got, got.CaseResults[0])
	}
}

func TestTcClassCppCompileError(t *testing.T) {
	b := newJobBuilder(judge.ProblemTcClass, "cpp")
	b.source([]byte("class Solution {\npublic:\n  int sum(int a, int b) { return a + ; }\n};\n"))
	b.job.Config.GraderSignature = sumSignature
	b.testCase("case", "1\n2\n", "3")
	got := runRequest(t, b.job2(), b.store)
	if got.Verdict != judge.VerdictCompileError || got.CompileError == "" {
		t.Fatalf("result=%+v", got)
	}
}

func TestTcClassJava(t *testing.T) {
	b := newJobBuilder(judge.ProblemTcClass, "java")
	b.source([]byte("public class Solution {\n    public int sum(int a, int b) { return a + b; }\n}\n"))
	b.job.Config.GraderSignature = sumSignature
	b.testCase("easy", "20\n22\n", "42")
	got := runRequest(t, b.job2(), b.store)
	if got.Verdict != judge.VerdictAccepted {
		t.Fatalf("result=%+v case=%+v compile=%q msg=%q", got, got.CaseResults[0], got.CompileError, got.CaseResults[0].Message)
	}
}

func TestTcClassJavaStringArray(t *testing.T) {
	b := newJobBuilder(judge.ProblemTcClass, "java")
	b.source([]byte("import java.util.*;\npublic class Solution {\n    public String join(String[] parts) {\n        return String.join(\"|\", parts);\n    }\n}\n"))
	b.job.Config.GraderSignature = "string join(vector<string> parts)"
	b.testCase("case", "{\"ab\",\"c,d\",\"e\"}\n", "\"ab|c,d|e\"")
	got := runRequest(t, b.job2(), b.store)
	if got.Verdict != judge.VerdictAccepted {
		t.Fatalf("result=%+v case=%+v compile=%q msg=%q", got, got.CaseResults[0], got.CompileError, got.CaseResults[0].Message)
	}
}

func TestTcClassPascal(t *testing.T) {
	unit := strings.Join([]string{
		"unit solunit;",
		"{$mode objfpc}{$H+}",
		"interface",
		"function sum(a: LongInt; b: LongInt): LongInt;",
		"implementation",
		"function sum(a: LongInt; b: LongInt): LongInt;",
		"begin",
		"  sum := a + b;",
		"end;",
		"end.",
	}, "\n")
	b := newJobBuilder(judge.ProblemTcClass, "pascal")
	b.source([]byte(unit))
	b.job.Config.GraderSignature = sumSignature
	b.testCase("easy", "30\n12\n", "42")
	got := runRequest(t, b.job2(), b.store)
	if got.Verdict != judge.VerdictAccepted {
		t.Fatalf("result=%+v case=%+v compile=%q msg=%q", got, got.CaseResults[0], got.CompileError, got.CaseResults[0].Message)
	}
}

func TestTcClassLanguageOptions(t *testing.T) {
	// The pinned flag defines a macro the submission relies on; a -l style
	// flag would have to land after the sources.
	b := newJobBuilder(judge.ProblemTcClass, "cpp")
	b.source([]byte("class Solution {\npublic:\n  int sum(int a, int b) { return a + b + EXTRA; }\n};\n"))
	b.job.Config.GraderSignature = sumSignature
	b.job.LanguageOptions = "-DEXTRA=100"
	b.testCase("case", "1\n2\n", "103")
	got := runRequest(t, b.job2(), b.store)
	if got.Verdict != judge.VerdictAccepted {
		t.Fatalf("result=%+v case=%+v compile=%q", got, got.CaseResults[0], got.CompileError)
	}
}

func TestTcClassRejectsOversizedLanguageOptions(t *testing.T) {
	b := newJobBuilder(judge.ProblemTcClass, "cpp")
	b.source([]byte("class Solution {\npublic:\n  int sum(int a, int b) { return a + b; }\n};\n"))
	b.job.Config.GraderSignature = sumSignature
	b.job.LanguageOptions = strings.Repeat("x", int(judge.MaxLanguageOptions)+1)
	b.testCase("case", "1\n2\n", "3")
	if err := b.job2().Validate(); err == nil {
		t.Fatal("oversized language_options was not rejected")
	}
}

func TestTcClassCppSeparateTUGrader(t *testing.T) {
	// API-style grader: independent main, no tc_user_source.inc include.
	grader := `#include <cstdio>
class Solution {
public:
  int sum(int a, int b);
};
int main() {
  int a, b;
  if (scanf("%d %d", &a, &b) != 2) return 1;
  printf("%d\n", Solution().sum(a, b));
  return 0;
}
`
	b := newJobBuilder(judge.ProblemTcClass, "cpp")
	b.source([]byte("class Solution {\npublic:\n  int sum(int a, int b) { return a + b; }\n};\n"))
	b.testCase("case", "5 6\n", "11")
	b.job.Config.Grader = &judge.FileRef{FileID: b.addFile(judge.FileHarness, []byte(grader))}
	got := runRequest(t, b.job2(), b.store)
	if got.Verdict != judge.VerdictAccepted {
		t.Fatalf("result=%+v case=%+v compile=%q", got, got.CaseResults[0], got.CompileError)
	}
}

func TestTcClassMissingSignatureAndGraderIsCompileError(t *testing.T) {
	b := newJobBuilder(judge.ProblemTcClass, "cpp")
	b.source([]byte("class Solution {\npublic:\n  int sum(int a, int b) { return a + b; }\n};\n"))
	b.testCase("case", "1\n2\n", "3")
	got := runRequest(t, b.job2(), b.store)
	if got.Verdict != judge.VerdictCompileError {
		t.Fatalf("verdict=%v (want compile_error)", got.Verdict)
	}
	if !strings.Contains(got.CompileError, "grader_signature") {
		t.Fatalf("compile error: %q", got.CompileError)
	}
}
