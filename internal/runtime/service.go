package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/cyril/HsOJ_judger/internal/compiler"
	"github.com/cyril/HsOJ_judger/internal/executor"
	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/object"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
	"github.com/cyril/HsOJ_judger/internal/scheduler"
)

type JudgeService struct {
	Pool                   *scheduler.Pool
	Executors              *executor.Registry
	Compiler               compiler.FileService
	Objects                object.Registry
	ObjectCache            *object.Cache
	Artifacts              object.ArtifactStore
	Runner                 sandbox.Runner
	GroupRunner            sandbox.GroupRunner
	Allocator              *scheduler.CPUAllocator
	WorkRoot               string
	MaxConcurrent          int
	Progress               func(judge.JobProgress)
	TestlibDir             string
	TestlibSHA             string
	MaxFileBytes           int64
	MaxMemoryBytes         int64
	TotalMemoryBudgetBytes int64
}

func (s JudgeService) Judge(ctx context.Context, job judge.Job) (result judge.JobResult) {
	start := time.Now()
	result = judge.JobResult{
		JobID: job.JobID, RunID: job.RunID, Attempt: job.Attempt, SubmissionID: job.SubmissionID,
		ProblemID: job.ProblemID, Verdict: judge.VerdictSystemError, StartedAt: start,
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			result = terminalFromPanic(job, start, recovered)
		}
		result.FinishedAt = time.Now()
		if result.CaseCount == 0 {
			result.CaseCount = len(job.Tests)
			result.CaseResults = make([]judge.CaseResult, 0, len(job.Tests))
		}
		if result.SandboxName == "" && s.Runner != nil {
			result.SandboxName = s.Runner.Name()
		}
		if err := result.Validate(); err != nil {
			result.Verdict = judge.VerdictSystemError
			result.Message = "invalid worker result"
			result.Score = 0
			result.CaseResults = emptyCases(job, "invalid worker result")
			result.CaseCount = len(result.CaseResults)
			result.TotalTimeMS, result.PeakMemoryKB = 0, 0
		}
	}()
	if err := job.Validate(); err != nil {
		result.CaseResults = emptyCases(job, "invalid job")
		result.CaseCount = len(result.CaseResults)
		result.Message = "invalid job"
		return result
	}
	if err := s.resourcePolicy(job); err != nil {
		result.CaseResults = emptyCases(job, err.Error())
		result.CaseCount = len(result.CaseResults)
		result.Message = err.Error()
		return result
	}
	registry := s.Executors
	if registry == nil {
		registry = executor.DefaultRegistry()
	}
	item, err := registry.Get(job.ProblemType)
	if err != nil {
		result.CaseResults = emptyCases(job, "executor is not registered")
		result.CaseCount = len(result.CaseResults)
		result.Message = "executor is not registered"
		return result
	}
	maxConcurrent := s.MaxConcurrent
	if maxConcurrent <= 0 {
		maxConcurrent = 1
	}
	if maxConcurrent > len(job.Tests) {
		maxConcurrent = len(job.Tests)
	}
	if s.Allocator != nil && s.Allocator.Total() > 0 && maxConcurrent > s.Allocator.Total() {
		maxConcurrent = s.Allocator.Total()
	}
	if capacity, ok := s.Runner.(interface{ MaxParallelCases(int) int }); ok {
		participants := 1
		if job.ProblemType == judge.ProblemInteractive || job.ProblemType == judge.ProblemCommunication {
			participants = 2
		}
		if limit := capacity.MaxParallelCases(participants); limit > 0 && maxConcurrent > limit {
			maxConcurrent = limit
		}
	}
	workRoot, err := s.workRoot()
	if err != nil {
		result.CaseResults = emptyCases(job, "create job workspace failed")
		result.CaseCount = len(result.CaseResults)
		result.Message = "create job workspace failed"
		return result
	}
	jobRoot, err := os.MkdirTemp(workRoot, "job-")
	if err != nil {
		result.CaseResults = emptyCases(job, "create job workspace failed")
		result.CaseCount = len(result.CaseResults)
		result.Message = "create job workspace failed"
		return result
	}
	defer os.RemoveAll(jobRoot)
	store := executor.NewFileStore(job, s.Objects, jobRoot)
	store.Cache = s.ObjectCache
	if s.Progress != nil {
		s.Progress(judge.JobProgress{JobID: job.JobID, RunID: job.RunID, Attempt: job.Attempt, Phase: judge.ProgressCompiling})
	}
	compilerService := s.Compiler
	if s.Pool != nil && compilerService.Runner != nil {
		compilerService.Runner = scheduledCompiler{runner: compilerService.Runner, pool: s.Pool, allocator: s.Allocator}
	}
	execResult := item.Execute(ctx, executor.Request{
		Context: ctx, Job: job, WorkRoot: jobRoot, Loader: s.Objects, ObjectCache: s.ObjectCache, Files: store, Compiler: compilerService, Artifacts: s.Artifacts,
		Runner: s.Runner, GroupRunner: s.GroupRunner, Allocator: s.Allocator,
		Pool: s.Pool, MaxConcurrent: maxConcurrent, TestlibDir: s.TestlibDir, TestlibSHA: s.TestlibSHA,
		Progress: s.Progress,
	})
	compileDiagnostic := execResult.Message
	if compileDiagnostic == "" && len(execResult.CaseResults) > 0 {
		compileDiagnostic = execResult.CaseResults[0].Message
	}
	if execResult.Verdict == judge.VerdictCompileError && execResult.CompileFile == nil && s.Artifacts != nil && compileDiagnostic != "" {
		// Compiler diagnostics are already bounded by the executor before they
		// reach JobResult. Stage that small message privately so the same artifact
		// contract can carry it without putting diagnostic text in the stream.
		compilePath := filepath.Join(jobRoot, "compile-output")
		if err := os.WriteFile(compilePath, []byte(compileDiagnostic), 0600); err != nil {
			execResult.Verdict = judge.VerdictSystemError
			execResult.Score = 0
			execResult.Message = "store artifact failed"
		} else if ref, err := s.Artifacts.Store(ctx, job, "", "compileOutput", compilePath); err != nil {
			execResult.Verdict = judge.VerdictSystemError
			execResult.Score = 0
			execResult.Message = "store artifact failed"
		} else {
			execResult.CompileFile = ref
			if execResult.Message == compileDiagnostic {
				execResult.Message = ""
			}
			for i := range execResult.CaseResults {
				if execResult.CaseResults[i].Message == compileDiagnostic {
					execResult.CaseResults[i].Message = ""
				}
			}
		}
	}
	if execResult.StartedAt.IsZero() {
		execResult.StartedAt = start
	}
	return execResult
}

