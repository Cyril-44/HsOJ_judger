package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/cyril/HsOJ_judger/internal/executor"
	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/object"
)

type compileFailureExecutor struct{}

func (compileFailureExecutor) Kind() string { return judge.ProblemOutputOnly }

func (compileFailureExecutor) Execute(_ context.Context, request executor.Request) judge.JobResult {
	start := time.Now()
	caseResult := judge.CaseResult{JobID: request.Job.JobID, RunID: request.Job.RunID,
		CaseID: request.Job.Tests[0].CaseID, CaseNo: 1, Verdict: judge.VerdictCompileError,
		Message: "compiler diagnostic"}
	return judge.JobResult{JobID: request.Job.JobID, RunID: request.Job.RunID, Attempt: request.Job.Attempt,
		Verdict: judge.VerdictCompileError, Score: 0, CaseCount: 1, CaseResults: []judge.CaseResult{caseResult},
		Message: caseResult.Message, StartedAt: start, FinishedAt: time.Now()}
}

type artifactSinkProbe struct {
	path, caseID, kind, contents string
	err                          error
}

func (s *artifactSinkProbe) Store(_ context.Context, _ judge.Job, caseID, kind, path string) (*judge.ArtifactRef, error) {
	s.path, s.caseID, s.kind = path, caseID, kind
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	s.contents = string(data)
	if s.err != nil {
		return nil, s.err
	}
	sum := sha256.Sum256(data)
	return &judge.ArtifactRef{ID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", Bytes: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}, nil
}

func TestCompileDiagnosticIsStoredBeforeJobWorkspaceCleanup(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(compileFailureExecutor{}); err != nil {
		t.Fatal(err)
	}
	sink := &artifactSinkProbe{}
	service := JudgeService{Executors: registry, Artifacts: sink, WorkRoot: t.TempDir()}
	result := service.Judge(context.Background(), outputOnlyJob())

	if result.Verdict != judge.VerdictCompileError || result.CompileFile == nil {
		t.Fatalf("result=%+v", result)
	}
	if sink.caseID != "" || sink.kind != "compileOutput" || sink.contents != "compiler diagnostic" {
		t.Fatalf("store args case=%q kind=%q contents=%q", sink.caseID, sink.kind, sink.contents)
	}
	if _, err := os.Stat(sink.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("job workspace artifact should be cleaned after storage: stat err=%v", err)
	}
	if err := result.Validate(); err != nil {
		t.Fatalf("result should remain valid: %v", err)
	}
}

func TestCompileArtifactStoreFailureBecomesSystemError(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(compileFailureExecutor{}); err != nil {
		t.Fatal(err)
	}
	sink := &artifactSinkProbe{err: errors.New("storage offline")}
	service := JudgeService{Executors: registry, Artifacts: sink, WorkRoot: t.TempDir()}
	result := service.Judge(context.Background(), outputOnlyJob())
	if result.Verdict != judge.VerdictSystemError || result.Message != "store artifact failed" || result.CompileFile != nil {
		t.Fatalf("result=%+v", result)
	}
	if err := result.Validate(); err != nil {
		t.Fatalf("failure result should remain valid: %v", err)
	}
}

func TestExecutorReceivesArtifactStore(t *testing.T) {
	registry := executor.NewRegistry()
	probe := &artifactRequestProbe{}
	if err := registry.Register(probe); err != nil {
		t.Fatal(err)
	}
	sink := &artifactSinkProbe{}
	_ = (JudgeService{Executors: registry, Artifacts: sink, WorkRoot: t.TempDir()}).Judge(context.Background(), outputOnlyJob())
	if probe.got != sink {
		t.Fatal("executor did not receive the configured artifact store")
	}
}

type artifactRequestProbe struct{ got object.ArtifactStore }

func (*artifactRequestProbe) Kind() string { return judge.ProblemOutputOnly }

func (p *artifactRequestProbe) Execute(_ context.Context, request executor.Request) judge.JobResult {
	p.got = request.Artifacts
	start := time.Now()
	caseResult := judge.CaseResult{JobID: request.Job.JobID, RunID: request.Job.RunID,
		CaseID: request.Job.Tests[0].CaseID, CaseNo: 1, Verdict: judge.VerdictAccepted, Score: 100}
	return judge.JobResult{JobID: request.Job.JobID, RunID: request.Job.RunID, Attempt: request.Job.Attempt,
		Verdict: judge.VerdictAccepted, Score: 100, CaseCount: 1, CaseResults: []judge.CaseResult{caseResult},
		StartedAt: start, FinishedAt: time.Now()}
}
