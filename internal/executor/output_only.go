package executor

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/cyril/HsOJ_judger/internal/checker"
	"github.com/cyril/HsOJ_judger/internal/judge"
)

type OutputOnlyExecutor struct{}

func (OutputOnlyExecutor) Kind() string { return judge.ProblemOutputOnly }

func (OutputOnlyExecutor) Execute(ctx context.Context, request Request) judge.JobResult {
	start := time.Now()
	job := request.Job
	results := make([]judge.CaseResult, len(job.Tests))
	for _, i := range executionOrder(job.Tests) {
		test := job.Tests[i]
		if dependencyFailed(job, results, i) {
			results[i] = caseResult(job, i, test, judge.VerdictSkippedDependency, 0)
			results[i].Message = "dependency was not accepted"
			continue
		}
		results[i] = judge.CaseResult{
			JobID: job.JobID, RunID: job.RunID, CaseID: test.CaseID, CaseNo: i + 1,
			Group: test.Group, Verdict: judge.VerdictSystemError,
		}
		caseDir, err := os.MkdirTemp(request.WorkRoot, "output-only-")
		if err != nil {
			results[i].Message = "create case workspace failed"
			markRemainingAfterFatal(job, results, i)
			break
		}
		answer := filepath.Join(caseDir, "answer")
		expected := filepath.Join(caseDir, "expected")
		if err := loadObject(request, job.Source, answer); err != nil {
			results[i] = objectCaseFailure(results[i], err)
			_ = os.RemoveAll(caseDir)
			markRemainingAfterFatal(job, results, i)
			break
		}
		answerBytes := answerSize(answer)
		// The submitted answer is itself the contestant output artifact.
		outputText, answerTruncated := artifactText(answer, judge.MaxArtifactBytes)
		results[i].Output = outputText
		if err := loadObject(request, *test.ExpectedOutput, expected); err != nil {
			results[i] = objectCaseFailure(results[i], err)
			_ = os.RemoveAll(caseDir)
			markRemainingAfterFatal(job, results, i)
			break
		}
		cfg, err := checkerConfig(job, test)
		if err != nil {
			results[i].Verdict, results[i].Message = judge.VerdictSystemError, "invalid checker configuration"
			_ = os.RemoveAll(caseDir)
			markRemainingAfterFatal(job, results, i)
			break
		}
		outcome := (checker.Evaluator{
			Config: cfg, Runner: request.Runner, Loader: request.Loader, Transfer: job.Transfer,
		}).Check(ctx, checker.FileRequest{
			ExpectedPath: expected, ActualPath: answer, WorkDir: caseDir, Limits: job.Limits,
		})
		_ = os.RemoveAll(caseDir)
		if outcome.Fatal {
			results[i].Verdict, results[i].Message = judge.VerdictSystemError, outcome.Message
			markRemainingAfterFatal(job, results, i)
			break
		}
		if outcome.Accepted {
			results[i].Verdict, results[i].Score = judge.VerdictAccepted, clampScore(outcome.Score)
		} else {
			results[i].Verdict, results[i].Score, results[i].Message = judge.VerdictWrongAnswer, 0, outcome.Message
		}
		results[i].OutputBytes = answerBytes
		if answerTruncated {
			results[i].Message = noteArtifactTruncation(results[i].Message, "output")
		}
	}
	return terminalResult(job, overallVerdict(results), results, start, time.Now())
}

func answerSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}
