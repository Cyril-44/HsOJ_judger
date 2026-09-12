package executor

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cyril/HsOJ_judger/internal/compiler"
	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
)

type CommunicationExecutor struct{}

func (CommunicationExecutor) Kind() string { return judge.ProblemCommunication }

func (CommunicationExecutor) Execute(ctx context.Context, request Request) judge.JobResult {
	start := time.Now()
	job := request.Job
	var cfg judge.CommunicationConfig
	if err := json.Unmarshal(job.ExecutorConfig, &cfg); err != nil {
		return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, "invalid communication configuration"), start, time.Now())
	}
	if request.GroupRunner == nil {
		return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, "communication sandbox is not configured"), start, time.Now())
	}
	builds := make([]*programBuild, 0, len(cfg.Roles))
	defer func() {
		for _, item := range builds {
			_ = item.build.Cleanup()
		}
	}()
	for _, role := range cfg.Roles {
		definition, ok := languageDefinition(request, role.Language)
		if !ok {
			return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, "participant language is not configured"), start, time.Now())
		}
		build, outcome := compileObject(ctx, request, role.Source, role.Language, definition, "communication-"+role.Role)
		if build == nil {
			return compileTerminal(job, outcome, start)
		}
		builds = append(builds, &programBuild{spec: role, build: build})
	}

	results := make([]judge.CaseResult, len(job.Tests))
	for _, i := range executionOrder(job.Tests) {
		if dependencyFailed(job, results, i) {
			results[i] = caseResult(job, i, job.Tests[i], judge.VerdictSkippedDependency, 0)
			results[i].Message = "dependency was not accepted"
			continue
		}
		results[i] = runCommunicationCase(ctx, request, cfg, builds, i)
		if results[i].Verdict == judge.VerdictSystemError {
			markRemainingAfterFatal(job, results, i)
			break
		}
	}
	return terminalResult(job, overallVerdict(results), results, start, time.Now())
}

type programBuild struct {
	spec  judge.ParticipantSpec
	build *compiler.FileBuild
}

