package executor

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/cyril/HsOJ_judger/internal/checker"
	"github.com/cyril/HsOJ_judger/internal/compiler"
	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
)

type InteractiveExecutor struct{}

func (InteractiveExecutor) Kind() string { return judge.ProblemInteractive }

func (InteractiveExecutor) Execute(ctx context.Context, request Request) judge.JobResult {
	start := time.Now()
	job := request.Job
	if request.GroupRunner == nil || request.Compiler.Runner == nil {
		return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, "interactive sandbox is not configured"), start, time.Now())
	}
	definition, ok := languageDefinition(request, job.Language)
	if !ok {
		return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, "submission language is not configured"), start, time.Now())
	}
	unit, err := assembleUnit(ctx, request.Files, job, judge.RoleMain, definition.Extension)
	if err != nil {
		return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, fetchFailure(err)), start, time.Now())
	}
	userBuild, outcome := compileAssembled(ctx, request, job.Language, definition, unit, "interactive-user")
	if userBuild == nil {
		return compileTerminal(ctx, request, outcome, start)
	}
	defer userBuild.Cleanup()
	request.report(judge.ProgressCompiled, -1, nil)

	interactorEntry, err := request.Files.Entry(job.Config.Interactor.FileID, judge.FileInteractor)
	if err != nil {
		return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, "interactor file is missing"), start, time.Now())
	}
	interactorBuild, interactorOutcome := compileTestlibProgram(ctx, request, request.Files, interactorEntry, request.WorkRoot, "interactor")
	if interactorBuild == nil {
		if interactorOutcome.Failure == compiler.FailureCompileError {
			return interactorCompileTerminal(ctx, request, interactorOutcome, start)
		}
		_ = interactorOutcome.Cleanup()
		return trustedCompileTerminal(job, start)
	}
	defer interactorBuild.Cleanup()

	var plan *checkerPlan
	if job.Config.Checker != nil {
		plan, err = prepareChecker(ctx, request)
		if err != nil {
			return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, err.Error()), start, time.Now())
		}
		if plan.build != nil {
			defer plan.build.Cleanup()
		}
	}
	results := runCases(ctx, request, func(ctx context.Context, index int) judge.CaseResult {
		return runInteractiveCase(ctx, request, index, func(dir string) (string, []string, error) {
			return stageProgramIn(userBuild, dir)
		}, interactorBuild.Executable, plan)
	})
	return terminalResult(job, overallVerdict(results), results, start, time.Now())
}

// programFactory stages a contestant program into a case-private directory.
type programFactory func(dir string) (string, []string, error)

func trustedCompileTerminal(job judge.Job, start time.Time) judge.JobResult {
	return terminalResult(job, judge.VerdictSystemError,
		allCases(job, judge.VerdictSystemError, "interactor preparation failed"), start, time.Now())
}

func interactorCompileTerminal(ctx context.Context, request Request, outcome compiler.FileResult, start time.Time) judge.JobResult {
	defer outcome.Cleanup()
	message, _ := wireText(outcome.Message, 512)
	result := terminalResult(request.Job, judge.VerdictSystemError,
		allCases(request.Job, judge.VerdictSystemError, "interactor compilation failed: "+message), start, time.Now())
	if request.Artifacts != nil && outcome.DiagnosticPath != "" {
		ref, err := uploadCompileArtifact(ctx, request, outcome.DiagnosticPath)
		if err != nil {
			return terminalResult(request.Job, judge.VerdictSystemError, allCases(request.Job, judge.VerdictSystemError, "store artifact failed"), start, time.Now())
		}
		result.CompileFile = ref
		result.Message = "interactor compilation failed"
		for i := range result.CaseResults {
			result.CaseResults[i].Message = "interactor compilation failed"
		}
	}
	return result
}

func languageDefinition(request Request, language string) (compiler.Language, bool) {
	if request.Compiler.Languages != nil {
		def, ok := request.Compiler.Languages[language]
		return def, ok
	}
	def, ok := compiler.DefaultLanguages[language]
	return def, ok
}

