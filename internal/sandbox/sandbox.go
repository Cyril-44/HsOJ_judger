package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type Limits struct {
	Wall        time.Duration
	CPU         time.Duration
	MemoryBytes int64
	OutputBytes int64
	Processes   int
}

type Mount struct {
	Host      string
	Container string
	ReadOnly  bool
}

// Command is intentionally argument-array based. Job/object contents and paths
// supplied by users are never interpolated into a shell.
type Command struct {
	// CompileFileLocks is reserved for the Go toolchain, never job options.
	CompileFileLocks bool
	Program          string
	Args             []string
	Dir              string
	Env              []string
	Stdin            []byte
	StdinPath        string
	StdinFile        *os.File
	StdoutPath       string
	StdoutFile       *os.File
	StderrPath       string
	Limits           Limits
	CPU              int
	HasCPU           bool
	Mounts           []Mount
}

type Result struct {
	Stdout       []byte
	Stderr       []byte
	ExitCode     int
	Elapsed      time.Duration
	CPUTime      time.Duration
	MaxMemoryKB  int64
	TimedOut     bool
	MemoryLimit  bool
	OutputLimit  bool
	SandboxError bool
	Err          error
}

type Runner interface {
	Name() string
	Run(ctx context.Context, command Command) Result
}

// ProcessSpec is used by interactive and communication executors. Each process
// is launched independently, allowing every participant to have its own sandbox.
type ProcessSpec struct {
	// StartAfter delays launch and its wall clock until this peer has exited.
	StartAfter string
	OnExit     func()
	Name       string
	Command    Command
	Stdin      io.Reader
	Stdout     io.Writer
	Stderr     io.Writer
}

type ProcessResult struct {
	Name    string
	Result  Result
	WaitErr error
}

type GroupRunner interface {
	Runner
	RunGroup(ctx context.Context, processes []ProcessSpec) []ProcessResult
}

// LocalRunner exists for integration tests and explicitly opted-in development
// deployments. It never inherits the parent environment, but it does not provide
// the production namespace/cgroup/seccomp boundary.
type LocalRunner struct {
	AllowInsecure bool
}

func (LocalRunner) Name() string { return "local-insecure" }

func (r LocalRunner) Run(ctx context.Context, c Command) Result {
	if !r.AllowInsecure {
		return Result{SandboxError: true, Err: errors.New("local runner requires explicit insecure opt-in")}
	}
	return runLocal(ctx, c, nil, nil, nil)
}

func (r LocalRunner) RunGroup(ctx context.Context, processes []ProcessSpec) []ProcessResult {
	for _, spec := range processes {
		if spec.StartAfter != "" {
			return (FIFOGroupRunner{Runner: r}).RunGroup(ctx, processes)
		}
	}
	if !r.AllowInsecure {
		result := make([]ProcessResult, len(processes))
		for i := range processes {
			result[i] = ProcessResult{Name: processes[i].Name, Result: Result{SandboxError: true, Err: errors.New("local runner requires explicit insecure opt-in")}}
		}
		return result
	}
	return runLocalGroup(ctx, processes)
}

