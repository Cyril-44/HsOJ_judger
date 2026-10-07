// Package checker evaluates output files. Built-in comparison modes are exact
// (default) and token; testlib checkers run as sandboxed binaries with the
// testlib argument and exit-code conventions.
package checker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
)

const (
	KindDefault = "default"
	KindToken   = "token"
	KindTestlib = "testlib"

	// testlib exit statuses for the default (non-TESTSYS) build: OK=0,
	// WA=1, PE=2 (UNEXPECTED_EOF=8 behaves as PE), DIRT=4, FAIL=6 (EJUDGE
	// builds use 3, so both are honored). POINTS=7 is quitp(points), which
	// prints a "points X[.Y]" line. _pc(points) exits with the points value
	// itself (PC_BASE_EXIT_CODE defaults to 0), so partial credit is detected
	// by the printed points line rather than by any fixed exit code.
	ExitOk            = 0
	ExitWa            = 1
	ExitPe            = 2
	ExitDirt          = 4
	ExitPoints        = 7
	ExitUnexpectedEOF = 8
	ExitFail          = 6
	ExitFailLegacy    = 3
)

// IsWrongAnswerExit reports whether a testlib exit code means wrong answer
// (or presentation error, graded identically).
func IsWrongAnswerExit(code int) bool { return isWrongAnswerExit(code) }

func isWrongAnswerExit(code int) bool {
	return code == ExitWa || code == ExitPe || code == ExitUnexpectedEOF
}

// PointsOutcome decodes a partial-credit finish: a points line in the
// program output turns an otherwise-unclassified exit into a scored
// acceptance. ok reports whether such a line was found.
// PointsOutcomeRaw reports the quitp points line as (points, max, found);
// max is the optional third field (0 when absent).
func PointsOutcomeRaw(stdout []byte) (points, max float64, ok bool) {
	scanner := bufio.NewScanner(bytes.NewReader(stdout))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) >= 2 && fields[0] == "points" {
			parsed, err := strconv.ParseFloat(fields[1], 64)
			if err != nil || parsed < 0 {
				continue
			}
			maximum := 0.0
			if len(fields) >= 3 {
				if m, err := strconv.ParseFloat(fields[2], 64); err == nil && m > 0 {
					maximum = m
				}
			}
			return parsed, maximum, true
		}
	}
	return 0, 0, false
}

func PointsOutcome(stdout, stderr []byte) (score int, message string, ok bool) {
	if score, message, found := ParseTestlibPoints(stdout); found {
		return score, message, true
	}
	if score, message, found := ParseTestlibPoints(stderr); found {
		return score, message, true
	}
	return 0, "", false
}

// Config selects the evaluation mode. The zero value is the default comparer,
// which ignores trailing whitespace on each line and trailing newlines.
type Config struct {
	Kind string `json:"kind,omitempty"`
}

func Parse(raw []byte) (Config, error) {
	cfg := Config{Kind: KindDefault}
	if len(raw) == 0 {
		return cfg, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("decode checker config: %w", err)
	}
	if dec.More() {
		return Config{}, fmt.Errorf("trailing data in checker config")
	}
	switch cfg.Kind {
	case "", KindDefault, KindToken, KindTestlib:
		return Config{Kind: kindOrDefault(cfg.Kind)}, nil
	default:
		return Config{}, fmt.Errorf("unsupported checker kind %q", cfg.Kind)
	}
}

func kindOrDefault(kind string) string {
	if kind == "" {
		return KindDefault
	}
	return kind
}

type FileRequest struct {
	InputPath    string
	AnswerPath   string
	ActualPath   string
	WorkDir      string
	PrivateDir   string
	// ExecutablePath is the compiled testlib checker (KindTestlib only).
	ExecutablePath string
	Limits         judge.Limits
}

type Outcome struct {
	Accepted bool
	Message  string
	Score    int
	Fatal    bool
}

type Evaluator struct {
	Config Config
	Runner sandbox.Runner
}

func (e Evaluator) Check(ctx context.Context, request FileRequest) Outcome {
	switch e.Config.Kind {
	case "", KindDefault:
		return defaultFiles(request)
	case KindToken:
		return tokenFiles(request)
	case KindTestlib:
		return e.testlib(ctx, request)
	default:
		return Outcome{Message: "unsupported checker", Fatal: true}
	}
}

