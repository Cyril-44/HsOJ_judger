package executor

import (
	"strings"
	"testing"

	"github.com/cyril/HsOJ_judger/internal/compiler"
	"github.com/cyril/HsOJ_judger/internal/judge"
)

func TestApplyLanguageConfigAddsHSOJDefault(t *testing.T) {
	tests := []struct {
		name, language string
		definition     compiler.Language
		job            judge.Job
		want           []string
	}{
		{name: "cpp version and options", language: "cpp", definition: compiler.Language{Extension: ".cpp", Compile: []string{"g++", "-std=c++17", "-o", "{output}"}}, job: judge.Job{LanguageVersion: "20", LanguageOptions: "-DEXTRA=1"}, want: []string{"g++", "-std=c++20", "-o", "{output}", hsojCompileFlag, "-DEXTRA=1"}},
		{name: "c options already contain default", language: "c", definition: compiler.Language{Extension: ".c", Compile: []string{"gcc", "-std=c11", hsojCompileFlag}}, job: judge.Job{LanguageOptions: "-DOTHER=1"}, want: []string{"gcc", "-std=c11", hsojCompileFlag, "-DOTHER=1"}},
		{name: "other language unchanged", language: "python", definition: compiler.Language{Extension: ".py", Compile: []string{"python-compiler", "{source}"}}, job: judge.Job{LanguageOptions: "-DOTHER=1"}, want: []string{"python-compiler", "{source}", "-DOTHER=1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := applyLanguageConfig(tt.language, tt.definition, tt.job)
			if strings.Join(got.Compile, "\x00") != strings.Join(tt.want, "\x00") {
				t.Fatalf("compile argv = %q, want %q", got.Compile, tt.want)
			}
		})
	}
}

func TestTraditionalCAndCppExposeHSOJ(t *testing.T) {
	for _, language := range []string{"c", "cpp"} {
		t.Run(language, func(t *testing.T) {
			b := newJobBuilder(judge.ProblemTraditional, language)
			if language == "c" {
				b.source([]byte("#if !defined(HSOJ) || HSOJ != 1\n#error HSOJ macro missing\n#endif\n#include <stdio.h>\nint main(){printf(\"42\\n\");}\n"))
			} else {
				b.source([]byte("#if !defined(HSOJ) || HSOJ != 1\n#error HSOJ macro missing\n#endif\n#include <iostream>\nint main(){std::cout << 42 << '\\n';}\n"))
			}
			b.job.LanguageOptions = "-DANSWER=42"
			b.testCase("macro", "", "42")
			job := b.job2()
			request := testRequest(t, job, b.store)
			if language == "c" {
				request.Compiler.Languages["c"] = compiler.Language{Name: "C", Extension: ".c", Compile: []string{"/usr/bin/gcc", "-std=c11", "-O2", "-o", "{output}", "{source}"}, Run: []string{"{binary}"}}
			}
			got := (TraditionalExecutor{}).Execute(t.Context(), request)
			if got.Verdict != judge.VerdictAccepted {
				t.Fatalf("result=%+v compile=%q", got, got.CaseResults[0].Message)
			}
		})
	}
}

func TestTraditionalAcceptedAndWrongAnswer(t *testing.T) {
	b := newJobBuilder(judge.ProblemTraditional, "python")
	b.source([]byte("print(input(), end='')\n"))
	b.testCase("case-1", "ok\n", "ok")
	b.testCase("case-2", "no\n", "yes")
	got := runRequest(t, b.job2(), b.store)
	if got.CaseResults[0].Verdict != judge.VerdictAccepted {
		t.Fatalf("case-1: %+v", got.CaseResults[0])
	}
	if got.CaseResults[1].Verdict != judge.VerdictWrongAnswer {
		t.Fatalf("case-2: %+v", got.CaseResults[1])
	}
	if string(b.store.artifact(got.CaseResults[0].OutputFile)) != "ok" {
		t.Fatalf("output artifact: %q", b.store.artifact(got.CaseResults[0].OutputFile))
	}
	if upload := b.store.upload(got.CaseResults[0].OutputFile); upload.kind != "output" || upload.caseID != "case-1" {
		t.Fatalf("output artifact key metadata: %+v", upload)
	}
	if got.CaseResults[0].CheckerMessage != "output and answer are identical." || got.CaseResults[0].Message != "" {
		t.Fatalf("accepted default checker diagnostic: %+v", got.CaseResults[0])
	}
	if got.CaseResults[1].CheckerMessage != "wrong answer on line 1, word 1." || got.CaseResults[1].Message != "" {
		t.Fatalf("wrong-answer default checker diagnostic: %+v", got.CaseResults[1])
	}
}