func runCommunicationCase(ctx context.Context, request Request, cfg judge.CommunicationConfig, builds []*programBuild, index int) judge.CaseResult {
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
	participantInputDir := ""
	participantInput := ""
	if test.Input != nil {
		participantInputDir = filepath.Join(caseDir, "participant-input")
		if err := os.MkdirAll(participantInputDir, 0711); err != nil {
			base.Message = "prepare participant input failed"
			return base
		}
		participantInput = filepath.Join(participantInputDir, "input")
		if err := copyFile(input, participantInput, 0644); err != nil {
			base.Message = "prepare participant input failed"
			return base
		}
	}

	transport := cfg.Transport
	if transport == "" {
		transport = "pipes"
	}
	var pipes []*pipeEnd
	defer func() { closePipes(pipes) }()
	var stopBroker func()
	var brokerDone <-chan error
	var socketPath string
	if transport == "socket" {
		socketDir, err := os.MkdirTemp(os.TempDir(), "oj-comm-")
		if err != nil {
			base.Message = "create socket workspace failed"
			return base
		}
		defer os.RemoveAll(socketDir)
		// Isolate processes do not share the worker UID. The random directory is
		// traversable, while the socket itself is the only writable endpoint.
		if err := os.Chmod(socketDir, 0711); err != nil {
			base.Message = "prepare socket workspace failed"
			return base
		}
		socketPath = filepath.Join(socketDir, "communication.sock")
		stop, done, err := startSocketBroker(ctx, socketPath, cfg, job.Limits.Wall())
		if err != nil {
			base.Message = "start communication broker failed"
			return base
		}
		stopBroker = stop
		brokerDone = done
		defer stopBroker()
	}
	processes := make([]sandbox.ProcessSpec, 0, len(builds))
	stderrFiles := make([]string, len(builds))
	stdoutFiles := make([]string, len(builds))
	stdoutCaptures := make([]*os.File, len(builds))
	stdoutReaders := make([]*os.File, 0, len(builds))
	stdinWriters := make([]*os.File, 0, len(builds))
	defer func() {
		for _, capture := range stdoutCaptures {
			if capture != nil {
				_ = capture.Close()
			}
		}
	}()
	lease, err := leaseCPU(ctx, request)
	if err != nil {
		base.Verdict, base.Message = judge.VerdictSystemError, "cpu allocation failed"
		return base
	}
	defer lease.Release()
	for i, item := range builds {
		dir := filepath.Join(caseDir, safeDirectoryName(item.spec.Role))
		if err := os.MkdirAll(dir, 0700); err != nil {
			base.Message = "create participant workspace failed"
			return base
		}
		program, args, err := stageProgramIn(item.build, dir)
		if err != nil {
			base.Message = "prepare participant failed"
			return base
		}
		args = append(args, item.spec.Args...)
		args = append(args, "--oj-role="+item.spec.Role)
		if test.Input != nil {
			args = append(args, "--oj-input="+participantInput)
		}
		if cfg.Handshake == "hello" {
			args = append(args, "--oj-handshake")
		}
		if transport == "socket" {
			args = append(args,
				"--oj-socket="+socketPath,
				"--oj-participants="+strconv.Itoa(cfg.Participants),
				"--oj-turns="+strconv.Itoa(cfg.Turns),
			)
		}
		stdoutFiles[i] = filepath.Join(caseDir, safeDirectoryName(item.spec.Role)+".stdout")
		stderrFiles[i] = filepath.Join(caseDir, safeDirectoryName(item.spec.Role)+".stderr")
		capture, openErr := os.OpenFile(stdoutFiles[i], os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
		if openErr != nil {
			base.Message = "prepare output capture failed"
			return base
		}
		stdoutCaptures[i] = capture
		var stdinReader *os.File = nil
		var stdoutWriter *os.File = nil
		if transport == "pipes" {
			caseStdinReader, caseStdinWriter, err := os.Pipe()
			if err != nil {
				base.Message = "create communication pipe failed"
				return base
			}
			caseStdoutReader, caseStdoutWriter, err := os.Pipe()
			if err != nil {
				_ = caseStdinReader.Close()
				_ = caseStdinWriter.Close()
				base.Message = "create communication pipe failed"
				return base
			}
			pipes = append(pipes, &pipeEnd{reader: caseStdinReader, writer: caseStdoutWriter})
			stdoutReaders = append(stdoutReaders, caseStdoutReader)
			stdinWriters = append(stdinWriters, caseStdinWriter)
			stdinReader, stdoutWriter = caseStdinReader, caseStdoutWriter
		}
		limits := sandbox.Limits{
			Wall: job.Limits.Wall(), CPU: job.Limits.CPU(), MemoryBytes: job.Limits.Memory(),
			OutputBytes: job.Limits.Output(), Processes: job.Limits.ProcessCount(),
		}
		var mounts []sandbox.Mount
		mounts = append(mounts, sandbox.Mount{
			Host: dir, Container: dir, ReadOnly: true,
		})
		if transport == "socket" {
			mounts = append(mounts, sandbox.Mount{
				Host: filepath.Dir(socketPath), Container: filepath.Dir(socketPath), ReadOnly: true,
			})
		}
		if participantInputDir != "" {
			mounts = append(mounts, sandbox.Mount{
				Host: participantInputDir, Container: participantInputDir, ReadOnly: true,
			})
		}
		processes = append(processes, sandbox.ProcessSpec{
			Name: item.spec.Role, Stdin: stdinReader,
			Stdout: captureWriter(stdoutWriter, capture),
			Command: sandbox.Command{
				Program: program, Args: args, Dir: dir, Limits: limits,
				StdoutPath: stdoutFiles[i], StderrPath: stderrFiles[i], Stdin: []byte{},
				Mounts: mounts, CPU: lease.CPU, HasCPU: true,
			},
		})
	}
	if transport == "pipes" {
		stop, done, err := startPipeBroker(ctx, cfg, stdoutReaders, stdinWriters, job.Limits.Wall())
		if err != nil {
			closeFileSet(stdoutReaders, stdinWriters)
			base.Message = "start communication broker failed"
			return base
		}
		stopBroker = stop
		brokerDone = done
		defer stopBroker()
	}
	caseCtx, cancel := context.WithTimeout(ctx, job.Limits.Wall())
	defer cancel()
	processResults := request.GroupRunner.RunGroup(caseCtx, processes)
	closePipes(pipes)
	if stopBroker != nil {
		stopBroker()
	}
	if brokerDone != nil {
		select {
		case err := <-brokerDone:
			if err != nil {
				base.TimeMS, base.MemoryKB, base.OutputBytes = resourceTotals(processResults, stdoutFiles)
				base.Verdict, base.Message = judge.VerdictSystemError, "communication broker failed"
				return base
			}
		case <-time.After(100 * time.Millisecond):
			base.TimeMS, base.MemoryKB, base.OutputBytes = resourceTotals(processResults, stdoutFiles)
			base.Verdict, base.Message = judge.VerdictSystemError, "communication broker did not stop"
			return base
		}
	}
	var elapsed int64
	var memory int64
	var output int64
	verdict := judge.VerdictAccepted
	message := ""
	for i, item := range processResults {
		elapsed = maxI64(elapsed, item.Result.Elapsed.Milliseconds())
		memory = maxI64(memory, item.Result.MaxMemoryKB)
		info, _ := os.Stat(stdoutFiles[i])
		if info != nil {
			output += info.Size()
		}
		if item.Result.SandboxError {
			verdict, message = judge.VerdictSystemError, "participant sandbox failed"
			break
		}
		if item.Result.TimedOut {
			verdict, message = judge.VerdictTimeLimit, "communication time limit exceeded"
			break
		}
		if item.Result.ExitCode != 0 {
			base.ExitCode = normalizeExitCode(item.Result.ExitCode)
			base.Stderr = boundedFileMessage(stderrFiles[i], 4096)
			if item.Result.ExitCode == 1 {
				verdict, message = judge.VerdictWrongAnswer, "participant rejected"
			} else {
				verdict, message = judge.VerdictRuntimeError, boundedFileMessage(stderrFiles[i], 4096)
			}
			break
		}
	}
	base.TimeMS, base.MemoryKB, base.OutputBytes = elapsed, memory, output
	base.Verdict, base.Message = verdict, message
	if verdict == judge.VerdictAccepted {
		base.Score = 100
	}
	outputText, outputTruncated := combinedArtifact(stdoutFiles)
	base.Output = outputText
	if outputTruncated {
		base.Message = noteArtifactTruncation(base.Message, "output")
	}
	return base
}

func safeDirectoryName(value string) string {
	result := make([]rune, 0, len(value))
	for _, ch := range value {
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_' {
			result = append(result, ch)
		} else {
			result = append(result, '_')
		}
	}
	return string(result)
}

