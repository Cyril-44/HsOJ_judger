package executor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cyril/HsOJ_judger/internal/compiler"
	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/object"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
	"github.com/cyril/HsOJ_judger/internal/scheduler"
)

func TestTraditionalAcceptedAndWrongAnswer(t *testing.T) {
	source := `print(input(), end="")`
	job := jobFixture(source, "ok\n", "ok")
	got := runTraditional(t, job)
	if got.Verdict != judge.VerdictAccepted || got.Score != 100 {
		t.Fatalf("accepted result: %+v", got)
	}
	job = jobFixture(source, "ok\n", "no")
	got = runTraditional(t, job)
	if got.Verdict != judge.VerdictWrongAnswer || got.Score != 0 {
		t.Fatalf("wrong-answer result: %+v", got)
	}
}

func TestTraditionalTimeLimit(t *testing.T) {
	job := jobFixture("while True:\n  pass\n", "", "x\n")
	job.Limits.WallMs = 150
	got := runTraditional(t, job)
	if got.Verdict != judge.VerdictTimeLimit {
		t.Fatalf("result: %+v", got)
	}
}

func TestTraditionalOutputLimit(t *testing.T) {
	job := jobFixture(`print("x" * 100, end="")`, "", "")
	job.Limits.OutputBytes = 16
	got := runTraditional(t, job)
	if got.Verdict != judge.VerdictOutputLimit {
		t.Fatalf("result: %+v cases=%+v", got, got.CaseResults)
	}
}

func TestChecksumMismatchIsSystemError(t *testing.T) {
	job := jobFixture(`print("ok")`, "", "ok\n")
	job.Source.SHA256 = zeroSHA
	got := runTraditional(t, job)
	if got.Verdict != judge.VerdictSystemError || got.CaseResults[0].Message != "object checksum mismatch" {
		t.Fatalf("result: %+v", got)
	}
}

func TestCustomCheckerAccepted(t *testing.T) {
	dir := filepath.Join(os.TempDir(), "problem", "traditional-submission", "1")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(filepath.Join(os.TempDir(), "problem", "traditional-submission"))
	script := `#!/bin/sh
test "$(cat "$3")" = ok
`
	checker := writeObject(t, dir, "checker.sh", []byte(script))
	job := jobFixture(`print("ok")`, "", "ignored\n")
	job.Checker = mustJSON(t, map[string]any{
		"kind": "custom", "executable": checker,
		"args": []string{"{input}", "{expected}", "{actual}"},
	})
	got := runTraditional(t, job)
	if got.Verdict != judge.VerdictAccepted {
		t.Fatalf("result: %+v case=%+v", got, got.CaseResults[0])
	}
}

func TestCustomCheckerFailureIsSystemError(t *testing.T) {
	dir := filepath.Join(os.TempDir(), "problem", "traditional-submission", "1")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(filepath.Join(os.TempDir(), "problem", "traditional-submission"))
	checker := writeObject(t, dir, "failing-checker.sh", []byte("#!/bin/sh\nexit 2\n"))
	job := jobFixture(`print("ok")`, "", "ignored\n")
	job.Checker = mustJSON(t, map[string]any{"kind": "custom", "executable": checker})
	got := runTraditional(t, job)
	if got.Verdict != judge.VerdictSystemError || got.CaseResults[0].Verdict != judge.VerdictSystemError {
		t.Fatalf("result=%+v case=%+v", got, got.CaseResults[0])
	}
}

func TestOutputOnly(t *testing.T) {
	root := filepath.Join(os.TempDir(), "problem", "output-submission", "1")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(filepath.Join(os.TempDir(), "problem", "output-submission"))
	answer := writeObject(t, root, "answer.txt", []byte("answer\n"))
	expected := writeObject(t, root, "expected.txt", []byte("answer\n"))
	job := baseJob(judge.ProblemOutputOnly, answer)
	job.SubmissionID = "output-submission"
	job.Transfer.RootPath = root
	job.Language = ""
	job.Tests = []judge.TestCase{{CaseID: "case", ExpectedOutput: &expected}}
	got := run(t, job, judge.ProblemOutputOnly)
	if got.Verdict != judge.VerdictAccepted {
		t.Fatalf("result: %+v", got)
	}
}

func runTraditional(t *testing.T, job judge.Job) judge.JobResult {
	t.Helper()
	return run(t, job, judge.ProblemTraditional)
}

