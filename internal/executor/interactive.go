package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/cyril/HsOJ_judger/internal/compiler"
	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
)

type InteractiveExecutor struct{}

func (InteractiveExecutor) Kind() string { return judge.ProblemInteractive }

func (InteractiveExecutor) Execute(ctx context.Context, request Request) judge.JobResult {
	start := time.Now()
	job := request.Job
	var cfg judge.InteractiveConfig
	if err := json.Unmarshal(job.ExecutorConfig, &cfg); err != nil {
		return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, "invalid interactive configuration"), start, time.Now())
	}
	if request.GroupRunner == nil || request.Compiler.Runner == nil {
		return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, "interactive sandbox is not configured"), start, time.Now())
	}
	userDef, ok := languageDefinition(request, job.Language)
	if !ok {
		return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, "submission language is not configured"), start, time.Now())
	}
	interactorDef, ok := languageDefinition(request, cfg.Language)
	if !ok {
		return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, "interactor language is not configured"), start, time.Now())
	}
	userBuild, outcome := compileObject(ctx, request, job.Source, job.Language, userDef, "interactive-user")
	if userBuild == nil {
		return compileTerminal(job, outcome, start)
	}
	defer userBuild.Cleanup()
	interactorBuild, _ := compileObject(ctx, request, cfg.Interactor, cfg.Language, interactorDef, "interactive-judge")
	if interactorBuild == nil {
		_ = userBuild.Cleanup()
		return trustedCompileTerminal(job, start)
	}
	defer interactorBuild.Cleanup()

	results := make([]judge.CaseResult, len(job.Tests))
	for _, i := range executionOrder(job.Tests) {
		if dependencyFailed(job, results, i) {
			results[i] = caseResult(job, i, job.Tests[i], judge.VerdictSkippedDependency, 0)
			results[i].Message = "dependency was not accepted"
			continue
		}
		results[i] = runInteractiveCase(ctx, request, cfg, i, userBuild, interactorBuild)
		if results[i].Verdict == judge.VerdictSystemError {
			markRemainingAfterFatal(job, results, i)
			break
		}
	}
	return terminalResult(job, overallVerdict(results), results, start, time.Now())
}

func trustedCompileTerminal(job judge.Job, start time.Time) judge.JobResult {
	return terminalResult(job, judge.VerdictSystemError,
		allCases(job, judge.VerdictSystemError, "interactor preparation failed"), start, time.Now())
}

func languageDefinition(request Request, language string) (compiler.Language, bool) {
	if request.Compiler.Languages != nil {
		def, ok := request.Compiler.Languages[language]
		return def, ok
	}
	def, ok := compiler.DefaultLanguages[language]
	return def, ok
}

func compileTerminal(job judge.Job, outcome compiler.FileResult, start time.Time) judge.JobResult {
	verdict := judge.VerdictCompileError
	if outcome.Failure != compiler.FailureCompileError && outcome.Failure != compiler.FailureTimeLimit &&
		outcome.Failure != compiler.FailureOutputLimit && outcome.Failure != compiler.FailureMemoryLimit {
		verdict = judge.VerdictSystemError
	}
	cases := allCases(job, verdict, "compilation failed")
	if len(outcome.Message) <= 4096 {
		cases[0].Message = outcome.Message
	}
	result := terminalResult(job, verdict, cases, start, time.Now())
	if verdict == judge.VerdictCompileError {
		result.CompileError = outcome.Message
	}
	return result
}