func closePipes(pipes []*pipeEnd) {
	for _, item := range pipes {
		if item != nil {
			_ = item.reader.Close()
			_ = item.writer.Close()
		}
	}
}

func captureWriter(pipe, capture *os.File) io.Writer {
	if pipe == nil {
		return capture
	}
	return &teeWriter{pipe: pipe, capture: capture}
}

func closeFileSet(groups ...[]*os.File) {
	for _, group := range groups {
		for _, item := range group {
			if item != nil {
				_ = item.Close()
			}
		}
	}
}

type pipeHandshake struct {
	line string
	ok   bool
}

func startPipeBroker(_ context.Context, cfg judge.CommunicationConfig, stdoutReaders, stdinWriters []*os.File, timeout time.Duration) (func(), <-chan error, error) {
	if len(stdoutReaders) != cfg.Participants || len(stdinWriters) != cfg.Participants {
		return nil, nil, errors.New("communication pipe endpoints do not match participants")
	}
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	done := make(chan error, 1)
	var stopOnce sync.Once
	closeAll := func() {
		stopOnce.Do(func() { closeFileSet(stdoutReaders, stdinWriters) })
	}
	stop := closeAll
	go func() {
		done <- brokerPipes(cfg, stdoutReaders, stdinWriters, timeout)
		closeAll()
	}()
	return stop, done, nil
}

