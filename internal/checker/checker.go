// Package checker evaluates output files. Exact comparison is the default;
// future checker modes are represented by JSON configuration rather than a
// closed union of Go types.
package checker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/object"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
)

const (
	KindExact   = "exact"
	KindToken   = "token"
	KindCustom  = "custom"
	ExitAccept  = 0
	ExitWrong   = 1
	ExitSpecial = 42
)

type Config struct {
	Kind             string           `json:"kind,omitempty"`
	Tokenizer        string           `json:"tokenizer,omitempty"`
	Executable       *judge.ObjectRef `json:"executable,omitempty"`
	Args             []string         `json:"args,omitempty"`
	IgnoreTrailingWS bool             `json:"ignore_trailing_whitespace,omitempty"`
}

func Parse(raw json.RawMessage) (Config, error) {
	cfg := Config{Kind: KindExact}
	if len(raw) == 0 {
		return cfg, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("decode checker config: %w", err)
	}
	if dec.More() {
		return Config{}, errors.New("trailing data in checker config")
	}
	if cfg.Kind == "" {
		cfg.Kind = KindExact
	}
	switch cfg.Kind {
	case KindExact, KindToken:
		if cfg.Executable != nil {
			return Config{}, errors.New("built-in checker must not configure an executable")
		}
	case KindCustom:
		if cfg.Executable == nil {
			return Config{}, errors.New("custom checker executable is required")
		}
	default:
		return Config{}, fmt.Errorf("unsupported checker kind %q", cfg.Kind)
	}
	if cfg.Kind == KindToken && cfg.Tokenizer == "" {
		cfg.Tokenizer = "whitespace"
	}
	if cfg.Kind == KindToken && cfg.Tokenizer != "whitespace" {
		return Config{}, fmt.Errorf("unsupported tokenizer %q", cfg.Tokenizer)
	}
	return cfg, nil
}

type FileRequest struct {
	InputPath    string
	ExpectedPath string
	ActualPath   string
	WorkDir      string
	PrivateDir   string
	Limits       judge.Limits
}

type Outcome struct {
	Accepted bool
	Message  string
	Score    int
	Fatal    bool
}

type Evaluator struct {
	Config   Config
	Runner   sandbox.Runner
	Loader   object.Registry
	Transfer judge.TransferSpec
}

func (e Evaluator) Check(ctx context.Context, request FileRequest) Outcome {
	switch e.Config.Kind {
	case "", KindExact:
		return exactFiles(request, e.Config.IgnoreTrailingWS)
	case KindToken:
		return tokenFiles(request)
	case KindCustom:
		return e.custom(ctx, request)
	default:
		return Outcome{Message: "unsupported checker", Fatal: true}
	}
}

func exactFiles(request FileRequest, ignoreTrailing bool) Outcome {
	actual, err := os.Open(request.ActualPath)
	if err != nil {
		return Outcome{Message: "read output failed", Fatal: true}
	}
	defer actual.Close()
	expected, err := os.Open(request.ExpectedPath)
	if err != nil {
		return Outcome{Message: "read expected output failed", Fatal: true}
	}
	defer expected.Close()
	actualInfo, actualStatErr := actual.Stat()
	expectedInfo, expectedStatErr := expected.Stat()
	if actualStatErr != nil || expectedStatErr != nil || !actualInfo.Mode().IsRegular() || !expectedInfo.Mode().IsRegular() {
		return Outcome{Message: "checker input is not regular", Fatal: true}
	}
	equal, err := streamsEqual(actual, expected)
	if err != nil {
		return Outcome{Message: "read checker input failed", Fatal: true}
	}
	if !equal && ignoreTrailing && trailingEqual(actual, expected) {
		equal = true
	}
	if equal {
		return Outcome{Accepted: true, Score: 100}
	}
	return Outcome{Message: "output differs", Score: 0}
}

