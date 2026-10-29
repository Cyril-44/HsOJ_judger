package executor

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/cyril/HsOJ_judger/internal/checker"
	"github.com/cyril/HsOJ_judger/internal/compiler"
	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/safefile"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
)

// CommunicationExecutor uses one live interactor. Two-process modes run A
// to completion before starting B; single_source uses the ordinary interactive path.
type CommunicationExecutor struct{}

func (CommunicationExecutor) Kind() string { return judge.ProblemCommunication }

func (CommunicationExecutor) Execute(ctx context.Context, request Request) judge.JobResult {
	start := time.Now()
	job := request.Job
	if request.GroupRunner == nil || request.Runner == nil {
		return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, "communication sandbox is not configured"), start, time.Now())
	}
	if job.Config.Communication.Mode == judge.CommunicationSingleSource && job.Config.Communication.Harness == nil {
		return (InteractiveExecutor{}).Execute(ctx, request)
	}
	interactorEntry, err := request.Files.Entry(job.Config.Interactor.FileID, judge.FileInteractor)
	if err != nil {
		return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, "interactor file is missing"), start, time.Now())
	}
	interactorBuild, interactorOutcome := compileTestlibProgram(ctx, request, request.Files, interactorEntry, request.WorkRoot, "interactor")
	if interactorBuild == nil {
		if interactorOutcome.Failure == compiler.FailureCompileError {
			return interactorCompileTerminal(job, interactorOutcome.Message, start)
		}
		return trustedCompileTerminal(job, start)
	}
	defer interactorBuild.Cleanup()

	definition, ok := languageDefinition(request, job.Language)
	if !ok {
		return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, "language is not configured"), start, time.Now())
	}

	stages := map[string]programFactory{}
	switch job.Config.Communication.Mode {
	case judge.CommunicationSingleSource:
		binary, err := buildSingleSourceProgram(ctx, request, definition)
		if err != nil {
			if failure, ok := err.(*linkCompileError); ok {
				return compileTerminal(job, failure.outcome, start)
			}
			return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, "harness preparation failed"), start, time.Now())
		}
		defer os.RemoveAll(filepath.Dir(binary))
		stages[judge.RoleMain], stages[judge.RolePartner] = linkedProgramFactory(binary), linkedProgramFactory(binary)
	case judge.CommunicationDualSource, judge.CommunicationSharedSource:
		roles := []string{judge.RoleMain}
		if job.Config.Communication.Mode == judge.CommunicationDualSource {
			roles = append(roles, judge.RolePartner)
		}
		for _, role := range roles {
			unit, err := assembleUnit(ctx, request.Files, job, role, definition.Extension)
			if err != nil {
				return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, fetchFailure(err)), start, time.Now())
			}
			build, outcome := compileAssembled(ctx, request, job.Language, definition, unit, "communication-"+role)
			if build == nil {
				return compileTerminal(job, outcome, start)
			}
			defer build.Cleanup()
			stages[role] = func(dir string) (string, []string, error) { return stageProgramIn(build, dir) }
		}
		if job.Config.Communication.Mode == judge.CommunicationSharedSource {
			stages[judge.RolePartner] = stages[judge.RoleMain]
		}
	default:
		return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, "unsupported communication mode"), start, time.Now())
	}
	request.report(judge.ProgressCompiled, -1, nil)
	results := runCases(ctx, request, func(ctx context.Context, index int) judge.CaseResult {
		if job.Config.Communication.Mode == judge.CommunicationSingleSource {
			return runInteractiveCase(ctx, request, index, stages[judge.RoleMain], interactorBuild.Executable)
		}
		return runCommunicationCase(ctx, request, index, stages, interactorBuild.Executable)
	})
	return terminalResult(job, overallVerdict(results), results, start, time.Now())
}

// buildSingleSourceProgram links harness.cpp with the assembled submission
// unit into one contestant program.
func buildSingleSourceProgram(ctx context.Context, request Request, definition compiler.Language) (string, error) {
	job := request.Job
	unit, err := assembleUnit(ctx, request.Files, job, judge.RoleMain, definition.Extension)
	if err != nil {
		return "", err
	}
	harness, err := request.Files.Entry(job.Config.Communication.Harness.FileID, judge.FileHarness)
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(request.WorkRoot, "linked-")
	if err != nil {
		return "", err
	}
	binary := filepath.Join(dir, "program")
	if err := linkSingleSourceProgram(ctx, request, request.Files, job, unit, harness, binary); err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	return binary, nil
}

type linkCompileError struct{ outcome compiler.FileResult }

func (e *linkCompileError) Error() string { return e.outcome.Message }

func linkedProgramFactory(binary string) programFactory {
	return func(dir string) (string, []string, error) {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return "", nil, err
		}
		destination := filepath.Join(dir, "program")
		if err := copyBinary(binary, destination); err != nil {
			return "", nil, err
		}
		return destination, nil, nil
	}
}

