package security

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cyril/HsOJ_judger/internal/compiler"
	"github.com/cyril/HsOJ_judger/internal/executor"
	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/object"
	judgeruntime "github.com/cyril/HsOJ_judger/internal/runtime"
	"github.com/cyril/HsOJ_judger/internal/safefile"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
	"github.com/cyril/HsOJ_judger/internal/scheduler"
	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

type objectFixture struct {
	data  map[string][]byte
	loads atomic.Int32
}

func (f *objectFixture) Kind() string { return judge.StorageMinio }
func (f *objectFixture) Load(ctx context.Context, storage judge.StorageSpec, entry judge.FileEntry, destination string) error {
	f.loads.Add(1)
	data := f.data[entry.ID]
	sum := sha256.Sum256(data)
	if int64(len(data)) != entry.Bytes || hex.EncodeToString(sum[:]) != entry.SHA256 {
		return object.ErrChecksum
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0700); err != nil {
		return err
	}
	return os.WriteFile(destination, data, 0644)
}

func (f *objectFixture) entry(kind, text string) judge.FileEntry {
	if f.data == nil {
		f.data = map[string][]byte{}
	}
	id := uuid.NewString()
	data := []byte(text)
	f.data[id] = data
	sum := sha256.Sum256(data)
	return judge.FileEntry{ID: id, Kind: kind, ObjectKey: id, SHA256: hex.EncodeToString(sum[:]), Bytes: int64(len(data))}
}

func TestDifferentCaseObjectsCannotOverwriteEachOther(t *testing.T) {
	fixture := &objectFixture{}
	first, second := fixture.entry(judge.FileInput, "first case\n"), fixture.entry(judge.FileInput, "second case\n")
	job := judge.Job{Storage: judge.StorageSpec{Kind: judge.StorageMinio}, Files: []judge.FileEntry{first, second}}
	files := executor.NewFileStore(job, object.NewRegistry(fixture), t.TempDir())
	firstPath, err := files.Path(context.Background(), first.ID, judge.FileInput, "input")
	if err != nil {
		t.Fatal(err)
	}
	secondPath, err := files.Path(context.Background(), second.ID, judge.FileInput, "input")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(firstPath)
	if err != nil || string(data) != "first case\n" || firstPath == secondPath {
		t.Fatalf("second testcase overwrote the first testcase: %q, paths %s / %s, err=%v", data, firstPath, secondPath, err)
	}
}

type recoveredFileProbe struct {
	canary string
}

func (recoveredFileProbe) Name() string { return "controlled-file-recovery-probe" }
func (r recoveredFileProbe) Run(ctx context.Context, command sandbox.Command) sandbox.Result {
	// These are ordinary operations available to a sandboxed program. Only
	// the worker can subsequently resolve the absolute host-side target.
	for _, name := range []string{"answer.out", "stderr"} {
		path := filepath.Join(command.Dir, name)
		_ = os.Remove(path)
		if err := os.Symlink(r.canary, path); err != nil {
			return sandbox.Result{SandboxError: true, Err: err}
		}
	}
	return sandbox.Result{ExitCode: 0}
}