func tokenFiles(request FileRequest) Outcome {
	actual, err := os.Open(request.ActualPath)
	if err != nil {
		return Outcome{Message: "read output failed", Fatal: true}
	}
	defer actual.Close()
	expected, err := os.Open(request.ExpectedPath)
	if err != nil {
		return Outcome{Message: "read expected output failed", Fatal: true}
	}
	defer expected.Close()
	actualCount, actualTokenErr := remainingTokens(bufio.NewReader(actual))
	expectedCount, expectedTokenErr := remainingTokens(bufio.NewReader(expected))
	if actualTokenErr != nil || expectedTokenErr != nil {
		return Outcome{Message: "read checker input failed", Fatal: true}
	}
	if actualCount != expectedCount {
		return Outcome{Message: fmt.Sprintf("expected %d tokens, got %d", expectedCount, actualCount), Score: 0}
	}
	if _, err := actual.Seek(0, io.SeekStart); err != nil {
		return Outcome{Message: "read output failed", Fatal: true}
	}
	if _, err := expected.Seek(0, io.SeekStart); err != nil {
		return Outcome{Message: "read expected output failed", Fatal: true}
	}
	actualReader, expectedReader := bufio.NewReader(actual), bufio.NewReader(expected)
	for i := int64(1); i <= actualCount; i++ {
		left, leftEOF, leftErr := nextToken(actualReader)
		right, rightEOF, rightErr := nextToken(expectedReader)
		if leftErr != nil || rightErr != nil || leftEOF || rightEOF {
			return Outcome{Message: "read checker input failed", Fatal: true}
		}
		if left != right {
			return Outcome{Message: fmt.Sprintf("token %d differs", i), Score: 0}
		}
	}
	return Outcome{Accepted: true, Score: 100}
}

func (e Evaluator) custom(ctx context.Context, request FileRequest) Outcome {
	if e.Runner == nil || e.Loader.Loaders == nil || e.Config.Executable == nil {
		return Outcome{Message: "custom checker is not configured", Fatal: true}
	}
	dir, err := os.MkdirTemp(request.WorkDir, "checker-")
	if err != nil {
		return Outcome{Message: "create checker workspace failed", Fatal: true}
	}
	executable := filepath.Join(dir, "checker")
	if err := e.Loader.Load(ctx, e.Transfer, *e.Config.Executable, executable); err != nil {
		return Outcome{Message: "load checker failed", Fatal: true}
	}
	if err := os.Chmod(executable, 0755); err != nil {
		return Outcome{Message: "prepare checker failed", Fatal: true}
	}
	defaultArgs := []string{"{input}", "{expected}", "{actual}"}
	args := e.Config.Args
	if len(args) == 0 {
		args = defaultArgs
	}
	args = substitutePaths(args, map[string]string{
		"input": request.InputPath, "expected": request.ExpectedPath, "actual": request.ActualPath,
	})
	stdout := filepath.Join(dir, "checker.stdout")
	stderr := filepath.Join(dir, "checker.stderr")
	mounts := []sandbox.Mount{{Host: request.WorkDir, Container: request.WorkDir, ReadOnly: true}}
	if request.PrivateDir != "" {
		mounts = append(mounts, sandbox.Mount{Host: request.PrivateDir, Container: request.PrivateDir, ReadOnly: true})
	}
	result := e.Runner.Run(ctx, sandbox.Command{
		Program: executable, Args: args, Dir: dir,
		Limits: sandbox.Limits{
			Wall: checkerTime(request.Limits), CPU: checkerTime(request.Limits),
			MemoryBytes: maxI64(request.Limits.Memory(), int64(256<<20)), OutputBytes: int64(1 << 20), Processes: 16,
		},
		StdoutPath: stdout, StderrPath: stderr, Stdin: []byte{},
		Mounts: mounts,
	})
	message := readBounded(stdout, 4096)
	if message == "" {
		message = strings.TrimSpace(string(readBounded(stderr, 4096)))
	}
	message = sanitizeCheckerPaths(message, request)
	switch {
	case result.SandboxError:
		return Outcome{Message: "checker sandbox failed", Fatal: true}
	case result.TimedOut:
		return Outcome{Message: "checker time limit exceeded", Fatal: true}
	case result.OutputLimit:
		return Outcome{Message: "checker output limit exceeded", Fatal: true}
	case result.ExitCode == ExitAccept || result.ExitCode == ExitSpecial:
		return Outcome{Accepted: true, Score: 100, Message: message}
	case result.ExitCode == ExitWrong:
		return Outcome{Score: 0, Message: message}
	default:
		if result.Err != nil && result.ExitCode == 0 {
			return Outcome{Message: "checker failed", Fatal: true}
		}
		return Outcome{Message: message, Fatal: true}
	}
}

