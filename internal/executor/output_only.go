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

// Execute selects each test's submitted file and uses the shared checker.
func (OutputOnlyExecutor) Execute(ctx context.Context, request Request) judge.JobResult {
	start := time.Now()
	job := request.Job
	request.report(judge.ProgressCompiled, -1, nil)
	results := make([]judge.CaseResult, len(job.Tests))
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

	results = runCases(ctx, request, func(ctx context.Context, index int) judge.CaseResult {
		if job.Tests[index].Submission == "" {
			result := caseResult(job, index, job.Tests[index], judge.VerdictWrongAnswer, 0)
			result.Message = "required answer file was not submitted"
			return result
		}
		submissionPath, err := request.Files.Path(ctx, job.Tests[index].Submission, judge.FileSource, "answer-submission.txt")
		if err != nil {
			result := caseResult(job, index, job.Tests[index], judge.VerdictSystemError, 0)
			result.Message = fetchFailure(err)
			return result
		}
		return gradeOutputOnlyCase(ctx, request, plan, index, submissionPath)
	})
	return terminalResult(job, overallVerdict(results), results, start, time.Now())
}

func gradeOutputOnlyCase(ctx context.Context, request Request, plan *checkerPlan, index int, submissionPath string) (returned judge.CaseResult) {
	job := request.Job
	test := job.Tests[index]
	result := caseResult(job, index, test, judge.VerdictSystemError, 0)
	caseDir, err := os.MkdirTemp(request.WorkRoot, "output-only-")
	if err != nil {
		result.Message = "create case workspace failed"
		return result
	}
	defer os.RemoveAll(caseDir)
	defer func() {
		artifactCtx, cancel := artifactContext(ctx)
		defer cancel()
		storeCaseArtifact(artifactCtx, request, &returned, "output", submissionPath)
		storeCheckerMessage(artifactCtx, request, &returned, caseDir)
	}()
	input := filepath.Join(caseDir, "input")
	if err := stageCaseFile(ctx, request, test.Input, judge.FileInput, input, "input"); err != nil {
		return fetchCaseFailure(result, err)
	}
	answer := filepath.Join(caseDir, "answer")
	if err := stageCaseFile(ctx, request, test.Answer, judge.FileAnswer, answer, "answer"); err != nil {
		return fetchCaseFailure(result, err)
	}
	cpu, hasCPU := 0, false
	if plan.executable != "" {
		lease, err := leaseCPU(ctx, request)
		if err != nil {
			result.Message = "cpu allocation failed"
			return result
		}
		defer lease.Release()
		cpu, hasCPU = lease.CPU, true
	}
	answerBytes := fileSize(submissionPath)
	outcome := (checker.Evaluator{Config: plan.config, Runner: request.Runner}).Check(ctx, checker.FileRequest{
		InputPath: input, AnswerPath: answer, ActualPath: submissionPath, WorkDir: caseDir, PrivateDir: caseDir,
		CPU: cpu, HasCPU: hasCPU,
		ExecutablePath: plan.executable, Limits: caseLimits(job, test),
	})
	if outcome.Fatal {
		result.Message = outcome.Message
		return result
	}
	if outcome.Accepted {
		result.Verdict, result.Score = judge.VerdictAccepted, clampScore(outcome.Score)
	} else {
		result.Verdict, result.Score = judge.VerdictWrongAnswer, 0
		if plan.config.Kind != checker.KindDefault {
			result.Message = outcome.Message
		}
	}
	result.CheckerMessage = outcome.Message
	result.OutputBytes = answerBytes
	return result
}
