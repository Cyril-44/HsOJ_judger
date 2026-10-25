package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// NewGroupRunner returns a streaming multi-process adapter. LocalRunner already
// implements the interface with direct pipes; a single-command sandbox runner is
// wrapped with private FIFOs so every process remains in its own sandbox.
func NewGroupRunner(runner Runner) GroupRunner {
	if group, ok := runner.(GroupRunner); ok {
		return group
	}
	return FIFOGroupRunner{Runner: runner}
}

type FIFOGroupRunner struct {
	Runner Runner
}

func (r FIFOGroupRunner) Name() string { return r.Runner.Name() + "-group" }

func (r FIFOGroupRunner) Run(ctx context.Context, command Command) Result {
	return r.Runner.Run(ctx, command)
}

type fifoBridge struct {
	inputReader  *os.File
	inputWriter  *os.File
	outputReader *os.File
	outputWriter *os.File
	inputDone    chan struct{}
	outputDone   chan struct{}
}

func (b *fifoBridge) close() {
	_ = b.inputReader.Close()
	_ = b.inputWriter.Close()
	_ = b.outputReader.Close()
	_ = b.outputWriter.Close()
}

func (r FIFOGroupRunner) RunGroup(ctx context.Context, processes []ProcessSpec) []ProcessResult {
	results := make([]ProcessResult, len(processes))
	if len(processes) == 0 {
		return results
	}
	root, err := os.MkdirTemp("", "oj-process-group-")
	if err != nil {
		return errorResults(processes, "create process group workspace failed")
	}
	defer os.RemoveAll(root)

	bridges := make([]*fifoBridge, len(processes))
	for i := range processes {
		inputPath := filepath.Join(root, fmt.Sprintf("%d.stdin", i))
		outputPath := filepath.Join(root, fmt.Sprintf("%d.stdout", i))
		bridge, err := makeFIFOPair(inputPath, outputPath)
		if err != nil {
			for _, prior := range bridges {
				if prior != nil {
					prior.close()
				}
			}
			return errorResults(processes, "create process pipe failed")
		}
		bridges[i] = bridge
	}
	defer func() {
		for _, bridge := range bridges {
			bridge.close()
		}
	}()
	groupCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make([]chan struct{}, len(processes))
	indices := map[string]int{}
	for i, spec := range processes {
		if _, exists := indices[spec.Name]; exists {
			return errorResults(processes, "duplicate process name")
		}
		indices[spec.Name] = i
		done[i] = make(chan struct{})
	}
	for i, spec := range processes {
		if spec.StartAfter == "" {
			continue
		}
		previous, ok := indices[spec.StartAfter]
		if !ok || previous >= i {
			return errorResults(processes, "invalid process dependency")
		}
	}

	for i, spec := range processes {
		bridge := bridges[i]
		go func(spec ProcessSpec, bridge *fifoBridge) {
			defer close(bridge.inputDone)
			if spec.Stdin != nil {
				_, _ = io.Copy(bridge.inputWriter, spec.Stdin)
			}
			_ = bridge.inputWriter.Close()
		}(spec, bridge)
		go func(spec ProcessSpec, bridge *fifoBridge) {
			defer close(bridge.outputDone)
			if spec.Stdout != nil {
				_, _ = io.Copy(spec.Stdout, bridge.outputReader)
			} else {
				_, _ = io.Copy(io.Discard, bridge.outputReader)
			}
			if closer, ok := spec.Stdout.(io.Closer); ok {
				_ = closer.Close()
			}
		}(spec, bridge)
	}

	var runnerGroup sync.WaitGroup
	for i, spec := range processes {
		i, spec := i, spec
		runnerGroup.Add(1)
		go func() {
			defer runnerGroup.Done()
			if spec.OnExit != nil {
				defer spec.OnExit()
			}
			defer close(done[i])
			defer bridges[i].outputWriter.Close()
			defer bridges[i].inputReader.Close()
			if spec.StartAfter != "" {
				previous := indices[spec.StartAfter]
				select {
				case <-done[previous]:
				case <-groupCtx.Done():
					results[i] = ProcessResult{Name: spec.Name, Result: Result{SandboxError: true, Err: groupCtx.Err()}}
					return
				}
				prior := results[previous].Result
				if prior.ExitCode != 0 || prior.TimedOut || prior.SandboxError || prior.MemoryLimit || prior.OutputLimit {
					results[i] = ProcessResult{Name: spec.Name, Result: Result{SandboxError: true, Err: errors.New("previous participant failed")}}
					cancel()
					return
				}
			}
			processCtx, processCancel := context.WithTimeout(groupCtx, groupWallLimit(spec.Command.Limits))
			defer processCancel()
			command := spec.Command
			command.StdinFile = bridges[i].inputReader
			command.StdoutFile = bridges[i].outputWriter
			command.StdinPath, command.StdoutPath = "", ""
			// processCtx carries this participant's own wall deadline; the
			// sandbox runner must honor it even when its internal IO stalls.
			results[i] = ProcessResult{Name: spec.Name, Result: r.Runner.Run(processCtx, command)}
			_ = bridges[i].outputWriter.Close()
			_ = bridges[i].inputReader.Close()
		}()
	}
	runnerGroup.Wait()
	cancel()
	for _, bridge := range bridges {
		select {
		case <-bridge.inputDone:
		case <-time.After(100 * time.Millisecond):
			_ = bridge.inputWriter.Close()
		}
		select {
		case <-bridge.outputDone:
		case <-time.After(100 * time.Millisecond):
			_ = bridge.outputReader.Close()
		}
		bridge.close()
	}
	for i, spec := range processes {
		if results[i].Name == "" {
			results[i] = ProcessResult{Name: spec.Name, Result: Result{SandboxError: true, Err: errors.New("process did not start")}}
		}
	}
	return results
}