func sanitizeCheckerPaths(message string, request FileRequest) string {
	for _, prefix := range []string{request.WorkDir, request.PrivateDir} {
		if prefix == "" {
			continue
		}
		prefix = filepath.Clean(prefix) + string(os.PathSeparator)
		message = strings.ReplaceAll(message, prefix, "[workspace]/")
		message = strings.ReplaceAll(message, filepath.Clean(prefix), "[workspace]")
	}
	return strings.TrimSpace(message)
}

func streamsEqual(left, right io.Reader) (bool, error) {
	leftBuffer := make([]byte, 64<<10)
	rightBuffer := make([]byte, 64<<10)
	for {
		n, err := io.ReadFull(left, leftBuffer)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return false, err
		}
		m, rightErr := io.ReadFull(right, rightBuffer)
		if rightErr != nil && rightErr != io.EOF && rightErr != io.ErrUnexpectedEOF {
			return false, rightErr
		}
		if n != m || !bytes.Equal(leftBuffer[:n], rightBuffer[:m]) {
			return false, nil
		}
		if err == io.EOF && rightErr == io.EOF {
			break
		}
		if err == io.EOF || rightErr == io.EOF {
			return false, nil
		}
	}
	return true, nil
}

func trailingEqual(actual, expected *os.File) bool {
	actualSize, actualErr := effectiveSize(actual)
	expectedSize, expectedErr := effectiveSize(expected)
	if actualErr != nil || expectedErr != nil {
		return false
	}
	if actualSize == 0 && expectedSize == 0 {
		return true
	}
	if _, err := actual.Seek(0, io.SeekStart); err != nil {
		return false
	}
	if _, err := expected.Seek(0, io.SeekStart); err != nil {
		return false
	}
	equal, err := streamsEqual(io.LimitReader(actual, actualSize), io.LimitReader(expected, expectedSize))
	return err == nil && equal
}

func effectiveSize(file *os.File) (int64, error) {
	size, err := file.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, err
	}
	buffer := make([]byte, 64<<10)
	for size > 0 {
		start := size - int64(len(buffer))
		if start < 0 {
			start = 0
		}
		n, err := file.ReadAt(buffer[:size-start], start)
		if err != nil && err != io.EOF {
			return 0, err
		}
		for i := n - 1; i >= 0; i-- {
			switch buffer[i] {
			case ' ', '	', '\r', '\n':
			default:
				return start + int64(i) + 1, nil
			}
		}
		size = start
	}
	return 0, nil
}

func nextToken(reader *bufio.Reader) (string, bool, error) {
	for {
		r, size, err := reader.ReadRune()
		if err == io.EOF {
			return "", true, nil
		}
		if err != nil {
			return "", false, err
		}
		if !unicode.IsSpace(r) {
			token := make([]byte, 0, 64)
			token = append(token, []byte(string(r))...)
			for {
				r, _, err := reader.ReadRune()
				if err == io.EOF {
					return string(token), false, nil
				}
				if err != nil {
					return "", false, err
				}
				if unicode.IsSpace(r) {
					return string(token), false, nil
				}
				token = append(token, []byte(string(r))...)
				if len(token) > 64<<20 {
					return "", false, errors.New("checker token is too large")
				}
			}
		}
		_ = size
	}
}

func remainingTokens(reader *bufio.Reader) (int64, error) {
	var count int64
	for {
		_, eof, err := nextToken(reader)
		if err != nil {
			return count, err
		}
		if eof {
			return count, nil
		}
		count++
	}
}

func readBounded(path string, n int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	data := make([]byte, n+1)
	read, _ := io.ReadFull(f, data)
	if int64(read) > n {
		read = int(n)
	}
	return strings.TrimSpace(string(data[:read]))
}

func substitutePaths(values []string, replacements map[string]string) []string {
	result := make([]string, len(values))
	for i, value := range values {
		for key, replacement := range replacements {
			value = strings.ReplaceAll(value, "{"+key+"}", replacement)
		}
		result[i] = value
	}
	return result
}

func checkerTime(l judge.Limits) time.Duration {
	if l.Wall() > 10_000_000_000 {
		return 10 * time.Second
	}
	return l.Wall()
}

func maxI64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
