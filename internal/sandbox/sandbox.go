package sandbox

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"time"
)

type Limits struct {
	Wall        time.Duration
	MemoryBytes int64 // Enforced by a production isolate backend; advisory locally.
	OutputBytes int64
	Processes   int
}

type Command struct {
	Program string
	Args    []string
	Dir     string
	Env     []string
	Stdin   []byte
	Limits  Limits
	CPU     int
}

type Result struct {
	Stdout      []byte
	Stderr      []byte
	ExitCode    int
	Elapsed     time.Duration
	TimedOut    bool
	OutputLimit bool
	Err         error
}

type Runner interface {
	Run(ctx context.Context, command Command) Result
}

// Isolator is the seam for nsjail, isolate, or a container backend.
type Isolator interface {
	Run(ctx context.Context, command Command) Result
}

type LocalRunner struct{}

func (LocalRunner) Run(parent context.Context, c Command) Result {
	start := time.Now()
	if c.Program == "" {
		return Result{Err: errors.New("program is required")}
	}
	ctx := parent
	var cancel context.CancelFunc
	if c.Limits.Wall > 0 {
		ctx, cancel = context.WithTimeout(parent, c.Limits.Wall)
		defer cancel()
	}
	program, args := c.Program, c.Args
	if c.CPU >= 0 {
		args = append([]string{"-c", strconv.Itoa(c.CPU), program}, args...)
		program = "taskset"
	}
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.Dir = c.Dir
	if len(c.Env) > 0 {
		cmd.Env = append(os.Environ(), c.Env...)
	}
	cmd.Stdin = bytes.NewReader(c.Stdin)
	var out, errOut boundedBuffer
	if c.Limits.OutputBytes > 0 {
		out.limit = c.Limits.OutputBytes
		errOut.limit = c.Limits.OutputBytes
	}
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	r := Result{Stdout: out.Bytes(), Stderr: errOut.Bytes(), Elapsed: time.Since(start), Err: err}
	r.OutputLimit = out.err != nil || errOut.err != nil
	if ctx.Err() == context.DeadlineExceeded {
		r.TimedOut = true
	}
	if cmd.ProcessState != nil {
		r.ExitCode = cmd.ProcessState.ExitCode()
	}
	return r
}

type boundedBuffer struct {
	data  bytes.Buffer
	limit int64
	err   error
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.limit > 0 && int64(b.data.Len()+len(p)) > b.limit {
		n := int(b.limit) - b.data.Len()
		if n > 0 {
			_, _ = b.data.Write(p[:n])
		}
		b.err = errors.New("output limit exceeded")
		return len(p), b.err
	}
	return b.data.Write(p)
}
func (b *boundedBuffer) Bytes() []byte { return b.data.Bytes() }
