package executor

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/cyril/HsOJ_judger/internal/checker"
	"github.com/cyril/HsOJ_judger/internal/compiler"
	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
)

// CommunicationExecutor runs multi-party problems. A trusted testlib
// interactor orchestrates the contestant processes:
//
//   - dual_source: two full contestant programs. Each participant's stdout is
//     forwarded to the interactor's stdin as "<role>\t<line>"; lines the
//     interactor writes as "<role>\t<line>" are routed to that participant's
//     stdin. The interactor receives [input, answer, roles...] as argv.
//   - single_source: harness.cpp and the submission are linked into one
//     program that interacts with the interactor exactly like an interactive
//     submission ([input, answer] argv, plain stdio).
type CommunicationExecutor struct{}

func (CommunicationExecutor) Kind() string { return judge.ProblemCommunication }

func (CommunicationExecutor) Execute(ctx context.Context, request Request) judge.JobResult {
	start := time.Now()
	job := request.Job
	if request.GroupRunner == nil || request.Runner == nil {
		return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, "communication sandbox is not configured"), start, time.Now())
	}
	interactorEntry, err := request.Files.Entry(job.Config.Interactor.FileID, judge.FileInteractor)
	if err != nil {
		return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, "interactor file is missing"), start, time.Now())
	}
	interactorBuild, _ := compileTestlibProgram(ctx, request, request.Files, interactorEntry, request.WorkRoot, "interactor")
	if interactorBuild == nil {
		return trustedCompileTerminal(job, start)
	}
	defer interactorBuild.Cleanup()

	definition, ok := languageDefinition(request, job.Language)
	if !ok {
		return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, "language is not configured"), start, time.Now())
	}

	results := make([]judge.CaseResult, len(job.Tests))
	switch job.Config.Communication.Mode {
	case judge.CommunicationSingleSource:
		binary, err := buildSingleSourceProgram(ctx, request, definition)
		if err != nil {
			reason := "harness preparation failed"
			if err == errLinkFailure {
				reason = "harness link failed"
			}
			return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, reason), start, time.Now())
		}
		for i := range job.Tests {
			results[i] = runInteractiveCase(ctx, request, i, linkedProgramFactory(binary), interactorBuild.Executable)
			if results[i].Verdict == judge.VerdictSystemError {
				markRemainingAfterFatal(job, results, i)
				break
			}
		}
	case judge.CommunicationDualSource:
		builds := map[string]*compiler.FileBuild{}
		for _, role := range []string{judge.RoleMain, judge.RolePartner} {
			unit, err := assembleUnit(ctx, request.Files, job, role, definition.Extension)
			if err != nil {
				return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, fetchFailure(err)), start, time.Now())
			}
			build, outcome := compileAssembled(ctx, request, job.Language, definition, unit, "communication-"+role)
			if build == nil {
				return compileTerminal(job, outcome, start)
			}
			defer build.Cleanup()
			builds[role] = build
		}
		for i := range job.Tests {
			results[i] = runDualSourceCase(ctx, request, i, builds, interactorBuild.Executable)
			if results[i].Verdict == judge.VerdictSystemError {
				markRemainingAfterFatal(job, results, i)
				break
			}
		}
	}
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
		return "", errLinkFailure
	}
	return binary, nil
}

var errLinkFailure = fmt.Errorf("harness link failed")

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