// defaultFiles compares ignoring trailing whitespace on each line and trailing
// newlines, which is the v3 default grading policy.
func defaultFiles(request FileRequest) Outcome {
	actual, err := os.Open(request.ActualPath)
	if err != nil {
		return Outcome{Message: "read output failed", Fatal: true}
	}
	defer actual.Close()
	expected, err := os.Open(request.AnswerPath)
	if err != nil {
		return Outcome{Message: "read answer failed", Fatal: true}
	}
	defer expected.Close()
	if trailingEqual(actual, expected) {
		return Outcome{Accepted: true, Score: 100}
	}
	return Outcome{Message: "output differs", Score: 0}
}

// testlib runs the compiled checker with the testlib argument convention:
// argv = [input, answer, output]; exit 0 accepts (stdout may carry "points"),
// exit 1/2 reject, anything else is a checker failure.
func (e Evaluator) testlib(ctx context.Context, request FileRequest) Outcome {
	if e.Runner == nil || request.ExecutablePath == "" {
		return Outcome{Message: "testlib checker is not configured", Fatal: true}
	}
	dir, err := os.MkdirTemp(request.WorkDir, "checker-run-")
	if err != nil {
		return Outcome{Message: "create checker workspace failed", Fatal: true}
	}
	defer os.RemoveAll(dir)
	if err := os.Chmod(dir, 0777); err != nil {
		return Outcome{Message: "prepare checker workspace failed", Fatal: true}
	}
	stdout := filepath.Join(dir, "checker.stdout")
	stderr := filepath.Join(dir, "checker.stderr")
	// The checker binary lives in its compile workspace; both it and the case
	// files must be visible inside the sandbox.
	mounts := []sandbox.Mount{{Host: request.PrivateDir, Container: request.PrivateDir}}
	if executableDir := filepath.Dir(request.ExecutablePath); executableDir != request.PrivateDir {
		mounts = append(mounts, sandbox.Mount{Host: executableDir, Container: executableDir, ReadOnly: true})
	}
	if actualDir := filepath.Dir(request.ActualPath); actualDir != request.PrivateDir {
		mounts = append(mounts, sandbox.Mount{Host: actualDir, Container: actualDir, ReadOnly: true})
	}
	result := e.Runner.Run(ctx, sandbox.Command{
		Program: request.ExecutablePath,
		// testlib checkers receive [input, output, answer]: inf, ouf, ans.
		Args: []string{request.InputPath, request.ActualPath, request.AnswerPath},
		Dir:     dir,
		Limits: sandbox.Limits{
			Wall: checkerTime(request.Limits), CPU: checkerTime(request.Limits),
			MemoryBytes: maxI64(request.Limits.Memory(), int64(256<<20)), OutputBytes: 1 << 20, Processes: 16,
		},
		StdoutPath: stdout, StderrPath: stderr, Stdin: []byte{},
		Mounts: mounts, Env: []string{"PATH=/usr/bin:/bin"},
	})
	message := sanitizeMessage(string(readBounded(stdout, 4096)))
	if message == "" {
		message = sanitizeMessage(string(readBounded(stderr, 4096)))
	}
	switch {
	case result.SandboxError:
		return Outcome{Message: "checker sandbox failed", Fatal: true}
	case result.TimedOut:
		return Outcome{Message: "checker time limit exceeded", Fatal: true}
	case result.OutputLimit:
		return Outcome{Message: "checker output limit exceeded", Fatal: true}
	case result.ExitCode == ExitOk:
		score, pointsMessage, _ := ParseTestlibPoints(readBounded(stdout, 4096))
		if pointsMessage != "" {
			message = pointsMessage
		}
		return Outcome{Accepted: true, Score: score, Message: message}
	case isWrongAnswerExit(result.ExitCode):
		return Outcome{Score: 0, Message: message}
	default:
		if score, pointsMessage, found := PointsOutcome(readBounded(stdout, 4096), readBounded(stderr, 4096)); found {
			if pointsMessage != "" {
				message = pointsMessage
			}
			return Outcome{Accepted: true, Score: score, Message: message}
		}
		return Outcome{Message: message, Fatal: true}
	}
}