func TestTraditionalRunOnlyAndExplicitEmptyAnswer(t *testing.T) {
	for _, tc := range []struct {
		name, source, answer string
		runOnly              bool
		want                 judge.Verdict
	}{
		{name: "run only ignores output", source: "print(3)\n", runOnly: true, want: judge.VerdictAccepted},
		{name: "normal answer accepted", source: "print(3)\n", answer: "3", want: judge.VerdictAccepted},
		{name: "normal wrong answer", source: "print(4)\n", answer: "3", want: judge.VerdictWrongAnswer},
		{name: "explicit empty answer remains graded", source: "print(3)\n", want: judge.VerdictWrongAnswer, runOnly: false},
		{name: "blank run only output", source: "pass\n", runOnly: true, want: judge.VerdictAccepted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newJobBuilder(judge.ProblemTraditional, "python")
			b.source([]byte(tc.source))
			b.testCase("case-1", "", tc.answer)
			if tc.name == "explicit empty answer remains graded" {
				b.job.Tests[0].Answer = b.addFile(judge.FileAnswer, nil)
			}
			b.job.RunOnly = tc.runOnly
			got := runRequest(t, b.job2(), b.store)
			if got.Verdict != tc.want {
				t.Fatalf("verdict=%v case=%+v", got.Verdict, got.CaseResults)
			}
			if tc.runOnly && got.CaseResults[0].Score != 100 {
				t.Fatalf("run-only score=%d", got.CaseResults[0].Score)
			}
		})
	}
}

func TestTraditionalDefaultCheckerIgnoresTrailing(t *testing.T) {
	b := newJobBuilder(judge.ProblemTraditional, "python")
	b.source([]byte("print('42')\n"))
	b.testCase("case-1", "", "42 \n\n")
	got := runRequest(t, b.job2(), b.store)
	if got.Verdict != judge.VerdictAccepted {
		t.Fatalf("verdict=%v cases=%+v", got.Verdict, got.CaseResults)
	}
}

func TestTraditionalTokenChecker(t *testing.T) {
	b := newJobBuilder(judge.ProblemTraditional, "python")
	b.source([]byte("print(' 1   2  3 ')\n"))
	b.testCase("case-1", "", "1 2 3")
	b.job.Config.Checker = &judge.CheckerConfig{Kind: judge.CheckerToken}
	got := runRequest(t, b.job2(), b.store)
	if got.Verdict != judge.VerdictAccepted {
		t.Fatalf("verdict=%v cases=%+v", got.Verdict, got.CaseResults)
	}
}

func TestTraditionalTimeLimit(t *testing.T) {
	b := newJobBuilder(judge.ProblemTraditional, "python")
	b.source([]byte("while True:\n  pass\n"))
	b.testCase("case-1", "x\n", "x")
	b.job.Limits.WallMs = 300
	got := runRequest(t, b.job2(), b.store)
	if got.Verdict != judge.VerdictTimeLimit {
		t.Fatalf("verdict=%v", got.Verdict)
	}
}

func TestTraditionalOutputLimit(t *testing.T) {
	b := newJobBuilder(judge.ProblemTraditional, "python")
	b.source([]byte(`print("x" * 100, end="")`))
	b.testCase("case-1", "", "")
	b.job.Limits.OutputBytes = 16
	got := runRequest(t, b.job2(), b.store)
	if got.Verdict != judge.VerdictOutputLimit {
		t.Fatalf("verdict=%v cases=%+v", got.Verdict, got.CaseResults)
	}
}

