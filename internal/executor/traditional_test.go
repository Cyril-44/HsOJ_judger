package executor

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cyril/HsOJ_judger/internal/compiler"
	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/object"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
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
	if previewText(got.CaseResults[0].OutputPreview) != "ok" || len(b.store.uploads) != 0 {
		t.Fatalf("output preview/persistence: %+v", got.CaseResults[0])
	}
	if got.CaseResults[0].CheckerMessage != "ok output and answer are identical." || got.CaseResults[0].Message != "" {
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

func TestTraditionalDefaultCheckerIgnoresLineTrailingWhitespaceButPreservesBlankLines(t *testing.T) {
	for _, tc := range []struct {
		name, answer string
		want         judge.Verdict
	}{
		{name: "trailing spaces", answer: "42 \n", want: judge.VerdictAccepted},
		{name: "extra blank line", answer: "42 \n\n", want: judge.VerdictWrongAnswer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newJobBuilder(judge.ProblemTraditional, "python")
			b.source([]byte("print('42')\n"))
			b.testCase("case-1", "", tc.answer)
			got := runRequest(t, b.job2(), b.store)
			if got.Verdict != tc.want {
				t.Fatalf("verdict=%v want=%v cases=%+v", got.Verdict, tc.want, got.CaseResults)
			}
		})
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
		if c.OutputPreview == nil || c.OutputPreview.Preview != payload[:1024] || c.OutputPreview.Bytes != int64(len(payload)) || !c.OutputPreview.Truncated || c.OutputTruncated {
			t.Fatalf("output preview contract failed: %+v", c)
		}
	}
	if len(b.store.uploads) != 0 {
		t.Fatalf("uploaded per-case outputs: %+v", b.store.uploads)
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
	if got.Verdict != judge.VerdictAccepted || previewText(got.CaseResults[0].OutputPreview) != "answer\n" {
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

func TestFileIOZeroCopyReadOnlyInputAndHardlinkOutputRejection(t *testing.T) {
	cache, err := object.NewCache(filepath.Join(t.TempDir(), "micro-cache"), 1<<20, 16)
	if err != nil {
		t.Fatal(err)
	}
	b := newJobBuilder(judge.ProblemTraditional, "python")
	input := b.addFile(judge.FileInput, []byte("21\n"))
	answer := b.addFile(judge.FileAnswer, []byte("42\n"))
	b.job.Tests = []judge.TestCase{{CaseID: "io", Group: 1, Scoring: judge.ScoringSum, Input: input, Answer: answer}}
	b.job.Config.FileIO = &judge.FileIOConfig{Input: "data.in", Output: "data.out"}

	// Submission 1: prove data.in is hard-linked (nlink >= 2), strictly read-only
	// (opening for write/append fails with PermissionError), and even unlinking
	// data.in inside runDir leaves the cached input untouched for Submission 2.
	sub1 := strings.Join([]string{
		"import errno, os",
		"st = os.stat('data.in')",
		"assert st.st_nlink >= 2, f'expected zero-copy hardlink, got nlink={st.st_nlink}'",
		"assert (st.st_mode & 0o222) == 0, f'input file has write bits: {oct(st.st_mode)}'",
		"for mode in ('w', 'a', 'r+'):",
		"  try:",
		"    open('data.in', mode).close()",
		"    raise SystemExit('input file was writable in mode ' + mode)",
		"  except PermissionError:",
		"    pass",
		"val = int(open('data.in', 'r').read().strip())",
		"os.unlink('data.in')",
		"open('data.in', 'w').write('999999\\n')",
		"open('data.out', 'w').write(f'{val * 2}\\n')",
	}, "\n")
	b.source([]byte(sub1))
	req1 := testRequest(t, b.job2(), b.store)
	req1.ObjectCache = cache
	req1.Files.Cache = cache
	res1 := (TraditionalExecutor{}).Execute(t.Context(), req1)
	if res1.Verdict != judge.VerdictAccepted {
		t.Fatalf("sub1 verdict=%v case=%+v", res1.Verdict, res1.CaseResults)
	}
	// Total loads after sub1: 1 source + 1 input + 1 answer = 3.
	if got := b.store.loads.Load(); got != 3 {
		t.Fatalf("loads after sub1 = %d, want 3", got)
	}

	// Submission 2: tries to cheat by hardlinking data.in -> data.out; safefile
	// rejects Nlink != 1 so output is treated as missing (WA), and input/answer
	// hit the micro-cache with 0 new testdata downloads.
	b.job.Sources = nil
	b.source([]byte("import os\nos.link('data.in', 'data.out')\n"))
	req2 := testRequest(t, b.job2(), b.store)
	req2.ObjectCache = cache
	req2.Files.Cache = cache
	res2 := (TraditionalExecutor{}).Execute(t.Context(), req2)
	if res2.Verdict != judge.VerdictWrongAnswer {
		t.Fatalf("hardlink output trick verdict=%v, want wrong_answer (%+v)", res2.Verdict, res2.CaseResults)
	}
	// Only the new source file was loaded (+1 -> 4).
	if got := b.store.loads.Load(); got != 4 {
		t.Fatalf("loads after sub2 = %d, want 4 (testdata must hit cache)", got)
	}

	// Submission 3: normal solution still reads original uncorrupted "21\n" from cache!
	b.job.Sources = nil
	b.source([]byte("x = int(open('data.in').read())\nopen('data.out', 'w').write(f'{x * 2}\\n')\n"))
	req3 := testRequest(t, b.job2(), b.store)
	req3.ObjectCache = cache
	req3.Files.Cache = cache
	res3 := (TraditionalExecutor{}).Execute(t.Context(), req3)
	if res3.Verdict != judge.VerdictAccepted {
		t.Fatalf("sub3 after unlink attempt verdict=%v case=%+v", res3.Verdict, res3.CaseResults)
	}
	if got := b.store.loads.Load(); got != 5 {
		t.Fatalf("loads after sub3 = %d, want 5", got)
	}
}

func TestMicroCacheOptimizesBatchTestAcrossContestants(t *testing.T) {
	cache, err := object.NewCache(filepath.Join(t.TempDir(), "batch-cache"), 1<<20, 32)
	if err != nil {
		t.Fatal(err)
	}
	b := newJobBuilder(judge.ProblemTraditional, "python")
	for i := 1; i <= 4; i++ {
		b.testCase(fmt.Sprintf("c%d", i), fmt.Sprintf("%d\n", i), fmt.Sprintf("%d\n", i*10))
	}
	headerID := b.addFile(judge.FileWrap, []byte("SCALE = 10\n"))
	b.job.Config.Wrap = &judge.WrapConfig{Prepend: &judge.FileRef{FileID: headerID}}

	const contestants = 6
	for c := 0; c < contestants; c++ {
		b.job.Sources = nil
		b.source([]byte(fmt.Sprintf("# contestant %d\nprint(int(input()) * SCALE)\n", c)))
		req := testRequest(t, b.job2(), b.store)
		req.ObjectCache = cache
		req.Files.Cache = cache
		res := (TraditionalExecutor{}).Execute(t.Context(), req)
		if res.Verdict != judge.VerdictAccepted {
			t.Fatalf("contestant %d verdict=%v cases=%+v", c, res.Verdict, res.CaseResults)
		}
	}
	// Expected downloads across 6 contestants * (4 inputs + 4 answers + 1 wrap + 1 source):
	// Without cache: 6 * 10 = 60 loads.
	// With micro-cache: 4 inputs + 4 answers + 1 wrap + 6 unique sources = 15 loads!
	if got, want := b.store.loads.Load(), int64(4+4+1+contestants); got != want {
		t.Fatalf("batch loads = %d, want %d (expected micro-cache hit on every shared asset)", got, want)
	}
}

func TestRealIsolateFileIOZeroCopyInputStrictlyReadOnly(t *testing.T) {
	if os.Getenv("JUDGE_SECURITY_REAL_ISOLATE") != "1" {
		t.Skip("requires a judge host with isolate; set JUDGE_SECURITY_REAL_ISOLATE=1")
	}
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	cache, err := object.NewCache(filepath.Join(root, "micro-cache"), 1<<20, 16)
	if err != nil {
		t.Fatal(err)
	}
	runner := sandbox.NewIsolateRunner("/usr/bin/isolate", 964)
	b := newJobBuilder(judge.ProblemTraditional, "cpp")
	input := b.addFile(judge.FileInput, []byte("21\n"))
	answer := b.addFile(judge.FileAnswer, []byte("42\n"))
	b.job.Tests = []judge.TestCase{{CaseID: "io", Group: 1, Scoring: judge.ScoringSum, Input: input, Answer: answer}}
	b.job.Config.FileIO = &judge.FileIOConfig{Input: "data.in", Output: "data.out"}
	checkerSrc := "#include \"testlib.h\"\nint main(int argc,char** argv){registerTestlibCmd(argc,argv);int inV=inf.readInt(),got=ouf.readInt(),want=ans.readInt();if(inV*2!=want||got!=want)quitf(_wa,\"bad\");quitf(_ok,\"ok\");}\n"
	b.job.Config.Checker = &judge.CheckerConfig{
		Kind:   judge.CheckerTestlib,
		Source: &judge.FileRef{FileID: b.addFile(judge.FileChecker, []byte(checkerSrc))},
	}

	cppProbe := strings.Join([]string{
		"#include <cstdio>",
		"#include <sys/stat.h>",
		"#include <unistd.h>",
		"int main() {",
		"  if (chmod(\"data.in\", 0666) == 0) return 11;",
		"  if (truncate(\"data.in\", 0) == 0) return 12;",
		"  if (fopen(\"data.in\", \"w\") != nullptr) return 13;",
		"  if (fopen(\"data.in\", \"a\") != nullptr) return 14;",
		"  if (fopen(\"data.in\", \"r+\") != nullptr) return 15;",
		"  FILE* in = fopen(\"data.in\", \"r\");",
		"  if (!in) return 16;",
		"  int x = 0;",
		"  if (fscanf(in, \"%d\", &x) != 1) return 17;",
		"  fclose(in);",
		"  FILE* out = fopen(\"data.out\", \"w\");",
		"  fprintf(out, \"%d\\n\", x * 2);",
		"  fclose(out);",
		"  return 0;",
		"}",
	}, "\n")

	for run := 0; run < 2; run++ {
		b.job.Sources = nil
		b.source([]byte(cppProbe))
		jobWork := filepath.Join(root, fmt.Sprintf("job-%d", run))
		if err := os.MkdirAll(jobWork, 0700); err != nil {
			t.Fatal(err)
		}
		req := testRequest(t, b.job2(), b.store)
		req.WorkRoot = jobWork
		req.Runner = runner
		req.Compiler.Runner = runner
		req.ObjectCache = cache
		req.Files = NewFileStore(b.job2(), object.NewRegistry(b.store), jobWork)
		req.Files.Cache = cache
		res := (TraditionalExecutor{}).Execute(t.Context(), req)
		if res.Verdict != judge.VerdictAccepted {
			t.Fatalf("real isolate run %d verdict=%v msg=%q cases=%+v", run, res.Verdict, res.Message, res.CaseResults)
		}
	}
	// 1 input + 1 answer + 1 checker + 2 sources = 5 total loads across 2 full Isolate runs.
	if got := b.store.loads.Load(); got != 5 {
		t.Fatalf("real isolate loads = %d, want 5", got)
	}
}
