package executor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/cyril/HsOJ_judger/internal/checker"
	"github.com/cyril/HsOJ_judger/internal/compiler"
	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/object"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
	"github.com/cyril/HsOJ_judger/internal/scheduler"
)

type TraditionalExecutor struct{}

func (TraditionalExecutor) Kind() string { return judge.ProblemTraditional }

func (TraditionalExecutor) Execute(ctx context.Context, request Request) judge.JobResult {
	start := time.Now()
	job := request.Job
	if request.Runner == nil || request.Compiler.Runner == nil {
		return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, "sandbox is not configured"), start, time.Now())
	}
	definition, ok := languageDefinition(request, job.Language)
	if !ok {
		return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, "language is not configured"), start, time.Now())
	}

	build, outcome := compileSubmission(ctx, request, definition)
	if build == nil {
		return compileTerminal(job, outcome, start)
	}
	defer build.Cleanup()

	results := runTraditionalCases(ctx, request, build)
	return terminalResult(job, overallVerdict(results), results, start, time.Now())
}

func runTraditionalCases(ctx context.Context, request Request, build *compiler.FileBuild) []judge.CaseResult {
	job := request.Job
	results := make([]judge.CaseResult, len(job.Tests))
	processed := make([]bool, len(job.Tests))
	queued := make([]bool, len(job.Tests))
	ready := make(chan int)
	type delivery struct {
		index  int
		result judge.CaseResult
	}
	deliveries := make(chan delivery)
	workers := request.MaxConcurrent
	if workers <= 0 {
		workers = 1
	}
	if workers > len(job.Tests) {
		workers = len(job.Tests)
	}
	groupCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var workerGroup sync.WaitGroup
	for worker := 0; worker < workers; worker++ {
		workerGroup.Add(1)
		go func() {
			defer workerGroup.Done()
			for index := range ready {
				deliveries <- delivery{index: index, result: runTraditionalCase(groupCtx, request, index, build)}
			}
		}()
	}
	go func() {
		workerGroup.Wait()
		close(deliveries)
	}()

	active, complete, fatal := 0, 0, false
schedule:
	for complete < len(job.Tests) {
		for i := range job.Tests {
			if processed[i] || queued[i] {
				continue
			}
			dependenciesComplete, accepted := dependencyState(job, results, i)
			if !dependenciesComplete {
				continue
			}
			if !accepted {
				results[i] = caseResult(job, i, job.Tests[i], judge.VerdictSkippedDependency, 0)
				results[i].Message = "dependency was not accepted"
				processed[i], complete = true, complete+1
				continue
			}
			if active < workers {
				queued[i], active = true, active+1
				ready <- i
			}
		}
		if active == 0 {
			// Every remaining case must wait on a cycle; protocol validation
			// forbids cycles, so this is a defensive terminal state.
			for i := range job.Tests {
				if !processed[i] {
					results[i] = caseResult(job, i, job.Tests[i], judge.VerdictSystemError, 0)
					results[i].Message = "case dependency could not be scheduled"
				}
			}
			break
		}
		item := <-deliveries
		results[item.index], processed[item.index] = item.result, true
		active, complete = active-1, complete+1
		if item.result.Verdict == judge.VerdictSystemError {
			fatal = true
			for i := range job.Tests {
				if !processed[i] {
					results[i] = caseResult(job, i, job.Tests[i], judge.VerdictSystemError, 0)
					results[i].Message = "not run after system error"
					processed[i] = true
					complete++
				}
			}
			break schedule
		}
	}
	cancel()
	close(ready)
	for range deliveries {
	}
	_ = fatal
	return results
}

func compileSubmission(ctx context.Context, request Request, definition compiler.Language) (*compiler.FileBuild, compiler.FileResult) {
	return compileObject(ctx, request, request.Job.Source, request.Job.Language, definition, "objects")
}

func compileObject(ctx context.Context, request Request, ref judge.ObjectRef, language string, definition compiler.Language, name string) (*compiler.FileBuild, compiler.FileResult) {
	dir := filepath.Join(request.WorkRoot, name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, compiler.FileResult{Failure: compiler.FailureSandbox, Message: "create object workspace failed"}
	}
	extension := definition.Extension
	if extension == "" {
		extension = ".txt"
	}
	source := filepath.Join(dir, "submission"+extension)
	if err := loadObject(request, ref, source); err != nil {
		return nil, objectFailureResult(err)
	}
	result := request.Compiler.Compile(ctx, compiler.FileRequest{
		Language: language, Definition: definition, SourcePath: source,
		SourceSHA: ref.SHA256, WorkDir: request.WorkRoot, Limits: request.Job.Limits,
	})
	if result.Failure != compiler.FailureNone {
		return nil, result
	}
	return result.Build, result
}

