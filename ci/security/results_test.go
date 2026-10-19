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
)

func outputFixture(sourceText, answerText string) (judge.Job, *objectFixture) {
	fixture := &objectFixture{}
	source := fixture.entry(judge.FileSource, sourceText)
	answer := fixture.entry(judge.FileAnswer, answerText)
	job := judge.Job{JobID: "result-fixture", RunID: "result-run", Attempt: 1, ProblemType: judge.ProblemOutputOnly,
		Storage: judge.StorageSpec{Kind: judge.StorageMinio, Endpoint: "fixture.test:9000", Bucket: "fixture"},
		Files:   []judge.FileEntry{source, answer}, Sources: []judge.SourceSpec{{Role: judge.RoleMain, FileID: source.ID}},
		Tests: []judge.TestCase{{CaseID: "case", Answer: answer.ID}}}
	return job, fixture
}

func TestResultTextBudgetDoesNotChangeScoresOrDiscardCases(t *testing.T) {
	text := strings.Repeat("x", judge.MaxArtifactBytes)
	job, fixture := outputFixture(text, text)
	for i := 1; i < 100; i++ {
		job.Tests = append(job.Tests, judge.TestCase{CaseID: fmt.Sprintf("case-%d", i), Answer: job.Files[1].ID})
	}
	service := judgeruntime.JudgeService{Objects: object.NewRegistry(fixture), WorkRoot: t.TempDir()}
	result := service.Judge(context.Background(), job)
	if result.Verdict != judge.VerdictAccepted || result.Score != 100 || len(result.CaseResults) != 100 {
		t.Fatalf("budget changed result identity/grade: %+v", result)
	}
	for _, item := range result.CaseResults {
		if item.Verdict != judge.VerdictAccepted || item.Score != 100 {
			t.Fatal("text budget changed a case score")
		}
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) > 2<<20 {
		t.Fatalf("inline output grew with case count: %d result bytes", len(encoded))
	}
	if fixture.loads.Load() != 2 {
		t.Fatalf("repeated cases transferred %d objects", fixture.loads.Load())
	}
}

func TestWorkerRetainsSkippedCasesInTheFinalResult(t *testing.T) {
	job, fixture := outputFixture("42\n", "different answer\n")
	job.Tests[0].Scoring = judge.ScoringMin
	job.Tests = append(job.Tests, judge.TestCase{CaseID: "second-case", Answer: job.Files[1].ID, Scoring: judge.ScoringMin})
	result := (judgeruntime.JudgeService{Objects: object.NewRegistry(fixture), WorkRoot: t.TempDir()}).Judge(context.Background(), job)
	if result.Verdict != judge.VerdictWrongAnswer || len(result.CaseResults) != 2 || result.CaseResults[1].Verdict != judge.VerdictSkipped {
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
				job.Files[0].Bytes = 16<<20 + 1
			case "memory":
				job.Limits.MemoryBytes = 1<<30 + 1
			case "case-memory":
				job.Tests[0].Limits = &judge.Limits{MemoryBytes: 1<<30 + 1}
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

func TestOverallJobDeadlineProducesADurableTerminalShape(t *testing.T) {
	job, fixture := outputFixture("42\n", "42\n")
	delay := &delayedObjects{fixture: fixture, started: make(chan struct{})}
	start := time.Now()
	result := (judgeruntime.JudgeService{Objects: object.NewRegistry(delay), WorkRoot: t.TempDir(), MaxJobWall: 20 * time.Millisecond}).Judge(context.Background(), job)
	if result.Verdict != judge.VerdictSystemError || len(result.CaseResults) != 1 || time.Since(start) > time.Second {
		t.Fatalf("deadline lost terminal result: %+v", result)
	}
	if err := result.Validate(); err != nil {
		t.Fatal(err)
	}
}