// runDualSourceCase runs both contestants and the muxed interactor for one
// test case.
func runDualSourceCase(ctx context.Context, request Request, index int, builds map[string]*compiler.FileBuild, interactorPath string) judge.CaseResult {
	job := request.Job
	test := job.Tests[index]
	base := caseResult(job, index, test, judge.VerdictSystemError, 0)
	caseDir, err := os.MkdirTemp(request.WorkRoot, "communication-case-")
	if err != nil {
		base.Message = "create case workspace failed"
		return base
	}
	defer os.RemoveAll(caseDir)
	input := filepath.Join(caseDir, "input")
	answer := filepath.Join(caseDir, "answer")
	if err := stageCaseFile(ctx, request, test.Input, judge.FileInput, input, "input"); err != nil {
		return fetchCaseFailure(base, err)
	}
	if err := stageCaseFile(ctx, request, test.Answer, judge.FileAnswer, answer, "answer"); err != nil {
		return fetchCaseFailure(base, err)
	}

	lease, err := leaseCPU(ctx, request)
	if err != nil {
		base.Message = "cpu allocation failed"
		return base
	}
	defer lease.Release()

	roles := []string{judge.RoleMain, judge.RolePartner}
	broker := newMuxBroker(roles)
	interactorInR, interactorInW, err := os.Pipe()
	if err != nil {
		base.Message = "create communication pipe failed"
		return base
	}
	interactorOutR, interactorOutW, err := os.Pipe()
	if err != nil {
		closeAll(interactorInR, interactorInW)
		base.Message = "create communication pipe failed"
		return base
	}
	interactorDir := filepath.Join(caseDir, "interactor")
	interactorStderr := filepath.Join(caseDir, "interactor.stderr")
	interactorProgram, interactorArgs, err := stageBinaryIn(interactorPath, interactorDir, input, answer)
	if err != nil {
		closeAll(interactorInR, interactorInW, interactorOutR, interactorOutW)
		base.Message = "prepare interactor failed"
		return base
	}

	stdoutFiles := make([]string, 0, len(roles))
	stderrFiles := make([]string, 0, len(roles))
	var specs []sandbox.ProcessSpec
	limits := sandbox.Limits{
		Wall: job.Limits.Wall(), CPU: job.Limits.CPU(), MemoryBytes: job.Limits.Memory(),
		OutputBytes: job.Limits.Output(), Processes: job.Limits.ProcessCount(),
	}
	var closers []io.Closer
	for _, role := range roles {
		dir := filepath.Join(caseDir, role)
		if err := os.MkdirAll(dir, 0755); err != nil {
			closeAll(append(closers, interactorInR, interactorInW, interactorOutR, interactorOutW)...)
			base.Message = "create participant workspace failed"
			return base
		}
		program, args, err := stageProgramIn(builds[role], dir)
		if err != nil {
			closeAll(append(closers, interactorInR, interactorInW, interactorOutR, interactorOutW)...)
			base.Message = "prepare participant failed"
			return base
		}
		stdinR, stdinW, err := os.Pipe()
		if err != nil {
			closeAll(append(closers, interactorInR, interactorInW, interactorOutR, interactorOutW)...)
			base.Message = "create communication pipe failed"
			return base
		}
		stdoutR, stdoutW, err := os.Pipe()
		if err != nil {
			closeAll(append(closers, stdinR, stdinW, interactorInR, interactorInW, interactorOutR, interactorOutW)...)
			base.Message = "create communication pipe failed"
			return base
		}
		closers = append(closers, stdinR, stdinW, stdoutR, stdoutW)
		broker.attach(role, stdinW, stdoutR)
		capture := filepath.Join(caseDir, role+".stdout")
		stderrCapture := filepath.Join(caseDir, role+".stderr")
		stdoutFiles = append(stdoutFiles, capture)
		stderrFiles = append(stderrFiles, stderrCapture)
		captureFile, err := os.OpenFile(capture, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
		if err != nil {
			closeAll(closers...)
			base.Message = "prepare output capture failed"
			return base
		}
		closers = append(closers, captureFile)
		specs = append(specs, sandbox.ProcessSpec{
			Name: role, Stdin: stdinR, Stdout: &teeWriter{pipe: stdoutW, capture: captureFile},
			Command: sandbox.Command{
				Program: program, Args: args, Dir: dir, Limits: limits,
				StderrPath: stderrCapture, Stdin: []byte{}, CPU: lease.CPU, HasCPU: true,
				Mounts: []sandbox.Mount{{Host: dir, Container: dir, ReadOnly: true}},
			},
		})
	}
	broker.attachInteractor(interactorInW, interactorOutR)
	specs = append(specs, sandbox.ProcessSpec{
		Name: "interactor", Stdin: interactorInR, Stdout: interactorOutW,
		Command: sandbox.Command{
			Program: interactorProgram, Args: interactorArgs, Dir: interactorDir,
			Limits:     interactorLimits(job),
			StderrPath: interactorStderr, Stdin: []byte{}, CPU: lease.CPU, HasCPU: true,
			Mounts: []sandbox.Mount{
				{Host: interactorDir, Container: interactorDir, ReadOnly: true},
				{Host: caseDir, Container: caseDir, ReadOnly: true},
			},
		},
	})
	closers = append(closers, interactorInR, interactorInW, interactorOutR, interactorOutW)

	caseCtx, cancel := context.WithTimeout(ctx, job.Limits.Wall())
	defer cancel()
	broker.run()
	processResults := request.GroupRunner.RunGroup(caseCtx, specs)
	// Close every pipe end so the broker scanners drain and exit.
	closeAll(closers...)
	_ = broker.wait()

	var elapsed time.Duration
	var memory int64
	verdict := judge.VerdictAccepted
	message := ""
	for i, item := range processResults {
		if item.Name == "interactor" {
			continue
		}
		if item.Result.Elapsed > elapsed {
			elapsed = item.Result.Elapsed
		}
		if item.Result.MaxMemoryKB > memory {
			memory = item.Result.MaxMemoryKB
		}
		if item.Result.SandboxError {
			detail := boundedFileMessage(stderrFiles[i], 512)
			if item.Result.Err != nil {
				detail = detail + " " + item.Result.Err.Error()
			}
			verdict, message = judge.VerdictSystemError, "participant sandbox failed: "+detail
			break
		}
		if item.Result.TimedOut {
			verdict, message = judge.VerdictTimeLimit, "communication time limit exceeded"
			break
		}
		if item.Result.ExitCode != 0 {
			base.ExitCode = normalizeExitCode(item.Result.ExitCode)
			base.Stderr = boundedFileMessage(stderrFiles[i], 4096)
			verdict, message = judge.VerdictRuntimeError, boundedFileMessage(stderrFiles[i], 4096)
			break
		}
	}
	if verdict == judge.VerdictAccepted {
		judgeResult := processResult(processResults, "interactor")
		switch {
		case judgeResult.SandboxError:
			verdict, message = judge.VerdictSystemError, "interactor sandbox failed: "+boundedFileMessage(interactorStderr, 512)
		case judgeResult.TimedOut:
			verdict, message = judge.VerdictSystemError, "interactor time limit exceeded"
		case judgeResult.ExitCode == checker.ExitOk:
			verdict = judge.VerdictAccepted
		case checker.IsWrongAnswerExit(judgeResult.ExitCode):
			verdict, message = judge.VerdictWrongAnswer, boundedFileMessage(interactorStderr, 4096)
		default:
			// quitp/_pc finishes carry a points line in the interactor output.
			if points, _, found := checker.PointsOutcome(nil, []byte(boundedFileMessage(interactorStderr, 4096))); found {
				verdict = judge.VerdictAccepted
				base.Score = clampScore(points)
			} else {
				verdict, message = judge.VerdictSystemError, fmt.Sprintf("interactor failed (exit %d): %s", judgeResult.ExitCode, boundedFileMessage(interactorStderr, 512))
			}
		}
	}
	base.TimeMS, base.MemoryKB = elapsed.Milliseconds(), memory
	base.Verdict, base.Message = verdict, message
	if verdict == judge.VerdictAccepted {
		base.Score = 100
	}
	base.CheckerMessage = boundedFileMessage(interactorStderr, 4096)
	var output int64
	for _, path := range stdoutFiles {
		output += fileSize(path)
	}
	base.OutputBytes = output
	outputText, outputTruncated := combinedArtifact(stdoutFiles)
	base.Output = outputText
	if outputTruncated {
		base.Message = noteArtifactTruncation(base.Message, "output")
	}
	return base
}

// muxBroker wires participants to the interactor with role-prefixed lines.
type muxBroker struct {
	roles []string

	interactorStdin  io.WriteCloser
	interactorStdout io.ReadCloser

	participantStdin  map[string]io.WriteCloser
	participantStdout map[string]io.ReadCloser

	wg       sync.WaitGroup
	errOnce  sync.Once
	firstErr error
}

func newMuxBroker(roles []string) *muxBroker {
	return &muxBroker{
		roles:             roles,
		participantStdin:  make(map[string]io.WriteCloser, len(roles)),
		participantStdout: make(map[string]io.ReadCloser, len(roles)),
	}
}

func (b *muxBroker) attach(role string, stdin io.WriteCloser, stdout io.ReadCloser) {
	b.participantStdin[role] = stdin
	b.participantStdout[role] = stdout
}

func (b *muxBroker) attachInteractor(stdin io.WriteCloser, stdout io.ReadCloser) {
	b.interactorStdin = stdin
	b.interactorStdout = stdout
}

// run pumps lines until every source reaches EOF. Participant lines gain the
// "<role>\t" prefix toward the interactor; interactor lines are routed back.
func (b *muxBroker) run() {
	interactorWriter := bufio.NewWriter(b.interactorStdin)
	var writeMu sync.Mutex
	for _, role := range b.roles {
		role := role
		b.wg.Add(1)
		go func() {
			defer b.wg.Done()
			scanner := bufio.NewScanner(b.participantStdout[role])
			scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
			for scanner.Scan() {
				writeMu.Lock()
				_, err := fmt.Fprintf(interactorWriter, "%s\t%s\n", role, scanner.Text())
				flushErr := interactorWriter.Flush()
				writeMu.Unlock()
				if err != nil || flushErr != nil {
					b.fail(errOr(err, flushErr))
					return
				}
			}
			if err := scanner.Err(); err != nil {
				b.fail(err)
			}
		}()
	}
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		scanner := bufio.NewScanner(b.interactorStdout)
		scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
		writers := make(map[string]*bufio.Writer, len(b.roles))
		for role, stdin := range b.participantStdin {
			writers[role] = bufio.NewWriter(stdin)
		}
		for scanner.Scan() {
			role, line, ok := splitRoleLine(scanner.Text())
			if !ok {
				continue
			}
			writer, found := writers[role]
			if !found {
				continue
			}
			if _, err := writer.WriteString(line + "\n"); err != nil {
				b.fail(err)
				return
			}
			if err := writer.Flush(); err != nil {
				b.fail(err)
				return
			}
		}
		if err := scanner.Err(); err != nil {
			b.fail(err)
		}
	}()
}

func (b *muxBroker) fail(err error) {
	b.errOnce.Do(func() { b.firstErr = err })
}

func (b *muxBroker) wait() error {
	b.wg.Wait()
	return b.firstErr
}

func errOr(first, second error) error {
	if first != nil {
		return first
	}
	return second
}

func splitRoleLine(line string) (string, string, bool) {
	role, rest, ok := strings.Cut(line, "\t")
	if !ok || role == "" {
		return "", "", false
	}
	return role, rest, true
}

func closeAll(closers ...io.Closer) {
	for _, closer := range closers {
		if closer != nil {
			_ = closer.Close()
		}
	}
}
