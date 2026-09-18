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

// Execute grades output-only submissions: the submitted source file is itself
// the answer text and is compared against each case's answer file.
func (OutputOnlyExecutor) Execute(ctx context.Context, request Request) judge.JobResult {
	start := time.Now()
	job := request.Job
	results := make([]judge.CaseResult, len(job.Tests))
	spec := sourceByRole(job, judge.RoleMain)
	if spec == nil {
		for i := range results {
			results[i] = caseResult(job, i, job.Tests[i], judge.VerdictSystemError, 0)
			results[i].Message = "submission source is missing"
		}
		return terminalResult(job, judge.VerdictSystemError, results, start, time.Now())
	}
	submissionPath, err := request.Files.Path(ctx, spec.FileID, judge.FileSource, "answer-submission.txt")
	if err != nil {
		for i := range results {
			results[i] = caseResult(job, i, job.Tests[i], judge.VerdictSystemError, 0)
			results[i].Message = fetchFailure(err)
		}
		return terminalResult(job, judge.VerdictSystemError, results, start, time.Now())
	}

	plan, err := prepareChecker(ctx, request)
	if err != nil {
		for i := range results {
			results[i] = caseResult(job, i, job.Tests[i], judge.VerdictSystemError, 0)
			results[i].Message = err.Error()
		}
		return terminalResult(job, judge.VerdictSystemError, results, start, time.Now())
	}
	if plan.build != nil {
		defer plan.build.Cleanup()
	}

	for i := range job.Tests {
		results[i] = gradeOutputOnlyCase(ctx, request, plan, i, submissionPath)
		if results[i].Verdict == judge.VerdictSystemError {
			markRemainingAfterFatal(job, results, i)
			break
		}
	}
	return terminalResult(job, overallVerdict(results), results, start, time.Now())
}

func gradeOutputOnlyCase(ctx context.Context, request Request, plan *checkerPlan, index int, submissionPath string) judge.CaseResult {
	job := request.Job
	test := job.Tests[index]
	result := caseResult(job, index, test, judge.VerdictSystemError, 0)
	caseDir, err := os.MkdirTemp(request.WorkRoot, "output-only-")
	if err != nil {
		result.Message = "create case workspace failed"
		return result
	}
	defer os.RemoveAll(caseDir)
	answer := filepath.Join(caseDir, "answer")
	if err := stageCaseFile(ctx, request, test.Answer, judge.FileAnswer, answer, "answer"); err != nil {
		return fetchCaseFailure(result, err)
	}
	answerBytes := fileSize(submissionPath)
	outcome := (checker.Evaluator{Config: plan.config, Runner: request.Runner}).Check(ctx, checker.FileRequest{
		AnswerPath: answer, ActualPath: submissionPath, WorkDir: caseDir, PrivateDir: caseDir,
		ExecutablePath: plan.executable, Limits: job.Limits,
	})
	if outcome.Fatal {
		result.Message = outcome.Message
		return result
	}
	if outcome.Accepted {
		result.Verdict, result.Score = judge.VerdictAccepted, clampScore(outcome.Score)
	} else {
		result.Verdict, result.Score, result.Message = judge.VerdictWrongAnswer, 0, outcome.Message
	}
	result.CheckerMessage = outcome.Message
	result.OutputBytes = answerBytes
	outputText, answerTruncated := artifactText(submissionPath, judge.MaxArtifactBytes)
	result.Output = outputText
	if answerTruncated {
		result.Message = noteArtifactTruncation(result.Message, "output")
	}
	return result
}