func objectFailureResult(err error) compiler.FileResult {
	switch {
	case errors.Is(err, object.ErrPath):
		return compiler.FileResult{Failure: compiler.FailureSandbox, Message: "unsafe object reference"}
	case errors.Is(err, object.ErrChecksum):
		return compiler.FileResult{Failure: compiler.FailureSandbox, Message: "object checksum mismatch"}
	default:
		return compiler.FileResult{Failure: compiler.FailureSandbox, Message: "object transfer failed"}
	}
}

func runTraditionalCase(ctx context.Context, request Request, index int, build *compiler.FileBuild) judge.CaseResult {
	job := request.Job
	test := job.Tests[index]
	base := caseResult(job, index, test, judge.VerdictRuntimeError, 0)
	caseDir, err := os.MkdirTemp(request.WorkRoot, "case-")
	if err != nil {
		base.Verdict, base.Message = judge.VerdictSystemError, "create case workspace failed"
		return base
	}
	defer os.RemoveAll(caseDir)
	privateDir, err := os.MkdirTemp(request.WorkRoot, "private-")
	if err != nil {
		base.Verdict, base.Message = judge.VerdictSystemError, "create private case workspace failed"
		return base
	}
	defer os.RemoveAll(privateDir)

	input := filepath.Join(privateDir, "input")
	expected := filepath.Join(privateDir, "expected")
	runDir := filepath.Join(caseDir, "run")
	if err := os.MkdirAll(runDir, 0700); err != nil {
		base.Verdict, base.Message = judge.VerdictSystemError, "create run workspace failed"
		return base
	}
	actual := filepath.Join(runDir, "actual")
	stderrPath := filepath.Join(runDir, "stderr")
	if err := loadObject(request, *test.Input, input); err != nil {
		return objectCaseFailure(base, err)
	}
	if err := loadObject(request, *test.ExpectedOutput, expected); err != nil {
		return objectCaseFailure(base, err)
	}
	program, args, err := stageProgram(build, caseDir)
	if err != nil {
		base.Verdict, base.Message = judge.VerdictSystemError, "prepare program failed"
		return base
	}

	lease, err := leaseCPU(ctx, request)
	if err != nil {
		base.Verdict, base.Message = judge.VerdictSystemError, "cpu allocation failed"
		return base
	}
	defer lease.Release()
	command := sandbox.Command{
		Program: program, Args: args, Dir: runDir,
		Limits: sandbox.Limits{
			Wall: job.Limits.Wall(), CPU: job.Limits.CPU(), MemoryBytes: job.Limits.Memory(),
			OutputBytes: job.Limits.Output(), Processes: job.Limits.ProcessCount(),
		},
		StdinPath: input, StdoutPath: actual, StderrPath: stderrPath, CPU: lease.CPU, HasCPU: true,
		Mounts: []sandbox.Mount{{Host: filepath.Join(caseDir, "program"), Container: filepath.Join(caseDir, "program"), ReadOnly: true}},
	}
	result := request.Runner.Run(ctx, command)
	base.TimeMS = milliseconds(result.Elapsed)
	base.MemoryKB = result.MaxMemoryKB
	base.OutputBytes = fileSize(actual)
	base.ExitCode = normalizeExitCode(result.ExitCode)
	base.Stderr = boundedFileMessage(stderrPath, 4096)
	var outputTruncated bool
	base.Output, outputTruncated = artifactText(actual, judge.MaxArtifactBytes)
	finish := func() judge.CaseResult {
		if outputTruncated {
			base.Message = noteArtifactTruncation(base.Message, "output")
		}
		return base
	}
	verdict, message := classifyExecution(result, stderrPath)
	base.Verdict, base.Message = verdict, message
	if verdict != judge.VerdictAccepted {
		return finish()
	}

	cfg, err := checkerConfig(job, test)
	if err != nil {
		base.Verdict, base.Message = judge.VerdictSystemError, "invalid checker configuration"
		return finish()
	}
	outcome := (checker.Evaluator{
		Config: cfg, Runner: request.Runner, Loader: request.Loader, Transfer: job.Transfer,
	}).Check(ctx, checker.FileRequest{
		InputPath: input, ExpectedPath: expected, ActualPath: actual, WorkDir: caseDir, Limits: job.Limits,
		PrivateDir: privateDir,
	})
	if outcome.Fatal {
		base.Verdict, base.Message = judge.VerdictSystemError, outcome.Message
		base.CheckerMessage = outcome.Message
		return finish()
	}
	if !outcome.Accepted {
		base.Verdict, base.Message = judge.VerdictWrongAnswer, outcome.Message
		base.CheckerMessage = outcome.Message
		return finish()
	}
	base.Score = clampScore(outcome.Score)
	base.CheckerMessage = outcome.Message
	return finish()
}