func runInteractiveCase(ctx context.Context, request Request, cfg judge.InteractiveConfig, index int, userBuild, interactorBuild *compiler.FileBuild) judge.CaseResult {
	job := request.Job
	test := job.Tests[index]
	base := caseResult(job, index, test, judge.VerdictSystemError, 0)
	caseDir, err := os.MkdirTemp(request.WorkRoot, "interactive-case-")
	if err != nil {
		base.Message = "create case workspace failed"
		return base
	}
	defer os.RemoveAll(caseDir)

	input := filepath.Join(caseDir, "input")
	expected := filepath.Join(caseDir, "expected")
	if err := os.WriteFile(input, []byte{}, 0644); err != nil {
		base.Message = "prepare case input failed"
		return base
	}
	if err := os.WriteFile(expected, []byte{}, 0644); err != nil {
		base.Message = "prepare case expected output failed"
		return base
	}
	if test.Input != nil {
		if err := loadObject(request, *test.Input, input); err != nil {
			return objectCaseFailure(base, err)
		}
	}
	if test.ExpectedOutput != nil {
		if err := loadObject(request, *test.ExpectedOutput, expected); err != nil {
			return objectCaseFailure(base, err)
		}
	}

	userDir := filepath.Join(caseDir, "user")
	interactorDir := filepath.Join(caseDir, "interactor")
	if err := os.MkdirAll(userDir, 0700); err != nil {
		base.Message = "create process workspace failed"
		return base
	}
	if err := os.MkdirAll(interactorDir, 0700); err != nil {
		base.Message = "create process workspace failed"
		return base
	}
	userProgram, userArgs, err := stageProgramIn(userBuild, userDir)
	if err != nil {
		base.Message = "prepare submission failed"
		return base
	}
	interactorProgram, interactorArgs, err := stageProgramIn(interactorBuild, interactorDir)
	if err != nil {
		base.Message = "prepare interactor failed"
		return base
	}
	interactorArgs = append(interactorArgs, cfg.InteractorArgs...)
	if cfg.InputTo == "interactor" {
		interactorArgs = append(interactorArgs, input, expected)
	}
	userArgs = append(userArgs, cfg.UserArgs...)

	userToJudge, judgeToUser, closePipes, err := makePipePair()
	if err != nil {
		base.Message = "create interactive pipes failed"
		return base
	}
	defer closePipes()
	started := make(chan struct{})
	var startOnce sync.Once
	signalStart := func() { startOnce.Do(func() { close(started) }) }
	inputBytes, _ := os.ReadFile(input)
	userStdin := io.MultiReader(bytes.NewReader(inputBytes), &startReader{reader: judgeToUser.reader, start: signalStart})
	if cfg.InputTo == "interactor" {
		userStdin = &startReader{reader: judgeToUser.reader, start: signalStart}
	}
	if cfg.InputTo == "none" {
		userStdin = bytes.NewReader(nil)
	}

	userStdout := filepath.Join(caseDir, "user.stdout")
	userStderr := filepath.Join(caseDir, "user.stderr")
	judgeStderr := filepath.Join(caseDir, "interactor.stderr")
	feedPath := filepath.Join(caseDir, "feed")
	userStdoutFile, err := os.OpenFile(userStdout, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		base.Verdict, base.Message = judge.VerdictSystemError, "prepare output capture failed"
		return base
	}
	defer userStdoutFile.Close()
	feedFile, err := os.OpenFile(feedPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		base.Verdict, base.Message = judge.VerdictSystemError, "prepare feed capture failed"
		return base
	}
	defer feedFile.Close()
	lease, err := leaseCPU(ctx, request)
	if err != nil {
		base.Verdict, base.Message = judge.VerdictSystemError, "cpu allocation failed"
		return base
	}
	defer lease.Release()
	limits := sandbox.Limits{
		Wall: job.Limits.Wall(), CPU: job.Limits.CPU(), MemoryBytes: job.Limits.Memory(),
		OutputBytes: job.Limits.Output(), Processes: job.Limits.ProcessCount(),
	}
	specs := []sandbox.ProcessSpec{
		{
			Name: "user", Stdin: userStdin,
			Stdout: &startWriter{writer: &teeWriter{pipe: userToJudge.writer, capture: userStdoutFile}, start: signalStart},
			Command: sandbox.Command{
				Program: userProgram, Args: userArgs, Dir: userDir, Limits: limits,
				StderrPath: userStderr, Stdin: []byte{}, CPU: lease.CPU, HasCPU: true,
				Mounts: []sandbox.Mount{{Host: userDir, Container: userDir, ReadOnly: true}},
			},
		},
		{
			Name: "interactor", Stdin: userToJudge.reader,
			Stdout: &startWriter{writer: &teeWriter{pipe: judgeToUser.writer, capture: feedFile}, start: signalStart},
			Command: sandbox.Command{
				Program: interactorProgram, Args: interactorArgs, Dir: interactorDir, Limits: limits,
				StderrPath: judgeStderr, Stdin: []byte{}, CPU: lease.CPU, HasCPU: true,
				Mounts: []sandbox.Mount{
					{Host: filepath.Dir(interactorProgram), Container: filepath.Dir(interactorProgram), ReadOnly: true},
					{Host: caseDir, Container: caseDir, ReadOnly: true},
				},
			},
		},
	}
	caseCtx, cancel := context.WithTimeout(ctx, job.Limits.Wall())
	defer cancel()
	handshakeCtx, handshakeCancel := context.WithTimeout(ctx, handshakeTimeout(job.Limits.Wall(), cfg.HandshakeTimeoutMs))
	defer handshakeCancel()
	go func() {
		select {
		case <-started:
		case <-handshakeCtx.Done():
			cancel()
		}
	}()
	processResults := request.GroupRunner.RunGroup(caseCtx, specs)
	closePipes()
	userResult, judgeResult := processResult(processResults, "user"), processResult(processResults, "interactor")
	base.TimeMS = maxDurationMS(userResult.Elapsed, judgeResult.Elapsed)
	base.MemoryKB = maxI64(userResult.MaxMemoryKB, judgeResult.MaxMemoryKB)
	base.OutputBytes = fileSize(userStdout)
	base.ExitCode = normalizeExitCode(userResult.ExitCode)
	base.Stderr = boundedFileMessage(userStderr, 4096)
	var outputTruncated, feedTruncated bool
	base.Output, outputTruncated = artifactText(userStdout, judge.MaxArtifactBytes)
	base.Feed, feedTruncated = artifactText(feedPath, judge.MaxArtifactBytes)
	finish := func() judge.CaseResult {
		if outputTruncated {
			base.Message = noteArtifactTruncation(base.Message, "output")
		}
		if feedTruncated {
			base.Message = noteArtifactTruncation(base.Message, "feed")
		}
		return base
	}

	// A non-zero submission status is a contestant runtime verdict; otherwise
	// the trusted interactor decides acceptance. Exit 1 means wrong answer and
	// 42 means accepted, which are the common special-judge conventions.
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
	case judgeResult.ExitCode == 0 || judgeResult.ExitCode == 42:
		base.Verdict, base.Score = judge.VerdictAccepted, 100
	case judgeResult.ExitCode == 1:
		base.Verdict, base.Message = judge.VerdictWrongAnswer, boundedFileMessage(judgeStderr, 4096)
		base.CheckerMessage = boundedFileMessage(judgeStderr, 4096)
	default:
		base.Verdict = judge.VerdictSystemError
		base.Message = "interactor failed"
	}
	return finish()
}

type pipeEnd struct {
	reader *os.File
	writer *os.File
}

type startWriter struct {
	writer io.Writer
	start  func()
}

func (w *startWriter) Write(p []byte) (int, error) {
	n, err := w.writer.Write(p)
	if n > 0 {
		w.start()
	}
	return n, err
}

// Close lets the group runner propagate end-of-stream: when the wrapped pipe
// closes, the peer reading it sees EOF instead of blocking forever.
func (w *startWriter) Close() error {
	if closer, ok := w.writer.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

type startReader struct {
	reader io.Reader
	start  func()
}

func (r *startReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if n > 0 {
		r.start()
	}
	return n, err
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
	saved := build.WorkDir
	build.WorkDir = dir
	defer func() { build.WorkDir = saved }()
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

func maxDurationMS(a, b time.Duration) int64 {
	if a >= b {
		return a.Milliseconds()
	}
	return b.Milliseconds()
}

func handshakeTimeout(wall time.Duration, configuredMs int64) time.Duration {
	configured := time.Duration(configuredMs) * time.Millisecond
	if configured <= 0 {
		return wall
	}
	if wall > 0 && wall < configured {
		return wall
	}
	return configured
}

func maxI64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
