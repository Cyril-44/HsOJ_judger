package security

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/object"
	judgeruntime "github.com/cyril/HsOJ_judger/internal/runtime"
	"github.com/cyril/HsOJ_judger/internal/stream"
)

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

func TestCompleteResultPreservesLargeOutputForEveryCase(t *testing.T) {
	text := strings.Repeat("x", 170_000)
	job, fixture := outputFixture(text, text)
	for i := 1; i < 100; i++ {
		job.Tests = append(job.Tests, judge.TestCase{CaseID: fmt.Sprintf("case-%d", i), Answer: job.Files[1].ID, Submission: job.Tests[0].Submission})
	}
	service := judgeruntime.JudgeService{Objects: object.NewRegistry(fixture), WorkRoot: t.TempDir()}
	result := service.Judge(context.Background(), job)
	if result.Verdict != judge.VerdictAccepted || result.Score != 100 || len(result.CaseResults) != 100 {
		t.Fatalf("budget changed result identity/grade: %+v", result)
	}
	for _, item := range result.CaseResults {
		if item.Verdict != judge.VerdictAccepted || item.Score != 100 || item.Output != text || item.OutputTruncated {
			t.Fatal("text budget changed a case score")
		}
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) < 17_000_000 {
		t.Fatalf("large result was clipped: %d result bytes", len(encoded))
	}
	envelope, err := stream.EncodeResult(result)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := stream.ParseResult(envelope)
	if err != nil || parsed.CaseResults[99].Output != text {
		t.Fatalf("large envelope failed: %v", err)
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
	if len(restored.CaseResults) != 100 || restored.CaseResults[99].Output != text {
		t.Fatal("large Redis result lost its last case output")
	}
	if fixture.loads.Load() != 2 {
		t.Fatalf("repeated cases transferred %d objects", fixture.loads.Load())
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