func (s JudgeService) workRoot() (string, error) {
	root := s.WorkRoot
	if root == "" {
		root = filepath.Join(os.TempDir(), "hs-oj-judge")
	}
	if !filepath.IsAbs(root) {
		absolute, err := filepath.Abs(root)
		if err != nil {
			return "", err
		}
		root = absolute
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return "", err
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() {
		return "", errors.New("work root is not a directory")
	}
	if resolved, err := filepath.EvalSymlinks(root); err != nil || resolved != root {
		return "", errors.New("work root must not contain a symlink")
	}
	if err := os.Chmod(root, 0700); err != nil {
		return "", err
	}
	return root, nil
}

func emptyCases(job judge.Job, message string) []judge.CaseResult {
	result := make([]judge.CaseResult, len(job.Tests))
	for i, test := range job.Tests {
		result[i] = judge.CaseResult{
			JobID: job.JobID, RunID: job.RunID, CaseID: test.CaseID, CaseNo: i + 1,
			Verdict: judge.VerdictSystemError, Message: message,
		}
	}
	return result
}

func terminalFromPanic(job judge.Job, start time.Time, recovered any) judge.JobResult {
	message := "internal worker error"
	_ = recovered
	return judge.JobResult{
		JobID: job.JobID, RunID: job.RunID, Attempt: job.Attempt, SubmissionID: job.SubmissionID,
		ProblemID: job.ProblemID, Verdict: judge.VerdictSystemError, Score: 0,
		CaseCount: len(job.Tests), CaseResults: emptyCases(job, message),
		StartedAt: start, FinishedAt: time.Now(), Message: message,
	}
}
