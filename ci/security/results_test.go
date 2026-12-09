package security

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/object"
	judgeruntime "github.com/cyril/HsOJ_judger/internal/runtime"
	"github.com/cyril/HsOJ_judger/internal/safefile"
	"github.com/cyril/HsOJ_judger/internal/stream"
	"github.com/google/uuid"
)

type fileArtifactFixture struct {
	root  string
	mu    sync.Mutex
	paths map[string]string
}

func newFileArtifactFixture(t *testing.T) *fileArtifactFixture {
	t.Helper()
	return &fileArtifactFixture{root: t.TempDir(), paths: make(map[string]string)}
}

func (f *fileArtifactFixture) Store(_ context.Context, _ judge.Job, _ string, _ string, sourcePath string) (*judge.ArtifactRef, error) {
	source, err := safefile.Open(sourcePath)
	if err != nil {
		return nil, err
	}
	defer source.Close()
	info, err := source.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > judge.MaxObjectBytes {
		return nil, fmt.Errorf("invalid fixture artifact size")
	}
	id := uuid.NewString()
	path := filepath.Join(f.root, id)
	dest, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	hash := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(dest, hash), io.LimitReader(source, info.Size()+1))
	closeErr := dest.Close()
	if copyErr != nil {
		return nil, copyErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if written != info.Size() {
		return nil, fmt.Errorf("fixture artifact size changed")
	}
	f.mu.Lock()
	f.paths[id] = path
	f.mu.Unlock()
	return &judge.ArtifactRef{ID: id, Bytes: written, SHA256: hex.EncodeToString(hash.Sum(nil))}, nil
}

func (f *fileArtifactFixture) Read(ref *judge.ArtifactRef) ([]byte, error) {
	if ref == nil {
		return nil, fmt.Errorf("missing artifact reference")
	}
	f.mu.Lock()
	path := f.paths[ref.ID]
	f.mu.Unlock()
	if path == "" {
		return nil, fmt.Errorf("unknown fixture artifact")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, ref.Bytes+1))
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	if int64(len(data)) != ref.Bytes || hex.EncodeToString(sum[:]) != ref.SHA256 {
		return nil, fmt.Errorf("fixture artifact verification failed")
	}
	return data, nil
}

func outputFixture(sourceText, answerText string) (judge.Job, *objectFixture) {
	fixture := &objectFixture{}
	source := fixture.entry(judge.FileSource, sourceText)
	answer := fixture.entry(judge.FileAnswer, answerText)
	job := judge.Job{JobID: "result-fixture", RunID: "result-run", Attempt: 1, ProblemType: judge.ProblemOutputOnly,
		Storage: judge.StorageSpec{Kind: judge.StorageMinio, Endpoint: "fixture.test:9000", Bucket: "fixture"},
		Files:   []judge.FileEntry{source, answer}, Sources: []judge.SourceSpec{},
		Tests: []judge.TestCase{{CaseID: "case", Answer: answer.ID, Submission: source.ID}}}
	return job, fixture
}