func runLocalGroup(ctx context.Context, processes []ProcessSpec) []ProcessResult {
	results := make([]ProcessResult, len(processes))
	if len(processes) == 0 {
		return results
	}
	groupCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	type state struct {
		index       int
		cmd         *exec.Cmd
		cancel      context.CancelFunc
		processCtx  context.Context
		done        chan struct{}
		started     bool
		stdinPipe   *os.File
		stdoutLimit *limitedGroupWriter
	}
	states := make([]state, len(processes))
	failedStart := false
	for i, spec := range processes {
		i, spec := i, spec
		processCtx, processCancel := context.WithTimeout(groupCtx, groupWallLimit(spec.Command.Limits))
		cmd := exec.CommandContext(processCtx, spec.Command.Program, spec.Command.Args...)
		cmd.Dir = spec.Command.Dir
		cmd.Env = sanitizedEnvironment(spec.Command.Env)
		cmd.WaitDelay = 5 * time.Second
		if spec.Stdin != nil {
			// A plain io.Reader would make Wait block on exec's copy goroutine
			// for as long as the peer keeps the source open (a live
			// interactor); bridge through an os.Pipe we control instead.
			childStdin, bridge, pipeErr := os.Pipe()
			if pipeErr != nil {
				results[i] = ProcessResult{Name: spec.Name, Result: Result{SandboxError: true, Err: pipeErr}}
				failedStart = true
				cancel()
				processCancel()
				break
			}
			cmd.Stdin = childStdin
			states[i].stdinPipe = childStdin
			go func(reader io.Reader) {
				_, _ = io.Copy(bridge, reader)
				_ = bridge.Close()
			}(spec.Stdin)
		}
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		limit := outputLimit(spec.Command)
		stdout := io.Writer(io.Discard)
		if spec.Stdout != nil {
			stdout = spec.Stdout
		}
		writer := &limitedGroupWriter{writer: stdout, limit: limit}
		cmd.Stdout = writer
		if spec.Command.StderrPath != "" {
			f, err := os.OpenFile(spec.Command.StderrPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
			if err == nil {
				defer f.Close()
				cmd.Stderr = &limitedGroupWriter{writer: f, limit: limit}
			} else {
				cmd.Stderr = io.Discard
			}
		} else if spec.Stderr != nil {
			cmd.Stderr = spec.Stderr
		} else {
			cmd.Stderr = io.Discard
		}
		cmd.Cancel = func() error {
			if cmd.Process == nil {
				return nil
			}
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		states[i] = state{index: i, cmd: cmd, cancel: processCancel, processCtx: processCtx, done: make(chan struct{}), stdoutLimit: writer}
		if err := cmd.Start(); err != nil {
			results[i] = ProcessResult{Name: spec.Name, Result: Result{SandboxError: true, Err: err}}
			failedStart = true
			cancel()
			break
		}
		states[i].started = true
	}
	var wg sync.WaitGroup
	start := time.Now()
	for i := range states {
		i := i
		if states[i].started {
			wg.Add(1)
			go func() {
				defer wg.Done()
				err := states[i].cmd.Wait()
				if errors.Is(err, exec.ErrWaitDelay) {
					// The process exited; only its pipes were still draining.
					err = nil
				}
				timedOut := states[i].processCtx.Err() != nil
				states[i].cancel()
				if states[i].stdinPipe != nil {
					_ = states[i].stdinPipe.Close()
				}
				result := resultFromProcess(states[i].cmd, start, err)
				if states[i].stdoutLimit.exceeded {
					result.OutputLimit = true
				}
				if timedOut && result.ExitCode != 0 {
					result.TimedOut = true
				}
				results[i] = ProcessResult{Name: processes[i].Name, Result: result, WaitErr: err}
				close(states[i].done)
			}()
		}
	}
	wg.Wait()
	if failedStart {
		for i := range states {
			if !states[i].started && results[i].Name == "" {
				results[i] = ProcessResult{Name: processes[i].Name, Result: Result{SandboxError: true, Err: errors.New("process start cancelled")}}
			}
		}
	}
	return results
}

func groupWallLimit(l Limits) time.Duration {
	if l.Wall > 0 {
		return l.Wall
	}
	return 20 * time.Second
}

func runLocal(ctx context.Context, c Command, stdin io.Reader, stdout, stderr io.Writer) Result {
	start := time.Now()
	if strings.TrimSpace(c.Program) == "" {
		return Result{SandboxError: true, Err: errors.New("program is required")}
	}
	if c.Limits.Wall > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.Limits.Wall)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, c.Program, c.Args...)
	cmd.Dir = c.Dir
	cmd.Env = sanitizedEnvironment(c.Env)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Sandbox descendants can outlive their host and hold the host's stdio
	// pipes open; never let Cmd.Wait block forever on the copy goroutines.
	cmd.WaitDelay = 5 * time.Second
	if stdin != nil {
		cmd.Stdin = stdin
	} else if c.StdinFile != nil {
		cmd.Stdin = c.StdinFile
	} else if c.StdinPath != "" {
		f, err := os.Open(c.StdinPath)
		if err != nil {
			return Result{SandboxError: true, Err: err}
		}
		defer f.Close()
		cmd.Stdin = f
	} else {
		cmd.Stdin = bytes.NewReader(c.Stdin)
	}

	if stdout != nil {
		cmd.Stdout = stdout
	} else if c.StdoutFile != nil {
		cmd.Stdout = &limitWriter{w: c.StdoutFile, limit: outputLimit(c)}
	} else if c.StdoutPath != "" {
		f, err := os.OpenFile(c.StdoutPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
		if err != nil {
			return Result{SandboxError: true, Err: err}
		}
		defer f.Close()
		cmd.Stdout = &limitWriter{w: f, limit: outputLimit(c)}
	} else {
		var out boundedBuffer
		out.limit = captureLimit(c)
		cmd.Stdout = &out
		defer func() { _ = out.Sync() }()
	}
	if stderr != nil {
		cmd.Stderr = stderr
	} else if c.StderrPath != "" {
		f, err := os.OpenFile(c.StderrPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
		if err != nil {
			return Result{SandboxError: true, Err: err}
		}
		defer f.Close()
		cmd.Stderr = &limitWriter{w: f, limit: outputLimit(c)}
	} else {
		var errOut boundedBuffer
		errOut.limit = captureLimit(c)
		cmd.Stderr = &errOut
		defer func() { _ = errOut.Sync() }()
	}

	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		// The process exited; only its pipes were still draining.
		err = nil
	}
	result := Result{Err: err, Elapsed: time.Since(start)}
	if cmd.ProcessState != nil {
		result.ExitCode = cmd.ProcessState.ExitCode()
		if usage, ok := cmd.ProcessState.SysUsage().(*syscall.Rusage); ok {
			result.CPUTime = time.Duration(usage.Utime.Sec+usage.Stime.Sec)*time.Second + time.Duration(usage.Utime.Usec+usage.Stime.Usec)*time.Microsecond
			result.MaxMemoryKB = usage.Maxrss
		}
	}
	result.TimedOut = ctx.Err() != nil && cmd.ProcessState != nil
	// Pipes bypass file-size stat checks. Preserve the host writer's limit
	// signal for streamed interactive/communication output as well.
	if writer, ok := cmd.Stdout.(*limitWriter); ok && writer.exceeded {
		result.OutputLimit = true
	}
	if writer, ok := cmd.Stderr.(*limitWriter); ok && writer.exceeded {
		result.OutputLimit = true
	}
	if stdout == nil && c.StdoutPath == "" {
		if out, ok := cmd.Stdout.(*boundedBuffer); ok {
			result.Stdout = out.Bytes()
			result.OutputLimit = out.Err() != nil
		}
	}
	if stderr == nil && c.StderrPath == "" {
		if errOut, ok := cmd.Stderr.(*boundedBuffer); ok {
			result.Stderr = errOut.Bytes()
			if errOut.Err() != nil {
				result.OutputLimit = true
			}
		}
	}
	if c.StdoutPath != "" || c.StderrPath != "" {
		// A one-byte over-read makes the limit deterministic without allowing an
		// unbounded file to be produced by the child.
		if c.StdoutPath != "" && fileSizeExceeds(c.StdoutPath, outputLimit(c)) {
			result.OutputLimit = true
		}
		if c.StderrPath != "" && fileSizeExceeds(c.StderrPath, outputLimit(c)) {
			result.OutputLimit = true
		}
	}
	return result
}

func resultFromProcess(cmd *exec.Cmd, start time.Time, err error) Result {
	result := Result{Err: err}
	if start.IsZero() {
		result.Elapsed = 0
	} else {
		result.Elapsed = time.Since(start)
	}
	if cmd != nil && cmd.ProcessState != nil {
		result.ExitCode = cmd.ProcessState.ExitCode()
		if usage, ok := cmd.ProcessState.SysUsage().(*syscall.Rusage); ok {
			result.CPUTime = time.Duration(usage.Utime.Sec+usage.Stime.Sec)*time.Second + time.Duration(usage.Utime.Usec+usage.Stime.Usec)*time.Microsecond
			result.MaxMemoryKB = usage.Maxrss
		}
	}
	return result
}

func sanitizedEnvironment(values []string) []string {
	allowed := []string{"LANG=C.UTF-8", "LC_ALL=C.UTF-8", "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "TMPDIR=/tmp"}
	for _, item := range values {
		key, value, ok := strings.Cut(item, "=")
		if !ok || key == "" || strings.ContainsAny(key, "\x00") || strings.Contains(value, "\x00") {
			continue
		}
		switch key {
		case "PATH", "LANG", "LC_ALL", "TMPDIR":
			continue
		}
		allowed = append(allowed, item)
	}
	return allowed
}

func outputLimit(c Command) int64 {
	if c.Limits.OutputBytes > 0 {
		return c.Limits.OutputBytes
	}
	return 64 << 20
}

func captureLimit(c Command) int64 {
	if c.Limits.OutputBytes > 0 && c.Limits.OutputBytes < 64<<10 {
		return c.Limits.OutputBytes + 1
	}
	return 64<<10 + 1
}

func fileSizeExceeds(path string, limit int64) bool {
	info, err := os.Stat(path)
	return err == nil && info.Size() > limit
}

type limitWriter struct {
	w         io.Writer
	limit     int64
	written   int64
	exceeded  bool
	markerSet bool
}

type limitedGroupWriter struct {
	writer   io.Writer
	limit    int64
	written  int64
	exceeded bool
}

func (w *limitedGroupWriter) Write(p []byte) (int, error) {
	if w.limit > 0 && w.written+int64(len(p)) > w.limit {
		w.exceeded = true
		allowed := int(w.limit - w.written)
		if allowed > 0 {
			if _, err := w.writer.Write(p[:allowed]); err != nil {
				return len(p), err
			}
			w.written += int64(allowed)
		}
		return len(p), nil
	}
	n, err := w.writer.Write(p)
	w.written += int64(n)
	return n, err
}

func (w *limitWriter) Write(p []byte) (int, error) {
	if w.written+int64(len(p)) > w.limit {
		w.exceeded = true
		// Do not signal the child in the middle of a write; discard the excess
		// and let the wall/CPU limit terminate it if it does not finish.
		allowed := int(w.limit - w.written)
		if allowed > 0 {
			if _, err := w.w.Write(p[:allowed]); err != nil {
				return len(p), err
			}
			w.written += int64(allowed)
		}
		if !w.markerSet {
			_, _ = w.w.Write([]byte{0})
			w.markerSet = true
		}
		return len(p), nil
	}
	n, err := w.w.Write(p)
	w.written += int64(n)
	return n, err
}

type boundedBuffer struct {
	data  bytes.Buffer
	limit int64
	err   error
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.limit > 0 && int64(b.data.Len()+len(p)) > b.limit {
		allowed := int(b.limit) - b.data.Len()
		if allowed > 0 {
			_, _ = b.data.Write(p[:allowed])
		}
		b.err = errors.New("output limit exceeded")
		return len(p), nil
	}
	return b.data.Write(p)
}
func (b *boundedBuffer) Bytes() []byte { return b.data.Bytes() }
func (b *boundedBuffer) Err() error    { return b.err }
func (b *boundedBuffer) Sync() error   { return nil }

// IsolateRunner wraps the isolate(1) command with fixed flags. It is the
// production runner; workspace paths are mounted read-only or on an explicitly
// writable per-run directory.
type IsolateRunner struct {
	Binary      string
	BoxIDBase   int
	Environment []string
	// Taskset is the absolute path of taskset(1). Isolate 2.x has no CPU
	// pinning flag, so a leased CPU is applied by wrapping the invocation.
	Taskset string
	boxes   chan int
}

func NewIsolateRunner(binary string, boxBase int) *IsolateRunner {
	if binary == "" {
		binary = "/usr/bin/isolate"
	}
	boxes := make(chan int, 16)
	for i := 0; i < 16; i++ {
		boxes <- boxBase + i
	}
	runner := &IsolateRunner{Binary: binary, BoxIDBase: boxBase, boxes: boxes}
	if path, err := exec.LookPath("taskset"); err == nil {
		runner.Taskset = path
	}
	return runner
}

// MaxParallelCases reserves enough boxes for every participant in a case.
// Interactive participants must start together rather than fill the pool with
// one half of each pair and wait for a box held by another pair.
func (r *IsolateRunner) MaxParallelCases(processesPerCase int) int {
	if processesPerCase < 1 {
		return 0
	}
	return cap(r.boxes) / processesPerCase
}

func (IsolateRunner) Name() string { return "isolate" }

func (r *IsolateRunner) Run(ctx context.Context, c Command) Result {
	if _, err := os.Stat(r.Binary); err != nil {
		return Result{SandboxError: true, Err: fmt.Errorf("isolate unavailable")}
	}
	if c.Dir == "" {
		return Result{SandboxError: true, Err: errors.New("sandbox workspace is required")}
	}
	// Isolate's child runs as an unprivileged identity that does not share the
	// worker UID. Private ancestor directories therefore do not grant access;
	// make the explicitly mounted workspace writable and read-only mounts traversable.
	if err := os.Chmod(c.Dir, 0777); err != nil {
		return Result{SandboxError: true, Err: errors.New("prepare sandbox workspace failed")}
	}
	box, lock, err := r.prepareAnyBox(ctx)
	if err != nil {
		return Result{SandboxError: true, Err: err}
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = r.cleanupBox(cleanupCtx, box)
		cancel()
		unlockBox(lock)
		r.releaseBox(box)
	}()
	args := []string{
		"--cg", "--box-id=" + strconv.Itoa(box), "--silent",
		"--processes=" + strconv.Itoa(processLimit(c)),
		"--cg-mem=" + strconv.FormatInt(memoryLimit(c)>>10, 10),
		"--mem=" + strconv.FormatInt(addressSpaceLimit(c)>>10, 10),
	}
	if c.CompileFileLocks {
		// Preserve every default restriction except inode locks (flag 4).
		args = append(args, "--syscalls=65531")
	}
	for _, directory := range javaConfigurationDirs(c.Program) {
		// Debian JDK configuration symlinks point outside /usr. Expose only
		// this public toolchain configuration, read-only; never all of /etc.
		args = append(args, "--dir="+directory+"="+directory)
	}
	if c.Limits.Wall > 0 {
		args = append(args, "--wall-time="+seconds(c.Limits.Wall))
	}
	if c.Limits.CPU > 0 {
		args = append(args, "--time="+seconds(c.Limits.CPU))
	}
	if c.Limits.OutputBytes > 0 {
		args = append(args, "--fsize="+strconv.FormatInt((c.Limits.OutputBytes+1023)/1024, 10))
	}
	for _, item := range c.Env {
		if key, _, ok := strings.Cut(item, "="); ok && key != "" &&
			!strings.ContainsAny(key, "\x00") && !strings.Contains(item, "\x00") {
			args = append(args, "--env="+item)
		}
	}
	workspace := c.Dir
	// isolate cannot create bind-mount points nested inside other mounts (its
	// default /tmp is a fresh tmpfs), so every custom mount is exposed at a
	// synthetic top-level path; program and argument paths are remapped to
	// match. isolate rules are --dir=<inside>=<outside> and read-only is the
	// default (there is no "ro" option suffix).
	mounts := make([]Mount, len(c.Mounts))
	for i, mount := range c.Mounts {
		mounts[i] = mount
		if mount.Host == "" || mount.Container == "" {
			continue
		}
		mounts[i].Container = "/ojm" + strconv.Itoa(i)
		if err := os.Chmod(mount.Host, 0711); err != nil {
			return Result{SandboxError: true, Err: errors.New("prepare sandbox mount failed")}
		}
		if !mount.ReadOnly {
			if err := os.Chmod(mount.Host, 0777); err != nil {
				return Result{SandboxError: true, Err: errors.New("prepare sandbox mount failed")}
			}
		}
		mode := ":rw"
		if mount.ReadOnly {
			mode = ""
		}
		args = append(args, "--dir="+mounts[i].Container+"="+mount.Host+mode)
	}
	if workspace != "" {
		args = append(args, "--dir=/oj="+workspace+":rw")
	}
	args = append(args, "--chdir=/oj")
	program, args2, err := isolateProgram(c, mounts, workspace)
	if err != nil {
		return Result{SandboxError: true, Err: err}
	}
	metaFile, metaErr := os.CreateTemp("", "oj-isolate-meta-*.meta")
	if metaErr != nil {
		return Result{SandboxError: true, Err: metaErr}
	}
	meta := metaFile.Name()
	_ = metaFile.Close()
	defer os.Remove(meta)
	args = append(args, "--meta="+meta)
	args = append(args, "--run", "--", program)
	args = append(args, args2...)
	hostProgram := r.Binary
	hostArgs := args
	if c.HasCPU && r.Taskset != "" {
		hostProgram = r.Taskset
		hostArgs = append([]string{"-c", strconv.Itoa(c.CPU), r.Binary}, args...)
	}
	hostCommand := Command{
		Program: hostProgram, Args: hostArgs, Env: r.Environment,
		Stdin: c.Stdin, StdinPath: c.StdinPath, StdoutPath: c.StdoutPath, StderrPath: c.StderrPath,
		StdinFile: c.StdinFile, StdoutFile: c.StdoutFile,
		Limits: Limits{Wall: c.Limits.Wall + 2*time.Second, OutputBytes: c.Limits.OutputBytes},
	}
	result := runHost(ctx, hostCommand)
	result.SandboxError = result.SandboxError || result.ExitCode < 0
	applyIsolateMeta(&result, meta)
	return result
}

func (r *IsolateRunner) acquireBox(ctx context.Context) (int, error) {
	select {
	case box := <-r.boxes:
		return box, nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func (r *IsolateRunner) releaseBox(box int) {
	select {
	case r.boxes <- box:
	default:
	}
}

// prepareAnyBox returns ownership of the actual initialized box. Failed
// attempts release exactly one lease; initialization respects cancellation.
func (r *IsolateRunner) prepareAnyBox(ctx context.Context) (int, *os.File, error) {
	var last error
	for attempt := 0; attempt < cap(r.boxes); attempt++ {
		box, err := r.acquireBox(ctx)
		if err != nil {
			return 0, nil, err
		}
		lock, err := lockBox(ctx, box)
		if err == nil {
			err = r.prepareBox(ctx, box)
		}
		if err == nil {
			return box, lock, nil
		}
		unlockBox(lock)
		r.releaseBox(box)
		last = err
		if ctx.Err() != nil {
			return 0, nil, ctx.Err()
		}
	}
	return 0, nil, fmt.Errorf("isolate box init failed: no usable box in pool: %w", last)
}

func (r *IsolateRunner) prepareBox(parent context.Context, box int) error {
	var last error
	for _, delay := range []time.Duration{0, 250 * time.Millisecond, 750 * time.Millisecond} {
		if delay > 0 {
			select {
			case <-parent.Done():
				return parent.Err()
			case <-time.After(delay):
			}
		}
		ctx, cancel := context.WithTimeout(parent, 5*time.Second)
		_ = r.cleanupBox(ctx, box)
		last = r.initBox(ctx, box)
		cancel()
		if last == nil {
			return nil
		}
	}
	return fmt.Errorf("box cleanup/init did not converge: %w", last)
}

func (r *IsolateRunner) cleanupBox(ctx context.Context, box int) error {
	cmd := exec.CommandContext(ctx, r.Binary, "--cg", "--box-id="+strconv.Itoa(box), "--cleanup")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd.Run()
}

func (r *IsolateRunner) initBox(ctx context.Context, box int) error {
	cmd := exec.CommandContext(ctx, r.Binary, "--cg", "--box-id="+strconv.Itoa(box), "--init")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd.Run()
}

func runHost(ctx context.Context, c Command) Result {
	// The isolate binary itself is trusted; its output is collected in memory
	// rather than inheriting any parent descriptors.
	result := runLocal(ctx, c, nil, nil, nil)
	result.SandboxError = result.SandboxError || result.ExitCode < 0
	return result
}

func isolateProgram(c Command, mounts []Mount, workspace string) (string, []string, error) {
	program := c.Program
	if workspace != "" && strings.HasPrefix(program, workspace+string(os.PathSeparator)) {
		program = "/oj/" + strings.TrimPrefix(program, workspace+string(os.PathSeparator))
	} else if !filepathIsAbs(program) {
		absolute, err := exec.LookPath(program)
		if err != nil {
			return "", nil, fmt.Errorf("program %q is not available", program)
		}
		program = absolute
	} else if !isSystemProgram(program) && !pathInMount(program, mounts) {
		return "", nil, errors.New("program path must be inside workspace or a system executable")
	}
	if mapped, ok := mapMountPath(program, mounts); ok {
		program = mapped
	}
	if workspace == "" {
		return "", nil, errors.New("workspace is required")
	}
	args := make([]string, 0, len(c.Args))
	for _, arg := range c.Args {
		if workspace != "" {
			// Compilers also accept joined path flags such as fpc -o/path.
			arg = strings.ReplaceAll(arg, workspace+string(os.PathSeparator), "/oj/")
		}
		if mapped, ok := mapMountPath(arg, mounts); ok {
			arg = mapped
		}
		args = append(args, arg)
	}
	return program, args, nil
}

func pathInMount(path string, mounts []Mount) bool {
	_, ok := mapMountPath(path, mounts)
	return ok
}

func mapMountPath(path string, mounts []Mount) (string, bool) {
	for _, mount := range mounts {
		if mount.Host == "" || mount.Container == "" {
			continue
		}
		if path == mount.Host || strings.HasPrefix(path, mount.Host+string(os.PathSeparator)) {
			return strings.Replace(path, mount.Host, mount.Container, 1), true
		}
	}
	return path, false
}

// isSystemProgram whitelists trusted toolchain locations. /usr/lib is
// included because JVM and fpc backends live there (javac and fpc resolve
// through /etc/alternatives to those paths).
func isSystemProgram(path string) bool {
	return strings.HasPrefix(path, "/usr/bin/") || strings.HasPrefix(path, "/usr/local/bin/") ||
		strings.HasPrefix(path, "/bin/") || strings.HasPrefix(path, "/usr/lib/")
}

func javaConfigurationDirs(program string) []string {
	for _, version := range []string{"8", "11", "17", "21", "25"} {
		prefix := "/usr/lib/jvm/java-" + version + "-openjdk-amd64/bin/"
		if program == prefix+"java" || program == prefix+"javac" || program == prefix+"jar" {
			return []string{"/etc/java-" + version + "-openjdk"}
		}
	}
	return nil
}

func seconds(duration time.Duration) string {
	return strconv.FormatFloat(duration.Seconds(), 'f', 3, 64)
}

// applyIsolateMeta reads the isolate meta file. Isolate emits "key:value"
// lines (e.g. "time-wall:1.101", "status:TO"); the sandboxed child's fate is
// authoritative there because the host-side exit code cannot distinguish a
// killed child from a failing one.
func applyIsolateMeta(result *Result, path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	fields := metaFields(string(data))
	if value, ok := metaFieldNumber(fields, "time-wall"); ok {
		result.Elapsed = time.Duration(value * float64(time.Second))
	}
	if value, ok := metaFieldNumber(fields, "time"); ok {
		result.CPUTime = time.Duration(value * float64(time.Second))
	}
	if value, ok := metaFieldNumber(fields, "max-rss"); ok {
		result.MaxMemoryKB = int64(value)
	}
	if fields["status"] == "TO" {
		result.TimedOut = true
	}
	if value, ok := metaFieldNumber(fields, "cg-oom-killed"); ok && value > 0 {
		result.MemoryLimit = true
	}
	// The isolate host process collapses every child exit status into its own
	// code 1; the real status survives only in the meta file.
	if value, ok := metaFieldNumber(fields, "exitcode"); ok && value >= 0 && value <= 255 {
		result.ExitCode = int(value)
	}
	if value, ok := metaFieldNumber(fields, "exitsig"); ok && value > 0 && value <= 127 {
		result.ExitCode = 128 + int(value)
	}
}

func metaFields(text string) map[string]string {
	fields := make(map[string]string)
	for _, line := range strings.Split(text, "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		fields[strings.TrimSpace(key)] = strings.TrimSpace(value)
	}
	return fields
}

func metaFieldNumber(fields map[string]string, key string) (float64, bool) {
	value, err := strconv.ParseFloat(fields[key], 64)
	return value, err == nil
}

func filepathIsAbs(p string) bool { return len(p) > 0 && p[0] == '/' }

func processLimit(c Command) int {
	if c.Limits.Processes > 0 {
		return c.Limits.Processes
	}
	return 1
}

func memoryLimit(c Command) int64 {
	if c.Limits.MemoryBytes > 0 {
		return c.Limits.MemoryBytes
	}
	return 512 << 20
}

// addressSpaceLimit keeps RLIMIT_AS well above the cgroup memory cap so an
// oversized allocation is killed by the cgroup OOM killer (reported as a
// memory-limit verdict) instead of surfacing as a language-level exception.
func addressSpaceLimit(c Command) int64 {
	limit := memoryLimit(c) * 4
	if limit < 1<<30 {
		limit = 1 << 30
	}
	return limit
}
