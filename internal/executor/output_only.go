package executor

import (
	"context"
	"os"
	"time"

	"github.com/cyril/HsOJ_judger/internal/checker"
	"github.com/cyril/HsOJ_judger/internal/judge"
)

type OutputOnlyExecutor struct{}

func (OutputOnlyExecutor) Kind() string { return judge.ProblemOutputOnly }

type preparedOutputOnly struct {
	files      stagedCaseFiles
	submission string
}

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

	results = runPreparedCases(ctx, request,
		func(ctx context.Context, index int) (preparedOutputOnly, func(), *judge.CaseResult) {
			test := job.Tests[index]
			if test.Submission == "" {
				missing := caseResult(job, index, test, judge.VerdictWrongAnswer, 0)
				missing.Message = "required answer file was not submitted"
				return preparedOutputOnly{}, func() {}, &missing
			}
			submissionPath, err := request.Files.Path(ctx, test.Submission, judge.FileSource, "answer-submission.txt")
			if err != nil {
				failed := caseResult(job, index, test, judge.VerdictSystemError, 0)
				failed.Message = fetchFailure(err)
				return preparedOutputOnly{}, func() {}, &failed
			}
			files, cleanup, prepFail := prepareCaseForRun(ctx, request, index, true)
			if prepFail != nil {
				return preparedOutputOnly{}, func() {}, prepFail
			}
			return preparedOutputOnly{files: files, submission: submissionPath}, cleanup, nil
		},
		func(ctx context.Context, index int, prepared preparedOutputOnly) judge.CaseResult {
			return gradePreparedOutputOnlyCase(ctx, request, plan, index, prepared.submission, prepared.files)
		},
	)
	return terminalResult(job, overallVerdict(results), results, start, time.Now())
}

func gradeOutputOnlyCase(ctx context.Context, request Request, plan *checkerPlan, index int, submissionPath string) judge.CaseResult {
	files, cleanup, prepFail := prepareCaseForRun(ctx, request, index, true)
	if prepFail != nil {
		return *prepFail
	}
	defer cleanup()
	return gradePreparedOutputOnlyCase(ctx, request, plan, index, submissionPath, files)
}

func gradePreparedOutputOnlyCase(ctx context.Context, request Request, plan *checkerPlan, index int, submissionPath string, files stagedCaseFiles) (returned judge.CaseResult) {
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
		previewCaseFile(&returned, "output", submissionPath)
		storeCheckerMessage(&returned)
	}()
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
		InputPath: files.Input, AnswerPath: files.Answer, ActualPath: submissionPath, WorkDir: caseDir,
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