func run(t *testing.T, job judge.Job, kind string) judge.JobResult {
	t.Helper()
	if err := job.Validate(); err != nil {
		t.Fatal(err)
	}
	local := sandbox.LocalRunner{AllowInsecure: true}
	request := Request{
		Context: context.Background(), Job: job, WorkRoot: t.TempDir(),
		Loader: object.NewRegistry(object.TempDirectoryLoader{}),
		Compiler: compiler.FileService{
			Runner: local, Languages: map[string]compiler.Language{
				"python": {Name: "Python", Extension: ".py", Run: []string{"python3", "{source}"}, Interpreted: true},
				"shell":  {Name: "Shell", Extension: ".sh", Run: []string{"/bin/sh", "{source}"}, Interpreted: true},
			},
		},
		Runner: local, GroupRunner: local, Allocator: scheduler.NewCPUAllocator([]int{0}),
	}
	return DefaultRegistry().executors[kind].Execute(context.Background(), request)
}

func jobFixture(source, input, expected string) judge.Job {
	root := filepath.Join(os.TempDir(), "problem", "traditional-submission", "1")
	_ = os.MkdirAll(root, 0700)
	sourceRef := writeFixture(root, "source.py", []byte(source))
	inputRef := writeFixture(root, "input.txt", []byte(input))
	expectedRef := writeFixture(root, "expected.txt", []byte(expected))
	job := baseJob(judge.ProblemTraditional, sourceRef)
	job.Tests = []judge.TestCase{{CaseID: "case", Input: &inputRef, ExpectedOutput: &expectedRef}}
	return job
}

func baseJob(kind string, source judge.ObjectRef) judge.Job {
	return judge.Job{
		JobID: "job", SubmissionID: "traditional-submission", RevisionNo: 1, RunID: "run",
		Attempt: 1, ProblemID: "problem", ProblemType: kind, Language: "python", Source: source,
		Transfer: judge.TransferSpec{Kind: judge.TransferTempDirectory, RootPath: filepath.Join(os.TempDir(), "problem", "traditional-submission", "1")},
		Limits:   judge.Limits{CPUMs: 1000, WallMs: 2000, MemoryBytes: 128 << 20, OutputBytes: 1 << 20, Processes: 8},
	}
}

func writeFixture(root, name string, data []byte) judge.ObjectRef {
	_ = os.MkdirAll(root, 0700)
	_ = os.WriteFile(filepath.Join(root, name), data, 0600)
	sum := sha256.Sum256(data)
	return judge.ObjectRef{
		TransferKind: judge.ObjectTempFile, Path: name, SHA256: hex.EncodeToString(sum[:]),
		SizeBytes: int64(len(data)),
	}
}

func writeObject(t *testing.T, root, name string, data []byte) judge.ObjectRef {
	t.Helper()
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, name)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return judge.ObjectRef{
		TransferKind: judge.ObjectTempFile, Path: name,
		SHA256: hex.EncodeToString(sum[:]), SizeBytes: int64(len(data)),
	}
}

func mustJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

const zeroSHA = "0000000000000000000000000000000000000000000000000000000000000000"

func TestTraditionalReportsOutputArtifact(t *testing.T) {
	job := jobFixture("import sys\nsys.stdout.write(sys.stdin.read())", "ok\n", "ok\n")
	got := runTraditional(t, job)
	if got.Verdict != judge.VerdictAccepted {
		t.Fatalf("result: %+v case=%+v", got, got.CaseResults[0])
	}
	if got.CaseResults[0].Output != "ok\n" {
		t.Fatalf("output artifact: %q", got.CaseResults[0].Output)
	}
}

func TestTraditionalTruncatesOutputArtifact(t *testing.T) {
	payload := strings.Repeat("x", int(judge.MaxArtifactBytes)+4096) + "\n"
	job := jobFixture("import sys\nsys.stdout.write(sys.stdin.read())", payload, payload)
	got := runTraditional(t, job)
	if got.Verdict != judge.VerdictAccepted {
		t.Fatalf("result: %+v case=%+v", got, got.CaseResults[0])
	}
	caseResult := got.CaseResults[0]
	if len(caseResult.Output) != int(judge.MaxArtifactBytes) {
		t.Fatalf("output artifact length: %d", len(caseResult.Output))
	}
	if !strings.Contains(caseResult.Message, "output truncated") {
		t.Fatalf("truncation note missing: %q", caseResult.Message)
	}
}