func TestTraditionalRunOnlyFileIOOutputLimit(t *testing.T) {
	b := newJobBuilder(judge.ProblemTraditional, "python")
	b.source([]byte("open('answer.out', 'w').write('x' * 100)\n"))
	b.testCase("case-1", "", "")
	b.job.RunOnly = true
	b.job.Config.FileIO = &judge.FileIOConfig{Input: "input.in", Output: "answer.out"}
	b.job.Limits.OutputBytes = 16
	got := runRequest(t, b.job2(), b.store)
	if got.Verdict != judge.VerdictOutputLimit {
		t.Fatalf("verdict=%v cases=%+v", got.Verdict, got.CaseResults)
	}
}

func TestChecksumMismatchIsSystemError(t *testing.T) {
	b := newJobBuilder(judge.ProblemTraditional, "python")
	b.source([]byte("print('ok')\n"))
	b.testCase("case-1", "", "ok\n")
	// Corrupt the source object behind the table's back.
	b.store.corrupt(b.job.Sources[0].FileID)
	got := runRequest(t, b.job2(), b.store)
	if got.Verdict != judge.VerdictSystemError {
		t.Fatalf("verdict=%v", got.Verdict)
	}
}

func TestTraditionalHeaders(t *testing.T) {
	b := newJobBuilder(judge.ProblemTraditional, "cpp")
	b.source([]byte("#include <cstdio>\n#include \"answers.h\"\nint main(){ printf(\"%d\\n\", ANSWER); }\n"))
	b.job.Config.Headers = []judge.HeaderSpec{{Name: "answers.h", FileID: b.addFile(judge.FileHeader, []byte("#define ANSWER 42\n"))}}
	b.testCase("case-1", "", "42")
	got := runRequest(t, b.job2(), b.store)
	if got.Verdict != judge.VerdictAccepted {
		t.Fatalf("verdict=%v cases=%+v", got.Verdict, got.CaseResults)
	}
}

func TestTraditionalWrap(t *testing.T) {
	b := newJobBuilder(judge.ProblemTraditional, "cpp")
	b.source([]byte("int ANSWER = 40;"))
	b.job.Config.Wrap = &judge.WrapConfig{
		Append: &judge.FileRef{FileID: b.addFile(judge.FileWrap, []byte("\n#include <cstdio>\nint main(){ printf(\"%d\\n\", ANSWER + 2); return 0; }\n"))},
	}
	b.testCase("case-1", "", "42")
	got := runRequest(t, b.job2(), b.store)
	if got.Verdict != judge.VerdictAccepted {
		t.Fatalf("verdict=%v cases=%+v", got.Verdict, got.CaseResults)
	}
}

func TestTraditionalTestlibChecker(t *testing.T) {
	checkerSource := strings.Join([]string{
		"#include \"testlib.h\"",
		"#include <bits/stdc++.h>",
		"using namespace std;",
		"int main(int argc, char** argv) {",
		"  registerTestlibCmd(argc, argv);",
		"  long long got = ouf.readLong();",
		"  long long want = ans.readLong();",
		"  if (got != want) quitf(_wa, \"got %lld want %lld\", got, want);",
		"  quitf(_ok, \"numbers match\");",
		"}",
	}, "\n")
	b := newJobBuilder(judge.ProblemTraditional, "python")
	b.source([]byte("print(84)\n"))
	b.testCase("case-1", "", "84")
	b.testCase("case-2", "", "21")
	b.job.Config.Checker = &judge.CheckerConfig{
		Kind: judge.CheckerTestlib, Source: &judge.FileRef{FileID: b.addFile(judge.FileChecker, []byte(checkerSource))},
	}
	got := runRequest(t, b.job2(), b.store)
	if got.CaseResults[0].Verdict != judge.VerdictAccepted {
		t.Fatalf("case-1: %+v", got.CaseResults[0])
	}
	if got.CaseResults[1].Verdict != judge.VerdictWrongAnswer {
		t.Fatalf("case-2: %+v", got.CaseResults[1])
	}
}