// runInteractiveCase runs the testlib interactor against the user program:
// argv = [input, interactor-output, answer]; the interactor's stdout feeds the user's stdin and
// the user's stdout feeds the interactor's stdin.
func runInteractiveCase(ctx context.Context, request Request, index int, stage programFactory, interactorPath string, plans ...*checkerPlan) (returned judge.CaseResult) {
	job := request.Job
	test := job.Tests[index]
	base := caseResult(job, index, test, judge.VerdictSystemError, 0)
	caseDir, err := os.MkdirTemp(request.WorkRoot, "interactive-case-")
	if err != nil {
		base.Message = "create case workspace failed"
		return base
	}
	defer os.RemoveAll(caseDir)
	var outputCapture, feedCapture *streamCapture
	userStderr := filepath.Join(caseDir, "user.stderr")
	interactorStderr := filepath.Join(caseDir, "interactor.stderr")
	defer func() {
		artifactCtx, cancel := artifactContext(ctx)
		defer cancel()
		if outputCapture != nil {
			_ = outputCapture.Close()
			if outputCapture.err != nil {
				returned.Verdict, returned.Score, returned.Message = judge.VerdictSystemError, 0, "store artifact failed"
			}
			storeCaseArtifact(artifactCtx, request, &returned, "output", outputCapture.path)
			outputCapture.cleanup()
		}
		if feedCapture != nil {
			_ = feedCapture.Close()
			if feedCapture.err != nil {
				returned.Verdict, returned.Score, returned.Message = judge.VerdictSystemError, 0, "store artifact failed"
			}
			storeCaseArtifact(artifactCtx, request, &returned, "feed", feedCapture.path)
			feedCapture.cleanup()
		}
		storeCaseArtifact(artifactCtx, request, &returned, "stderr", userStderr)
		storeCaseArtifact(artifactCtx, request, &returned, "checkerOutput", interactorStderr)
	}()

	input := filepath.Join(caseDir, "input")
	answer := filepath.Join(caseDir, "answer")
	if err := stageCaseFile(ctx, request, test.Input, judge.FileInput, input, "input"); err != nil {
		return fetchCaseFailure(base, err)
	}
	if err := stageCaseFile(ctx, request, test.Answer, judge.FileAnswer, answer, "answer"); err != nil {
		return fetchCaseFailure(base, err)
	}

	userDir := filepath.Join(caseDir, "user")
	interactorDir := filepath.Join(caseDir, "interactor")
	if err := os.MkdirAll(userDir, 0755); err != nil {
		base.Message = "create process workspace failed"
		return base
	}
	if err := os.MkdirAll(interactorDir, 0755); err != nil {
		base.Message = "create process workspace failed"
		return base
	}
	userProgram, userArgs, err := stage(userDir)
	if err != nil {
		base.Message = "prepare submission failed"
		return base
	}
	interactorOutput := filepath.Join(caseDir, "interactor-output")
	if err := os.WriteFile(interactorOutput, nil, 0600); err != nil {
		base.Message = "prepare interactor output failed"
		return base
	}
	interactorProgram, interactorArgs, err := stageBinaryIn(interactorPath, interactorDir, input, interactorOutput, answer)
	if err != nil {
		base.Message = "prepare interactor failed"
		return base
	}

	userToJudge, judgeToUser, closePipes, err := makePipePair()
	if err != nil {
		base.Message = "create interactive pipes failed"
		return base
	}
	defer closePipes()

	outputCapture, err = newStreamCaptureAt(userToJudge.writer, recordsInteraction(test), filepath.Join(caseDir, "output.stream"))
	if err != nil {
		base.Message = "create transcript file failed"
		return base
	}
	feedCapture, err = newStreamCaptureAt(judgeToUser.writer, recordsInteraction(test), filepath.Join(caseDir, "feed.stream"))
	if err != nil {
		base.Message = "create transcript file failed"
		return base
	}

	lease, err := leaseCPU(ctx, request)
	if err != nil {
		base.Message = "cpu allocation failed"
		return base
	}
	defer lease.Release()
	effective := caseLimits(job, test)
	userArgs, env, limits := contestantRuntime(job.Language, effective, userArgs)
	specs := []sandbox.ProcessSpec{
		{
			Name: "user", Stdin: judgeToUser.reader,
			Stdout: outputCapture.writer(),
			Command: sandbox.Command{
				Program: userProgram, Args: userArgs, Dir: userDir, Limits: limits, Env: env,
				StderrPath: userStderr, Stdin: []byte{}, CPU: lease.CPU, HasCPU: true,
				Mounts: []sandbox.Mount{{Host: userDir, Container: userDir, ReadOnly: true}},
			},
		},
		{
			Name: "interactor", Stdin: userToJudge.reader,
			Stdout: feedCapture.writer(),
			Command: sandbox.Command{
				Program: interactorProgram, Args: interactorArgs, Dir: interactorDir,
				Limits:     interactorLimits(job, test),
				StderrPath: interactorStderr, Stdin: []byte{}, CPU: lease.CPU, HasCPU: true,
				Mounts: []sandbox.Mount{
					{Host: interactorDir, Container: interactorDir, ReadOnly: true},
					{Host: caseDir, Container: caseDir, ReadOnly: true},
				},
			},
		},
	}
	caseCtx, cancel := context.WithTimeout(ctx, effective.Wall())
	defer cancel()
	processResults := request.GroupRunner.RunGroup(caseCtx, specs)
	closePipes()
	userResult, judgeResult := processResult(processResults, "user"), processResult(processResults, "interactor")
	base.TimeMS = userResult.CPUTime.Milliseconds()
	base.MemoryKB = userResult.MaxMemoryKB
	base.WallTimeMS = maxDuration(userResult.Elapsed, judgeResult.Elapsed).Milliseconds()
	base.OutputBytes = outputCapture.bytes
	base.ExitCode = normalizeExitCode(userResult.ExitCode)
	base.OutputTruncated = false
	base.FeedTruncated = false
	finish := func() judge.CaseResult {
		// The interactor writes the complete result to argv[2]. A separate
		// checker may validate this file after a successful protocol exchange.
		// It never compares a preview or the bounded transcript.
		if base.Verdict != judge.VerdictAccepted || len(plans) == 0 || plans[0] == nil {
			return base
		}
		plan := plans[0]
		executable := plan.executable
		if executable != "" {
			executable = filepath.Join(caseDir, "checker-program")
			if err := copyBinary(plan.executable, executable); err != nil {
				base.Verdict, base.Message = judge.VerdictSystemError, "prepare checker program failed"
				return base
			}
		}
		outcome := (checker.Evaluator{Config: plan.config, Runner: request.Runner}).Check(ctx, checker.FileRequest{
			InputPath: input, AnswerPath: answer, ActualPath: interactorArgs[1], WorkDir: caseDir,
			CPU: lease.CPU, HasCPU: true, PrivateDir: caseDir, ExecutablePath: executable, Limits: effective,
		})
		base.CheckerMessage = outcome.Message
		if outcome.Fatal {
			base.Verdict, base.Message = judge.VerdictSystemError, outcome.Message
			base.Score = 0
		} else if !outcome.Accepted {
			base.Verdict = judge.VerdictWrongAnswer
			base.Score = 0
		} else {
			base.Score = clampScore(outcome.Score)
		}
		return base
	}

	// A non-zero submission status is a contestant runtime verdict; otherwise
	// the trusted interactor decides acceptance with testlib exit codes.
	userVerdict, message := classifyExecution(userResult, userStderr)
	if userVerdict != judge.VerdictAccepted {
		base.Verdict, base.Message = userVerdict, message
		return finish()
	}
	switch {
	case judgeResult.SandboxError:
		base.Verdict, base.Message = judge.VerdictSystemError, "interactor sandbox failed"
	case judgeResult.TimedOut:
		base.Verdict, base.Message = judge.VerdictSystemError, "interactor time limit exceeded"
	case judgeResult.ExitCode == checker.ExitOk:
		base.Verdict, base.Score = judge.VerdictAccepted, 100
		base.CheckerMessage = boundedFileMessage(interactorStderr, 4096)
	case checker.IsWrongAnswerExit(judgeResult.ExitCode):
		base.Verdict = judge.VerdictWrongAnswer
		base.CheckerMessage = boundedFileMessage(interactorStderr, 4096)
	default:
		// quitp/_pc finishes carry a points line in the interactor output.
		// 分数范围归一化：默认 [0,1] 比例；题目可配 [0,x]（scoreMax），
		// 或 quitp 第三字段自带 max —— 折算成 [0,100] 的百分比。
		if points, max, found := checker.PointsOutcomeRaw([]byte(boundedFileMessage(interactorStderr, 4096))); found {
			ratio := points / 1
			if max > 0 {
				ratio = points / max
			} else if opts := job.Config.Judge; opts != nil && opts.ScoreMax > 0 {
				ratio = points / opts.ScoreMax
			}
			base.Verdict = judge.VerdictAccepted
			base.Score = clampPercent(ratio * 100)
			base.CheckerMessage = boundedFileMessage(interactorStderr, 4096)
			return finish()
		}
		base.Verdict = judge.VerdictSystemError
		base.Message = fmt.Sprintf("interactor failed (exit %d): %s", judgeResult.ExitCode, boundedFileMessage(interactorStderr, 512))
	}
	return finish()
}