// ParseTestlibPoints reads the optional "points <n> [<max>]" line a testlib
// program emits for partial credit. Scores are normalized to 0..100; ok
// reports whether a points line was present at all.
func ParseTestlibPoints(stdout []byte) (int, string, bool) {
	scanner := bufio.NewScanner(bytes.NewReader(stdout))
	message := strings.Builder{}
	for scanner.Scan() {
		line := scanner.Text()
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "points" {
			points, err := strconv.ParseFloat(fields[1], 64)
			if err != nil || points < 0 {
				continue
			}
			maximum := 100.0
			if len(fields) >= 3 {
				if parsed, err := strconv.ParseFloat(fields[2], 64); err == nil && parsed > 0 {
					maximum = parsed
				}
			}
			percent := points / maximum * 100
			if percent > 100 {
				percent = 100
			}
			return int(percent + 0.5), sanitizeMessage(message.String()), true
		}
		message.WriteString(line)
		message.WriteString("\n")
	}
	return 100, sanitizeMessage(message.String()), false
}

func checkerTime(limits judge.Limits) time.Duration {
	limit := limits.CPU()
	if wall := limits.Wall(); wall > limit {
		limit = wall
	}
	if limit < 5*time.Second {
		limit = 5 * time.Second
	}
	if limit > 30*time.Second {
		limit = 30 * time.Second
	}
	return limit
}

func maxI64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func sanitizeMessage(value string) string {
	if len(value) > 4096 {
		value = value[:4096]
	}
	return strings.TrimSpace(value)
}

func readBounded(path string, limit int64) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	data := make([]byte, limit+1)
	n, _ := io.ReadFull(f, data)
	if int64(n) > limit {
		n = int(limit)
	}
	return data[:n]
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
		if err == io.EOF || rightErr == io.EOF {
			return true, nil
		}
	}
}

// trailingEqual compares with per-line trailing whitespace stripped and
// trailing blank lines ignored.
func trailingEqual(actual, expected *os.File) bool {
	leftLines, leftErr := normalizedLines(actual)
	rightLines, rightErr := normalizedLines(expected)
	if leftErr != nil || rightErr != nil {
		return false
	}
	if len(leftLines) != len(rightLines) {
		return false
	}
	for i := range leftLines {
		if leftLines[i] != rightLines[i] {
			return false
		}
	}
	return true
}

func normalizedLines(file *os.File) ([]string, error) {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
	lines := make([]string, 0, 16)
	for scanner.Scan() {
		lines = append(lines, strings.TrimRight(scanner.Text(), " \t\r"))
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines, nil
}

func tokenFiles(request FileRequest) Outcome {
	actual, err := os.Open(request.ActualPath)
	if err != nil {
		return Outcome{Message: "read output failed", Fatal: true}
	}
	defer actual.Close()
	expected, err := os.Open(request.AnswerPath)
	if err != nil {
		return Outcome{Message: "read answer failed", Fatal: true}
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
		return Outcome{Message: "read answer failed", Fatal: true}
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

func remainingTokens(reader *bufio.Reader) (int64, error) {
	count := int64(0)
	for {
		_, eof, err := nextToken(reader)
		if err != nil {
			return 0, err
		}
		if eof {
			return count, nil
		}
		count++
	}
}

func nextToken(reader *bufio.Reader) (string, bool, error) {
	builder := strings.Builder{}
	sawToken := false
	for {
		ch, _, err := reader.ReadRune()
		if err == io.EOF {
			if sawToken {
				return builder.String(), false, nil
			}
			return "", true, nil
		}
		if err != nil {
			return "", false, err
		}
		if isSpaceRune(ch) {
			if sawToken {
				return builder.String(), false, nil
			}
			continue
		}
		sawToken = true
		builder.WriteRune(ch)
	}
}

func isSpaceRune(ch rune) bool {
	switch ch {
	case ' ', '\t', '\n', '\r', '\v', '\f':
		return true
	}
	return false
}