func TestTraditionalPreservesCompleteOutputArtifacts(t *testing.T) {
	payload := strings.Repeat("x", 700_000) + "\n"
	b := newJobBuilder(judge.ProblemTraditional, "python")
	b.source([]byte("import sys\nsys.stdout.write(sys.stdin.read())\n"))
	b.testCase("case-1", payload, payload)
	b.testCase("case-2", payload, payload)
	b.job.Config.Checker = &judge.CheckerConfig{Kind: judge.CheckerToken}
	got := runRequest(t, b.job2(), b.store)
	if got.Verdict != judge.VerdictAccepted {
		t.Fatalf("verdict=%v cases=%+v", got.Verdict, got.CaseResults)
	}
	for _, c := range got.CaseResults {
		if string(b.store.artifact(c.OutputFile)) != payload || c.OutputTruncated || strings.Contains(c.Message, "truncated") {
			t.Fatalf("complete output lost: ref=%+v truncated=%v message=%q", c.OutputFile, c.OutputTruncated, c.Message)
		}
	}
	if err := got.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestOutputOnly(t *testing.T) {
	b := newJobBuilder(judge.ProblemOutputOnly, "")
	b.source([]byte("answer\n"))
	b.testCase("case-1", "", "answer\n")
	got := runRequest(t, b.job2(), b.store)
	if got.Verdict != judge.VerdictAccepted || string(b.store.artifact(got.CaseResults[0].OutputFile)) != "answer\n" {
		t.Fatalf("result=%+v case=%+v", got, got.CaseResults[0])
	}
	b2 := newJobBuilder(judge.ProblemOutputOnly, "")
	b2.source([]byte("wrong\n"))
	b2.testCase("case-1", "", "answer\n")
	got2 := runRequest(t, b2.job2(), b2.store)
	if got2.Verdict != judge.VerdictWrongAnswer {
		t.Fatalf("result=%+v", got2)
	}
}

func TestTraditionalLanguageVersionAndOptions(t *testing.T) {
	// language_version picks the std, language_options defines a macro the
	// submission needs; both flow into the compile argv.
	b := newJobBuilder(judge.ProblemTraditional, "cpp")
	b.source([]byte("class Solution {\npublic:\n  int sum(int a, int b) { return a + b + EXTRA; }\n};\n"))
	// The generated driver is C++; compile it as the submission unit.
	b.job.Config.Wrap = &judge.WrapConfig{
		Append: &judge.FileRef{FileID: b.addFile(judge.FileWrap, []byte("\n#include <cstdio>\nint main(){ Solution s; int a, b; scanf(\"%d %d\", &a, &b); printf(\"%d\\n\", s.sum(a, b)); }\n"))},
	}
	b.job.LanguageVersion = "11"
	b.job.LanguageOptions = "-DEXTRA=100"
	b.testCase("case", "1 2\n", "103")
	got := runRequest(t, b.job2(), b.store)
	if got.Verdict != judge.VerdictAccepted {
		t.Fatalf("result=%+v case=%+v compile=%q", got, got.CaseResults[0], got.CaseResults[0].Message)
	}
}

// TestFileIORedirect: fileIO jobs stage the case input as a named file in
// the run directory, run without pipe stdio, and read back the named output
// file as the contestant answer.
func TestFileIORedirect(t *testing.T) {
	b := newJobBuilder(judge.ProblemTraditional, "cpp")
	b.source([]byte("#include <cstdio>\nint main(){ FILE* f=fopen(\"data.in\",\"r\"); int x=0; fscanf(f,\"%d\",&x); FILE* o=fopen(\"data.out\",\"w\"); fprintf(o,\"%d\\n\",x*2); return 0; }\n"))
	input := b.addFile(judge.FileInput, []byte("21\n"))
	answer := b.addFile(judge.FileAnswer, []byte("42\n"))
	b.job.Tests = []judge.TestCase{{CaseID: "io", Group: 1, Scoring: judge.ScoringSum, Input: input, Answer: answer}}
	b.job.Config.FileIO = &judge.FileIOConfig{Input: "data.in", Output: "data.out"}
	got := runRequest(t, b.job2(), b.store)
	if got.Verdict != judge.VerdictAccepted {
		t.Fatalf("fileIO verdict: %v score=%d msg=%.200s", got.Verdict, got.Score, got.Message)
	}
}