func brokerPipes(cfg judge.CommunicationConfig, stdoutReaders, stdinWriters []*os.File, timeout time.Duration) error {
	scanners := make([]*bufio.Scanner, len(stdoutReaders))
	for i, reader := range stdoutReaders {
		scanners[i] = bufio.NewScanner(reader)
		scanners[i].Buffer(make([]byte, 64<<10), 16<<20)
	}
	deadline := time.After(timeout)

	if cfg.Handshake == "hello" {
		channels := make([]chan pipeHandshake, len(scanners))
		for i, scanner := range scanners {
			channels[i] = make(chan pipeHandshake, 1)
			scanner := scanner
			go func(index int, scanner *bufio.Scanner) {
				ok := scanner.Scan()
				channels[index] <- pipeHandshake{line: scanner.Text(), ok: ok && scanner.Err() == nil}
			}(i, scanner)
		}
		handshakeTimer := time.NewTimer(handshakeTimeout(timeout, cfg.HandshakeTimeoutMs))
		defer handshakeTimer.Stop()
		for i, expected := range cfg.Roles {
			select {
			case result := <-channels[i]:
				if !result.ok || strings.TrimRight(result.line, "\r") != "HELLO "+expected.Role {
					return errors.New("invalid communication handshake")
				}
			case <-handshakeTimer.C:
				return errors.New("communication handshake timeout")
			case <-deadline:
				return errors.New("communication time limit exceeded")
			}
		}
		for i, role := range cfg.Roles {
			if err := broadcastLine("HELLO "+role.Role, stdinWriters, i, deadline); err != nil {
				return err
			}
		}
	} else {
		// With no handshake, the first configured role speaks on the first turn.
	}

	for turn := 0; turn < cfg.Turns; turn++ {
		speaker := turn % len(scanners)
		lineChannel := make(chan string, 1)
		errorChannel := make(chan error, 1)
		go func() {
			if scanners[speaker].Scan() {
				lineChannel <- scanners[speaker].Text()
			} else {
				errorChannel <- nonNilError(scanners[speaker].Err(), "communication turn failed")
			}
		}()
		var line string
		select {
		case line = <-lineChannel:
		case err := <-errorChannel:
			return err
		case <-deadline:
			return errors.New("communication time limit exceeded")
		}

		if err := broadcastLine(line, stdinWriters, speaker, deadline); err != nil {
			return err
		}
	}
	closeFileSet(stdinWriters)
	return nil
}

func broadcastLine(line string, writers []*os.File, speaker int, deadline <-chan time.Time) error {
	writeDone := make(chan error, 1)
	go func() {
		for i, writer := range writers {
			if i == speaker {
				continue
			}
			if _, err := fmt.Fprintln(writer, strings.TrimRight(line, "\r")); err != nil {
				writeDone <- err
				return
			}
		}
		writeDone <- nil
	}()
	select {
	case err := <-writeDone:
		return err
	case <-deadline:
		return errors.New("communication time limit exceeded")
	}
}

func nonNilError(err error, fallback string) error {
	if err != nil {
		return err
	}
	return errors.New(fallback)
}

type teeWriter struct {
	pipe    *os.File
	capture *os.File
}

func (w *teeWriter) Write(p []byte) (int, error) {
	pipeN, pipeErr := w.pipe.Write(p)
	captureN, captureErr := w.capture.Write(p)
	if pipeErr != nil {
		return pipeN, pipeErr
	}
	if captureErr != nil {
		return captureN, captureErr
	}
	return len(p), nil
}

func (w *teeWriter) Close() error {
	return w.pipe.Close()
}

type socketClient struct {
	role    string
	conn    net.Conn
	scanner *bufio.Scanner
	mu      sync.Mutex
}

func (c *socketClient) write(line string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_, err := fmt.Fprintln(c.conn, line)
	_ = c.conn.SetWriteDeadline(time.Time{})
	return err
}