// A uses the interactor's stdin/stdout. argv[4] and argv[5] are B's
// stdout-reader and stdin-writer FIFO paths. The same interactor stays alive.
func runCommunicationCase(ctx context.Context, request Request, index int, stages map[string]programFactory, interactorPath string) judge.CaseResult {
	job, test := request.Job, request.Job.Tests[index]
	base := caseResult(job, index, test, judge.VerdictSystemError, 0)
	dir, err := os.MkdirTemp(request.WorkRoot, "communication-case-")
	if err != nil {
		base.Message = "create communication workspace failed"
		return base
	}
	defer os.RemoveAll(dir)
	input, answer := filepath.Join(dir, "input"), filepath.Join(dir, "answer")
	if err := stageCaseFile(ctx, request, test.Input, judge.FileInput, input, "input"); err != nil {
		return fetchCaseFailure(base, err)
	}
	if err := stageCaseFile(ctx, request, test.Answer, judge.FileAnswer, answer, "answer"); err != nil {
		return fetchCaseFailure(base, err)
	}
	interactorDir := filepath.Join(dir, "interactor")
	output := filepath.Join(dir, "judging-output")
	if err := os.WriteFile(output, nil, 0600); err != nil {
		base.Message = "prepare interactor output failed"
		return base
	}
	program, args, err := stageBinaryIn(interactorPath, interactorDir, input, output, answer)
	if err != nil {
		base.Message = "prepare interactor failed"
		return base
	}
	pipesDir := filepath.Join(dir, "pipes")
	if err := os.Mkdir(pipesDir, 0711); err != nil {
		base.Message = "create communication pipes failed"
		return base
	}
	bInput, bInputAnchor, err := communicationFIFO(filepath.Join(pipesDir, "b.stdin"))
	if err != nil {
		base.Message = "create B input pipe failed"
		return base
	}
	defer bInput.Close()
	defer bInputAnchor.Close()
	bOutputAnchor, bOutput, err := communicationFIFO(filepath.Join(pipesDir, "b.stdout"))
	if err != nil {
		base.Message = "create B output pipe failed"
		return base
	}
	defer bOutputAnchor.Close()
	defer bOutput.Close()
	aToJudge, judgeToA, closeA, err := makePipePair()
	if err != nil {
		base.Message = "create A pipes failed"
		return base
	}
	defer closeA()
	captureA, captureB := newStreamCapture(aToJudge.writer, true), newStreamCapture(bOutput, true)
	args = append(args, filepath.Join(pipesDir, "b.stdout"), filepath.Join(pipesDir, "b.stdin"))
	lease, err := leaseCPU(ctx, request)
	if err != nil {
		base.Message = "cpu allocation failed"
		return base
	}
	defer lease.Release()
	effective := caseLimits(job, test)
	limits := sandbox.Limits{Wall: effective.Wall(), CPU: effective.CPU(), MemoryBytes: effective.Memory(), OutputBytes: effective.Output(), Processes: effective.ProcessCount()}
	specs := make([]sandbox.ProcessSpec, 0, 3)
	for _, role := range []string{judge.RoleMain, judge.RolePartner} {
		userDir := filepath.Join(dir, role)
		if err := os.MkdirAll(userDir, 0755); err != nil {
			base.Message = "create participant workspace failed"
			return base
		}
		executable, arguments, err := stages[role](userDir)
		if err != nil {
			base.Message = "prepare participant failed"
			return base
		}
		spec := sandbox.ProcessSpec{Name: role, Stdin: judgeToA.reader, Stdout: captureA.writer(), Command: sandbox.Command{
			Program: executable, Args: arguments, Dir: userDir, Limits: limits,
			StderrPath: filepath.Join(dir, role+".stderr"), Stdin: []byte{}, CPU: lease.CPU, HasCPU: true,
			Mounts: []sandbox.Mount{{Host: userDir, Container: userDir, ReadOnly: true}},
		}}
		if role == judge.RolePartner {
			spec.StartAfter, spec.Stdin, spec.Stdout = judge.RoleMain, bInput, captureB.writer()
		}
		specs = append(specs, spec)
	}
	var closeAnchors sync.Once
	specs = append(specs, sandbox.ProcessSpec{Name: "interactor", Stdin: aToJudge.reader, Stdout: judgeToA.writer,
		OnExit: func() { closeAnchors.Do(func() { bInputAnchor.Close(); bOutputAnchor.Close() }) },
		Command: sandbox.Command{Program: program, Args: args, Dir: interactorDir, Limits: interactorLimits(job, test),
			StderrPath: filepath.Join(dir, "interactor.stderr"), Stdin: []byte{}, CPU: lease.CPU, HasCPU: true,
			Mounts: []sandbox.Mount{{Host: pipesDir, Container: pipesDir, ReadOnly: true}, {Host: interactorDir, Container: interactorDir, ReadOnly: true}},
		},
	})
	// Each participant gets its own deadline at launch. The interactor's budget
	// covers both phases; waiting for A never consumes B's execution budget.
	specs[2].Command.Limits.Wall = maxDuration(specs[2].Command.Limits.Wall, 2*effective.Wall())
	results := request.GroupRunner.RunGroup(ctx, specs)
	a, b, controller := processResult(results, judge.RoleMain), processResult(results, judge.RolePartner), processResult(results, "interactor")
	aTime, bTime := a.CPUTime.Milliseconds(), b.CPUTime.Milliseconds()
	base.StageATimeMS, base.StageBTimeMS = &aTime, &bTime
	base.TimeMS, base.WallTimeMS = aTime+bTime, a.Elapsed.Milliseconds()+b.Elapsed.Milliseconds()
	base.MemoryKB = maxI64(a.MaxMemoryKB, b.MaxMemoryKB)
	base.StageAOutput, base.StageAOutputTruncated = captureA.text()
	base.Output, base.OutputTruncated = captureB.text()
	base.OutputBytes = captureA.bytes + captureB.bytes
	base.Stderr = boundedStageText(stageStderr("A", boundedFileMessage(specs[0].Command.StderrPath, 4096)) + stageStderr("B", boundedFileMessage(specs[1].Command.StderrPath, 4096)))
	if base.TimeMS > effective.CPU().Milliseconds() {
		base.Verdict, base.Message = judge.VerdictTimeLimit, "combined A/B time limit exceeded"
		return base
	}
	if !controller.SandboxError && !controller.TimedOut && checker.IsWrongAnswerExit(controller.ExitCode) &&
		!a.TimedOut && !a.MemoryLimit && !a.OutputLimit && !b.TimedOut && !b.MemoryLimit && !b.OutputLimit {
		base.Verdict, base.CheckerMessage = judge.VerdictWrongAnswer, boundedFileMessage(specs[2].Command.StderrPath, 4096)
		return base
	}
	for i, user := range []sandbox.Result{a, b} {
		verdict, message := classifyExecution(user, specs[i].Command.StderrPath)
		if verdict != judge.VerdictAccepted {
			base.Verdict, base.Message, base.ExitCode = verdict, message, normalizeExitCode(user.ExitCode)
			return base
		}
	}
	diagnostic := boundedFileMessage(specs[2].Command.StderrPath, 4096)
	switch {
	case controller.SandboxError:
		base.Message = "interactor sandbox failed"
	case controller.TimedOut:
		base.Message = "interactor time limit exceeded"
	case controller.ExitCode == checker.ExitOk:
		base.Verdict, base.Score, base.CheckerMessage = judge.VerdictAccepted, 100, diagnostic
	case checker.IsWrongAnswerExit(controller.ExitCode):
		base.Verdict, base.CheckerMessage = judge.VerdictWrongAnswer, diagnostic
	default:
		if points, maximum, ok := checker.PointsOutcomeRaw([]byte(diagnostic)); ok {
			if maximum <= 0 {
				maximum = scoreMaximum(job)
			}
			base.Verdict, base.Score, base.CheckerMessage = judge.VerdictAccepted, clampPercent(points/maximum*100), diagnostic
		} else {
			base.Message = fmt.Sprintf("interactor failed (exit %d): %s", controller.ExitCode, diagnostic)
		}
	}
	return base
}