// interactorLimits grant the trusted interactor a fixed generous budget so a
// heavy interaction is never cut short by the submission's limits.
func interactorLimits(job judge.Job, test judge.TestCase) sandbox.Limits {
	limits := caseLimits(job, test)
	wall := limits.Wall()
	if wall < 30*time.Second {
		wall = 30 * time.Second
	}
	cpu := limits.CPU()
	if cpu < 15*time.Second {
		cpu = 15 * time.Second
	}
	memory := limits.Memory()
	if memory < 512<<20 {
		memory = 512 << 20
	}
	return sandbox.Limits{Wall: wall, CPU: cpu, MemoryBytes: memory, OutputBytes: 64 << 20, Processes: 32}
}

// stageBinaryIn stages a trusted binary plus its file arguments. testlib
// interactors open argv[2] for writing, so input/answer are copied into the
// interactor's own (read-write) workspace instead of being shared read-only.
func stageBinaryIn(binary, dir string, fileArgs ...string) (string, []string, error) {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", nil, err
	}
	destination := filepath.Join(dir, "program")
	if err := copyBinary(binary, destination); err != nil {
		return "", nil, err
	}
	args := make([]string, 0, len(fileArgs))
	for i, fileArg := range fileArgs {
		if fileArg == "" {
			args = append(args, "")
			continue
		}
		staged := filepath.Join(dir, fmt.Sprintf("arg%d", i+1))
		if err := copyFileSimple(fileArg, staged); err != nil {
			return "", nil, err
		}
		// testlib opens argument files such as the result file for writing;
		// the sandbox uid must be allowed to do so.
		if err := os.Chmod(staged, 0666); err != nil {
			return "", nil, err
		}
		args = append(args, staged)
	}
	return destination, args, nil
}