func startSocketBroker(ctx context.Context, path string, cfg judge.CommunicationConfig, timeout time.Duration) (func(), <-chan error, error) {
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, nil, err
	}
	if err := os.Chmod(path, 0666); err != nil {
		_ = listener.Close()
		return nil, nil, err
	}
	done := make(chan error, 1)
	clients := map[string]*socketClient{}
	var mu sync.RWMutex
	stop := func() {
		_ = listener.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, client := range clients {
			_ = client.conn.Close()
		}
	}
	go func() {
		defer func() {
			_ = listener.Close()
			mu.Lock()
			defer mu.Unlock()
			for _, client := range clients {
				_ = client.conn.Close()
			}
		}()
		handshakeTimeout := time.Duration(cfg.HandshakeTimeoutMs) * time.Millisecond
		if cfg.Handshake == "hello" && handshakeTimeout <= 0 {
			handshakeTimeout = 2 * time.Second
		}
		deadline := time.Now().Add(timeout)
		if unixListener, ok := listener.(*net.UnixListener); ok {
			_ = unixListener.SetDeadline(deadline)
		}
		for range cfg.Roles {
			conn, err := listener.Accept()
			if err != nil {
				done <- err
				return
			}
			role := ""
			scanner := bufio.NewScanner(conn)
			scanner.Buffer(make([]byte, 64<<10), 16<<20)
			if cfg.Handshake == "hello" {
				if handshakeTimeout > 0 {
					_ = conn.SetReadDeadline(time.Now().Add(handshakeTimeout))
				}
				if !scanner.Scan() || scanner.Err() != nil {
					_ = conn.Close()
					done <- errors.New("communication handshake failed")
					return
				}
				line := scanner.Text()
				if len(line) < 6 || line[:6] != "HELLO " {
					_ = conn.Close()
					done <- errors.New("invalid communication handshake")
					return
				}
				role = line[6:]
			} else {
				role = cfg.Roles[len(clients)].Role
			}
			if !validRole(cfg, role) {
				_ = conn.Close()
				done <- errors.New("unknown communication role")
				return
			}
			mu.Lock()
			if _, exists := clients[role]; exists {
				mu.Unlock()
				_ = conn.Close()
				done <- errors.New("duplicate communication role")
				return
			}
			clients[role] = &socketClient{role: role, conn: conn, scanner: scanner}
			mu.Unlock()
			_ = conn.SetReadDeadline(deadline)
		}
		if len(clients) != cfg.Participants {
			done <- errors.New("communication participants did not connect")
			return
		}
		if cfg.Turns > 0 {
			for turn := 0; turn < cfg.Turns; turn++ {
				speaker := cfg.Roles[turn%len(cfg.Roles)].Role
				scanner := clients[speaker].scanner
				if !scanner.Scan() || scanner.Err() != nil {
					done <- fmt.Errorf("communication turn %d failed", turn+1)
					return
				}
				for _, receiver := range clients {
					if receiver.role != speaker {
						if err := receiver.write(scanner.Text()); err != nil {
							done <- err
							return
						}
					}
				}
			}
		} else {
			var wg sync.WaitGroup
			for speaker := range clients {
				speaker := clients[speaker]
				wg.Add(1)
				go func() {
					defer wg.Done()
					for speaker.scanner.Scan() {
						mu.RLock()
						receivers := make([]*socketClient, 0, len(clients)-1)
						for _, receiver := range clients {
							if receiver.role != speaker.role {
								receivers = append(receivers, receiver)
							}
						}
						mu.RUnlock()
						for _, receiver := range receivers {
							if err := receiver.write(speaker.scanner.Text()); err != nil {
								return
							}
						}
					}
				}()
			}
			wg.Wait()
		}
		done <- nil
	}()
	return stop, done, nil
}

func validRole(cfg judge.CommunicationConfig, role string) bool {
	for _, item := range cfg.Roles {
		if item.Role == role {
			return true
		}
	}
	return false
}

func resourceTotals(results []sandbox.ProcessResult, stdoutFiles []string) (int64, int64, int64) {
	var elapsed, memory, output int64
	for i, item := range results {
		elapsed = maxI64(elapsed, item.Result.Elapsed.Milliseconds())
		memory = maxI64(memory, item.Result.MaxMemoryKB)
		if info, err := os.Stat(stdoutFiles[i]); err == nil {
			output += info.Size()
		}
	}
	return elapsed, memory, output
}