// Open both ends before any process starts so the interactor can open B's
// streams in either order. Anchors close when the interactor exits, delivering EOF.
func communicationFIFO(path string) (*os.File, *os.File, error) {
	if err := syscall.Mkfifo(path, 0666); err != nil {
		return nil, nil, err
	}
	if err := os.Chmod(path, 0666); err != nil {
		return nil, nil, err
	}
	readFD, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	reader := os.NewFile(uintptr(readFD), path)
	writeFD, err := syscall.Open(path, syscall.O_WRONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		reader.Close()
		return nil, nil, err
	}
	writer := os.NewFile(uintptr(writeFD), path)
	for _, fd := range []int{readFD, writeFD} {
		if err := syscall.SetNonblock(fd, false); err != nil {
			reader.Close()
			writer.Close()
			return nil, nil, err
		}
	}
	return reader, writer, nil
}
func boundedStageText(text string) string {
	if len(text) > 4096 {
		return trimPartialRune(text[:4000]) + "\n[truncated]"
	}
	return text
}
func stageStderr(stage, text string) string {
	if text == "" {
		return ""
	}
	return boundedStageText("[" + stage + "]\n" + text + "\n")
}

// scoreMaximum returns the configured quitp upper bound (default 1 = the
// interactor reports a [0,1] ratio directly).
func scoreMaximum(job judge.Job) float64 {
	if opts := job.Config.Judge; opts != nil && opts.ScoreMax > 0 {
		return opts.ScoreMax
	}
	return 1
}

func clampPercent(v float64) int {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return int(v + 0.5)
}

func readAll(path string) []byte {
	data, _ := safefile.ReadLimit(path, judge.MaxCheckerBytes)
	return data
}