func makeFIFOPair(inputPath, outputPath string) (*fifoBridge, error) {
	if err := syscall.Mkfifo(inputPath, 0600); err != nil {
		return nil, err
	}
	if err := syscall.Mkfifo(outputPath, 0600); err != nil {
		return nil, err
	}
	inputReader, err := openNonblocking(inputPath, syscall.O_RDONLY)
	if err != nil {
		return nil, err
	}
	inputWriter, err := openNonblocking(inputPath, syscall.O_WRONLY)
	if err != nil {
		_ = inputReader.Close()
		return nil, err
	}
	outputReader, err := openNonblocking(outputPath, syscall.O_RDONLY)
	if err != nil {
		_ = inputReader.Close()
		_ = inputWriter.Close()
		return nil, err
	}
	outputWriter, err := openNonblocking(outputPath, syscall.O_WRONLY)
	if err != nil {
		_ = inputReader.Close()
		_ = inputWriter.Close()
		_ = outputReader.Close()
		return nil, err
	}
	files := []*os.File{inputReader, inputWriter, outputReader, outputWriter}
	for _, file := range files {
		if err := syscall.SetNonblock(int(file.Fd()), false); err != nil {
			for _, closeFile := range files {
				_ = closeFile.Close()
			}
			return nil, err
		}
	}
	return &fifoBridge{
		inputReader: inputReader, inputWriter: inputWriter,
		outputReader: outputReader, outputWriter: outputWriter,
		inputDone: make(chan struct{}), outputDone: make(chan struct{}),
	}, nil
}

func openNonblocking(path string, flags int) (*os.File, error) {
	fd, err := syscall.Open(path, flags|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

func errorResults(processes []ProcessSpec, message string) []ProcessResult {
	results := make([]ProcessResult, len(processes))
	for i, process := range processes {
		results[i] = ProcessResult{Name: process.Name, Result: Result{SandboxError: true, Err: errors.New(message)}}
	}
	return results
}