func TestRecoveredOutputAndStderrCannotReadHostCanary(t *testing.T) {
	root := t.TempDir()
	canaryText := "PRIVATE-HOST-CANARY-NOT-A-REAL-SECRET"
	canary := filepath.Join(root, "host-canary")
	if err := os.WriteFile(canary, []byte(canaryText), 0600); err != nil {
		t.Fatal(err)
	}
	fixture := &objectFixture{}
	source := fixture.entry(judge.FileSource, "pass\n")
	answer := fixture.entry(judge.FileAnswer, "public expected answer\n")
	job := judge.Job{
		JobID: "security-job", RunID: "security-run", Attempt: 1,
		ProblemType: judge.ProblemTraditional, Language: "python",
		Storage: judge.StorageSpec{Kind: judge.StorageMinio, Endpoint: "objects.test:9000", Bucket: "fixture"},
		Files:   []judge.FileEntry{source, answer}, Sources: []judge.SourceSpec{{Role: judge.RoleMain, FileID: source.ID}},
		Tests:  []judge.TestCase{{CaseID: "case", Answer: answer.ID}},
		Limits: judge.Limits{CPUMs: 1000, WallMs: 1000, MemoryBytes: 64 << 20, OutputBytes: 4096, Processes: 1},
		Config: judge.ProblemConfig{FileIO: &judge.FileIOConfig{Input: "input.in", Output: "answer.out"}},
	}
	if err := job.Validate(); err != nil {
		t.Fatal(err)
	}
	runner := recoveredFileProbe{canary: canary}
	artifacts := newFileArtifactFixture(t)
	service := judgeruntime.JudgeService{
		Compiler: compiler.FileService{Runner: runner, Languages: map[string]compiler.Language{"python": {Name: "Python", Extension: ".py", Interpreted: true, Run: []string{"/usr/bin/python3", "{source}"}}}},
		Runner:   runner, Objects: object.NewRegistry(fixture), Artifacts: artifacts, Allocator: scheduler.NewCPUAllocator([]int{0}), WorkRoot: filepath.Join(root, "jobs"),
	}
	result := service.Judge(context.Background(), job)
	if len(result.CaseResults) != 1 {
		t.Fatalf("missing case result: %+v", result)
	}
	item := result.CaseResults[0]
	if strings.Contains(item.Message, canaryText) {
		t.Fatal("worker exposed host canary through a contestant-created symlink")
	}
	for _, ref := range []*judge.ArtifactRef{item.OutputFile, item.StderrFile} {
		if ref == nil {
			continue
		}
		data, err := artifacts.Read(ref)
		if err != nil || strings.Contains(string(data), canaryText) {
			t.Fatalf("worker exposed host canary in artifact: %v", err)
		}
	}
	if item.Verdict == judge.VerdictAccepted {
		t.Fatal("unsafe contestant output was accepted")
	}
}

func TestIsolateRotationExecutesTheBoxItPrepared(t *testing.T) {
	root := t.TempDir()
	logPath := filepath.Join(root, "calls")
	binary := filepath.Join(root, "isolate")
	script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> '%s'
case "$*" in
  *--box-id=940*--init*) exit 1 ;;