func TestCompleteResultKeepsLargeOutputPreviewOnlyAcrossRedis(t *testing.T) {
	text := strings.Repeat("x", 170_000)
	job, fixture := outputFixture(text, text)
	artifacts := newFileArtifactFixture(t)
	for i := 1; i < 100; i++ {
		job.Tests = append(job.Tests, judge.TestCase{CaseID: fmt.Sprintf("case-%d", i), Answer: job.Files[1].ID, Submission: job.Tests[0].Submission})
	}
	service := judgeruntime.JudgeService{Objects: object.NewRegistry(fixture), Artifacts: artifacts, WorkRoot: t.TempDir()}
	result := service.Judge(context.Background(), job)
	if result.Verdict != judge.VerdictAccepted || result.Score != 100 || len(result.CaseResults) != 100 {
		t.Fatalf("budget changed result identity/grade: %+v", result)
	}
	for _, item := range result.CaseResults {
		if item.Verdict != judge.VerdictAccepted || item.Score != 100 || item.OutputFile != nil || item.OutputTruncated {
			t.Fatalf("preview-only output changed case grade or retained an output artifact: %+v", item)
		}
		if item.OutputPreview == nil || item.OutputPreview.Preview != strings.Repeat("x", 1024) ||
			item.OutputPreview.Bytes != int64(len(text)) || !item.OutputPreview.Truncated {
			t.Fatalf("incorrect output preview metadata: %+v", item.OutputPreview)
		}
	}
	artifacts.mu.Lock()
	storedPaths := len(artifacts.paths)
	artifacts.mu.Unlock()
	entries, err := os.ReadDir(artifacts.root)
	if err != nil || storedPaths != 0 || len(entries) != 0 {
		t.Fatalf("output artifact was generated: tracked=%d files=%d err=%v", storedPaths, len(entries), err)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) > 1<<20 || strings.Contains(string(encoded), `"output":`) || strings.Contains(string(encoded), text) {
		t.Fatalf("result retained full output or exceeded metadata budget: %d bytes", len(encoded))
	}
	envelope, err := stream.EncodeResult(result)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := stream.ParseResult(envelope)
	if err != nil || parsed.CaseResults[99].OutputFile != nil || parsed.CaseResults[99].OutputPreview == nil {
		t.Fatalf("large envelope failed: %v", err)
	}
	if parsed.CaseResults[99].OutputPreview.Preview != strings.Repeat("x", 1024) ||
		parsed.CaseResults[99].OutputPreview.Bytes != int64(len(text)) || !parsed.CaseResults[99].OutputPreview.Truncated {
		t.Fatalf("preview metadata did not round trip: %+v", parsed.CaseResults[99].OutputPreview)
	}
	client := isolatedRedis(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := (stream.RedisPublisher{Client: client, Stream: "fixture:results"}).PublishResult(ctx, judge.MessageTypeJobResult, result); err != nil {
		t.Fatal(err)
	}
	if _, err := (stream.RedisPublisher{Client: client, Stream: "fixture:durable"}).PublishResultOnce(ctx, "large-once", result); err != nil {
		t.Fatal(err)
	}
	messages, err := client.XRange(ctx, "fixture:results", "-", "+").Result()
	if err != nil || len(messages) != 1 {
		t.Fatalf("Redis result missing: %v", err)
	}
	var restored judge.JobResult
	if err := json.Unmarshal([]byte(messages[0].Values["payload"].(string)), &restored); err != nil {
		t.Fatal(err)
	}
	if len(restored.CaseResults) != 100 || restored.CaseResults[99].OutputFile != nil || restored.CaseResults[99].OutputPreview == nil {
		t.Fatal("Redis result lost its last case output preview")
	}
	if restored.CaseResults[99].OutputPreview.Preview != strings.Repeat("x", 1024) ||
		restored.CaseResults[99].OutputPreview.Bytes != int64(len(text)) || !restored.CaseResults[99].OutputPreview.Truncated {
		t.Fatalf("Redis output preview metadata did not round trip: %+v", restored.CaseResults[99].OutputPreview)
	}
	if fixture.loads.Load() != 101 {
		t.Fatalf("expected one source transfer and one case-private answer transfer per case; got %d", fixture.loads.Load())
	}
}

func TestWorkerRetainsAllMinGroupCasesInTheFinalResult(t *testing.T) {
	job, fixture := outputFixture("42\n", "different answer\n")
	job.Tests[0].Scoring = judge.ScoringMin
	job.Tests = append(job.Tests, judge.TestCase{CaseID: "second-case", Answer: job.Files[1].ID, Submission: job.Tests[0].Submission, Scoring: judge.ScoringMin})
	result := (judgeruntime.JudgeService{Objects: object.NewRegistry(fixture), WorkRoot: t.TempDir()}).Judge(context.Background(), job)
	if result.Verdict != judge.VerdictWrongAnswer || len(result.CaseResults) != 2 || result.CaseResults[1].Verdict != judge.VerdictWrongAnswer {
		t.Fatalf("lost the partial case history: %+v", result)
	}
	if err := result.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerRejectsExcessiveResourcesBeforeFetchingObjects(t *testing.T) {
	for _, kind := range []string{"file-total", "code-size", "memory", "case-memory"} {
		t.Run(kind, func(t *testing.T) {
			job, fixture := outputFixture("42\n", "42\n")
			service := judgeruntime.JudgeService{Objects: object.NewRegistry(fixture), WorkRoot: t.TempDir()}
			switch kind {
			case "file-total":
				service.MaxFileBytes = 1
			case "code-size":
				job.ProblemType = judge.ProblemTraditional
				job.Language = "python"
				job.Sources = []judge.SourceSpec{{Role: judge.RoleMain, FileID: job.Tests[0].Submission}}
				job.Tests[0].Submission = ""
				job.Files[0].Bytes = 16<<20 + 1
			case "memory":
				job.Limits.MemoryBytes = judgeruntime.DefaultMaxMemoryBytes + 1
			case "case-memory":
				job.Tests[0].Limits = &judge.Limits{MemoryBytes: judgeruntime.DefaultMaxMemoryBytes + 1}
			}
			if err := job.Validate(); err != nil {
				t.Fatalf("fixture invalid before resource policy: %v", err)
			}
			result := service.Judge(context.Background(), job)
			if result.Verdict != judge.VerdictSystemError || !strings.Contains(result.Message, "budget") || fixture.loads.Load() != 0 {
				t.Fatalf("resource policy did not reject before fetch: %+v", result)
			}
		})
	}
}

func TestWorkerAcceptsSixGiBMemoryBudgetAndHonorsExplicitCap(t *testing.T) {
	job, fixture := outputFixture("42\n", "42\n")
	job.Limits.MemoryBytes = 6 << 30
	job.Tests[0].Limits = &judge.Limits{MemoryBytes: 6 << 30}
	service := judgeruntime.JudgeService{Objects: object.NewRegistry(fixture), WorkRoot: t.TempDir()}
	result := service.Judge(context.Background(), job)
	if result.Verdict != judge.VerdictAccepted || len(result.CaseResults) != 1 {
		t.Fatalf("6 GiB rejected by the default memory policy: %+v", result)
	}
	service.MaxMemoryBytes = 2 << 30
	if result := service.Judge(context.Background(), job); result.Verdict != judge.VerdictSystemError || result.Message != "job memory exceeds worker budget" {
		t.Fatalf("explicit operator budget ignored: %+v", result)
	}
}

func TestParentCancellationProducesADurableTerminalShape(t *testing.T) {
	job, fixture := outputFixture("42\n", "42\n")
	delay := &delayedObjects{fixture: fixture, started: make(chan struct{})}
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	result := (judgeruntime.JudgeService{Objects: object.NewRegistry(delay), WorkRoot: t.TempDir()}).Judge(ctx, job)
	if result.Verdict != judge.VerdictSystemError || len(result.CaseResults) != 1 || time.Since(start) > time.Second {
		t.Fatalf("deadline lost terminal result: %+v", result)
	}
	if err := result.Validate(); err != nil {
		t.Fatal(err)
	}
}