type pipeEnd struct {
	reader *os.File
	writer *os.File
}

func makePipePair() (*pipeEnd, *pipeEnd, func(), error) {
	userToJudgeReader, userToJudgeWriter, err := os.Pipe()
	if err != nil {
		return nil, nil, func() {}, err
	}
	judgeToUserReader, judgeToUserWriter, err := os.Pipe()
	if err != nil {
		_ = userToJudgeReader.Close()
		_ = userToJudgeWriter.Close()
		return nil, nil, func() {}, err
	}
	first := &pipeEnd{reader: userToJudgeReader, writer: userToJudgeWriter}
	second := &pipeEnd{reader: judgeToUserReader, writer: judgeToUserWriter}
	close := func() {
		_ = first.reader.Close()
		_ = first.writer.Close()
		_ = second.reader.Close()
		_ = second.writer.Close()
	}
	return first, second, close, nil
}

func stageProgramIn(build *compiler.FileBuild, dir string) (string, []string, error) {
	return stageProgram(build, dir)
}

func processResult(results []sandbox.ProcessResult, name string) sandbox.Result {
	for _, item := range results {
		if item.Name == name {
			return item.Result
		}
	}
	return sandbox.Result{SandboxError: true, Err: context.Canceled}
}

func maxDuration(a, b time.Duration) time.Duration {
	if a >= b {
		return a
	}
	return b
}

func maxI64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