func stageProgram(build *compiler.FileBuild, caseDir string) (string, []string, error) {
	programDir := filepath.Join(caseDir, "program")
	// The staged tree can sit inside a sandbox-mounted workspace, where every
	// path component must stay traversable by the unprivileged sandbox uid.
	if err := os.MkdirAll(programDir, 0755); err != nil {
		return "", nil, err
	}
	if build.Executable != "" {
		destination := filepath.Join(programDir, "program")
		if err := copyFile(build.Executable, destination, 0755); err != nil {
			return "", nil, err
		}
		return destination, nil, nil
	}
	if len(build.Run) == 0 {
		return "", nil, errors.New("empty run command")
	}
	program := build.Run[0]
	args := make([]string, len(build.Run)-1)
	source := filepath.Join(programDir, "submission")
	for i, arg := range build.Run[1:] {
		if arg == build.SourcePath {
			if err := copyFile(build.SourcePath, source, 0644); err != nil {
				return "", nil, err
			}
			arg = source
		}
		args[i] = arg
	}
	return program, args, nil
}

func leaseCPU(ctx context.Context, request Request) (*scheduler.Lease, error) {
	if request.Allocator == nil {
		return nil, errors.New("cpu allocator is not configured")
	}
	lease, err := request.Allocator.Lease(ctx)
	if err != nil {
		return nil, err
	}
	return lease, nil
}

func classifyExecution(result sandbox.Result, stderrPath string) (judge.Verdict, string) {
	switch {
	case result.SandboxError:
		return judge.VerdictSystemError, "sandbox failed"
	case result.TimedOut:
		return judge.VerdictTimeLimit, "time limit exceeded"
	case result.MemoryLimit:
		return judge.VerdictMemoryLimit, "memory limit exceeded"
	case result.OutputLimit:
		return judge.VerdictOutputLimit, "output limit exceeded"
	case result.ExitCode != 0 || result.Err != nil:
		message := boundedFileMessage(stderrPath, 4096)
		if message == "" {
			message = "runtime error"
		}
		return judge.VerdictRuntimeError, message
	default:
		return judge.VerdictAccepted, ""
	}
}

func objectCaseFailure(base judge.CaseResult, err error) judge.CaseResult {
	if errors.Is(err, object.ErrPath) {
		base.Verdict, base.Message = judge.VerdictSystemError, "unsafe object reference"
		return base
	}
	if errors.Is(err, object.ErrChecksum) {
		base.Verdict, base.Message = judge.VerdictSystemError, "object checksum mismatch"
		return base
	}
	base.Verdict, base.Message = judge.VerdictSystemError, "object transfer failed"
	return base
}

func dependencyFailed(job judge.Job, results []judge.CaseResult, index int) bool {
	complete, accepted := dependencyState(job, results, index)
	return complete && !accepted
}

func dependencyState(job judge.Job, results []judge.CaseResult, index int) (bool, bool) {
	complete, accepted := true, true
	for _, dependency := range job.Tests[index].DependsOn {
		for i, prior := range job.Tests {
			if prior.CaseID != dependency {
				continue
			}
			if results[i].Verdict == judge.Verdict("") {
				complete = false
			} else if results[i].Verdict != judge.VerdictAccepted {
				accepted = false
			}
		}
	}
	return complete, accepted
}

func markRemainingAfterFatal(job judge.Job, results []judge.CaseResult, failed int) {
	for i := range results {
		if i != failed && results[i].Verdict == judge.Verdict("") {
			results[i] = caseResult(job, i, job.Tests[i], judge.VerdictSystemError, 0)
			results[i].Message = "not run after system error"
		}
	}
}

func overallVerdict(results []judge.CaseResult) judge.Verdict {
	for _, result := range results {
		if result.Verdict == judge.VerdictSystemError {
			return judge.VerdictSystemError
		}
	}
	for _, result := range results {
		if result.Verdict != judge.VerdictAccepted {
			return result.Verdict
		}
	}
	return judge.VerdictAccepted
}

func milliseconds(duration time.Duration) int64 {
	if duration < 0 {
		return 0
	}
	return duration.Milliseconds()
}

func normalizeExitCode(code int) int {
	if code < -1 {
		return -1
	}
	if code > 255 {
		return 255
	}
	return code
}

func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}