esac
exit 0
`, logPath)
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	runner := sandbox.NewIsolateRunner(binary, 940)
	workspace := filepath.Join(root, "workspace")
	if err := os.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	result := runner.Run(ctx, sandbox.Command{Program: "/usr/bin/true", Dir: workspace, Limits: sandbox.Limits{Wall: time.Second}})
	if result.SandboxError {
		t.Fatalf("failed to use a clean replacement box: %v", result.Err)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.Contains(line, "--run") && strings.Contains(line, "--box-id=940") {
			t.Fatal("runner executed the original dirty box after preparing a different box")
		}
	}
}

func TestFileStoreTransfersAnIdentityOnlyOnceAcrossConcurrentAliases(t *testing.T) {
	fixture := &objectFixture{}
	entry := fixture.entry(judge.FileInput, "shared case input")
	job := judge.Job{Storage: judge.StorageSpec{Kind: judge.StorageMinio}, Files: []judge.FileEntry{entry}}
	store := executor.NewFileStore(job, object.NewRegistry(fixture), t.TempDir())
	done := make(chan error, 32)
	for i := 0; i < 32; i++ {
		go func(i int) {
			_, err := store.Path(context.Background(), entry.ID, entry.Kind, fmt.Sprintf("alias-%d", i))
			done <- err
		}(i)
	}
	for i := 0; i < 32; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if fixture.loads.Load() != 1 {
		t.Fatalf("downloaded the same identity %d times", fixture.loads.Load())
	}
}

func TestHostFileRecoveryRejectsSymlinksHardlinksAndFIFOsWithoutBlocking(t *testing.T) {
	root := t.TempDir()
	canary := filepath.Join(root, "canary")
	if err := os.WriteFile(canary, []byte("temporary private fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "symlink")
	hard := filepath.Join(root, "hardlink")
	fifo := filepath.Join(root, "fifo")
	if err := os.Symlink(canary, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(canary, hard); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(root, "linked-parent")
	if err := os.Symlink(root, parent); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{link, hard, fifo, filepath.Join(parent, "canary")} {
		done := make(chan error, 1)
		go func() {
			f, err := safefile.Open(path)
			if f != nil {
				f.Close()
			}
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("unsafe workspace file accepted")
			}
		case <-time.After(time.Second):
			t.Fatal("workspace FIFO blocked the host worker")
		}
	}
}

func TestRealIsolateSymlinkRecovery(t *testing.T) {
	if os.Getenv("JUDGE_SECURITY_REAL_ISOLATE") != "1" {
		t.Skip("requires a judge host with isolate; set JUDGE_SECURITY_REAL_ISOLATE=1")
	}
	root := t.TempDir()
	canary := filepath.Join(root, "private-canary")
	text := "TEMPORARY-REAL-ISOLATE-HOST-CANARY"
	if err := os.WriteFile(canary, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	runner := &observedFileRecovery{runner: sandbox.NewIsolateRunner("/usr/bin/isolate", 960), canary: canary}
	artifacts := newFileArtifactFixture(t)
	fixture := &objectFixture{}
	source := fixture.entry(judge.FileSource, fmt.Sprintf("import os\nos.symlink(%q, 'answer.out')\nos.unlink('stderr')\nos.symlink(%q, 'stderr')\n", canary, canary))
	answer := fixture.entry(judge.FileAnswer, "expected public answer")
	job := judge.Job{JobID: "live-probe", RunID: "live-probe-run", Attempt: 1, ProblemType: judge.ProblemTraditional, Language: "python",
		Storage: judge.StorageSpec{Kind: judge.StorageMinio, Endpoint: "fixture.test:9000", Bucket: "fixture"}, Files: []judge.FileEntry{source, answer}, Sources: []judge.SourceSpec{{Role: judge.RoleMain, FileID: source.ID}}, Tests: []judge.TestCase{{CaseID: "case", Answer: answer.ID}},
		Limits: judge.Limits{CPUMs: 1000, WallMs: 3000, MemoryBytes: 64 << 20, OutputBytes: 4096, Processes: 1}, Config: judge.ProblemConfig{FileIO: &judge.FileIOConfig{Input: "input.in", Output: "answer.out"}}}
	service := judgeruntime.JudgeService{Runner: runner, Compiler: compiler.FileService{Runner: runner, Languages: map[string]compiler.Language{"python": {Name: "Python", Extension: ".py", Interpreted: true, Run: []string{"/usr/bin/python3", "{source}"}}}}, Objects: object.NewRegistry(fixture), Artifacts: artifacts, Allocator: scheduler.NewCPUAllocator([]int{0}), WorkRoot: filepath.Join(root, "jobs")}
	result := service.Judge(context.Background(), job)
	if len(result.CaseResults) != 1 {
		t.Fatalf("unexpected result: %+v", result)
	}
	item := result.CaseResults[0]
	if strings.Contains(item.Message, text) {
		t.Fatal("real sandbox leaked host canary")
	}
	for _, ref := range []*judge.ArtifactRef{item.OutputFile, item.StderrFile} {
		if ref == nil {
			continue
		}
		data, err := artifacts.Read(ref)
		if err != nil || strings.Contains(string(data), text) {
			t.Fatalf("real sandbox leaked canary in artifact: %v", err)
		}
	}
	if !runner.observed.Load() {
		t.Fatal("real submission did not produce the temporary symlink fixture")
	}
	if (item.Verdict != judge.VerdictWrongAnswer && item.Verdict != judge.VerdictSystemError) || item.ExitCode != 0 {
		t.Fatalf("unsafe output should fail closed without reading the target: %+v", item)
	}
}

type observedFileRecovery struct {
	runner   sandbox.Runner
	canary   string
	observed atomic.Bool
}

func (r *observedFileRecovery) Name() string { return r.runner.Name() }
func (r *observedFileRecovery) Run(ctx context.Context, c sandbox.Command) sandbox.Result {
	result := r.runner.Run(ctx, c)
	if target, err := os.Readlink(filepath.Join(c.Dir, "answer.out")); err == nil && target == r.canary {
		r.observed.Store(true)
	}
	return result
}
