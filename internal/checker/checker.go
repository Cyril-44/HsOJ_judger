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
	"github.com/cyril/HsOJ_judger/internal/safefile"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
	"golang.org/x/sys/unix"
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
	CPU        int
	HasCPU     bool
	InputPath  string
	AnswerPath string
	ActualPath string
	WorkDir    string
	PrivateDir string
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
		return defaultFiles(ctx, request)
	case KindToken:
		return tokenFiles(ctx, request)
	case KindTestlib:
		return e.testlib(ctx, request)
	default:
		return Outcome{Message: "unsupported checker", Fatal: true}
	}
}

// openTrustedRegular opens a worker-verified regular file (such as a cached
// read-only input or answer blob) while still blocking symlinks and special
// files. Unlike safefile.Open, it permits link counts > 1 for shared cache entries.
func openTrustedRegular(path string) (*os.File, os.FileMode, error) {
	how := &unix.OpenHow{
		Flags:   uint64(os.O_RDONLY | unix.O_CLOEXEC | unix.O_NONBLOCK | unix.O_NOFOLLOW),
		Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	}
	fd, err := unix.Openat2(unix.AT_FDCWD, path, how)
	if err != nil {
		return nil, 0, &os.PathError{Op: "open trusted file", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = f.Close()
		return nil, 0, fmt.Errorf("trusted file must be a regular file")
	}
	return f, os.FileMode(stat.Mode & 0777), nil
}

// defaultFiles compares ignoring trailing whitespace on each line and trailing
// newlines, which is the v3 default grading policy.
func defaultFiles(ctx context.Context, request FileRequest) Outcome {
	actual, err := safefile.Open(request.ActualPath)
	if err != nil {
		return Outcome{Message: "read output failed", Fatal: true}
	}
	defer actual.Close()
	expected, _, err := openTrustedRegular(request.AnswerPath)
	if err != nil {
		return Outcome{Message: "read answer failed", Fatal: true}
	}
	defer expected.Close()
	line, word, equal, err := compareDefault(ctx, actual, expected)
	if err != nil {
		return Outcome{Message: "read checker input failed", Fatal: true}
	}
	if equal {
		return Outcome{Accepted: true, Score: 100, Message: "output and answer are identical."}
	}
	return Outcome{Message: fmt.Sprintf("wrong answer on line %d, word %d.", line, word), Score: 0}
}

// testlib runs the compiled checker with the testlib argument convention:
// argv = [input, output, answer]; exit 0 accepts (stdout may carry "points"),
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
	// Captured stdout and file-IO output are private to the worker (umask
	// 0077). The checker uses a separate sandbox UID, so explicitly grant
	// read access to its three regular files before mounting them read-only.
	// Their private host ancestors remain inaccessible to other host users.
	actualFile, err := safefile.Open(request.ActualPath)
	if err != nil {
		return Outcome{Message: "prepare checker files failed", Fatal: true}
	}
	err = actualFile.Chmod(0644)
	closeErr := actualFile.Close()
	if err != nil || closeErr != nil {
		return Outcome{Message: "prepare checker files failed", Fatal: true}
	}
	for _, path := range []string{request.InputPath, request.AnswerPath} {
		file, perm, err := openTrustedRegular(path)
		if err != nil {
			return Outcome{Message: "prepare checker files failed", Fatal: true}
		}
		var chmodErr error
		if perm&0004 == 0 {
			chmodErr = file.Chmod(0644)
		}
		closeErr := file.Close()
		if chmodErr != nil || closeErr != nil {
			return Outcome{Message: "prepare checker files failed", Fatal: true}
		}
	}
	stdout := filepath.Join(dir, "checker.stdout")
	stderr := filepath.Join(dir, "checker.stderr")
	// Expose each unique parent directory read-only so cached 0444 input/answer
	// blobs and the case output are visible without copying into a shared dir.
	var mounts []sandbox.Mount
	seenDirs := make(map[string]bool, 5)
	addReadOnlyDir := func(hostDir string) {
		if hostDir == "" || hostDir == "." || seenDirs[hostDir] {
			return
		}
		seenDirs[hostDir] = true
		mounts = append(mounts, sandbox.Mount{Host: hostDir, Container: hostDir, ReadOnly: true})
	}
	addReadOnlyDir(request.PrivateDir)
	addReadOnlyDir(filepath.Dir(request.InputPath))
	addReadOnlyDir(filepath.Dir(request.ActualPath))
	addReadOnlyDir(filepath.Dir(request.AnswerPath))
	addReadOnlyDir(filepath.Dir(request.ExecutablePath))
	result := e.Runner.Run(ctx, sandbox.Command{
		Program: request.ExecutablePath,
		CPU:     request.CPU, HasCPU: request.HasCPU,
		// testlib checkers receive [input, output, answer]: inf, ouf, ans.
		Args: []string{request.InputPath, request.ActualPath, request.AnswerPath},
		Dir:  dir,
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
	f, err := safefile.Open(path)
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

// compareDefault preserves the default checker's line-oriented byte comparison
// while reporting the first differing physical line and token ordinal.
func compareDefault(ctx context.Context, actual, expected *os.File) (line, word int64, equal bool, err error) {
	left, right := newExtentReader(ctx, actual), newExtentReader(ctx, expected)
	comparator := newRangeComparator(ctx, actual, expected)
	var surplusBlankLine int64
	for line = 1; ; line++ {
		a, ae, err := left.line()
		if err != nil {
			return 0, 0, false, err
		}
		b, be, err := right.line()
		if err != nil {
			return 0, 0, false, err
		}
		if ae && be {
			return 0, 0, true, nil
		}
		if ae || be {
			// A surplus empty or whitespace-only line is ignored only when it
			// is trailing. Remember the first one until EOF confirms it is
			// trailing; later content makes that blank line the first mismatch.
			if ae && b.size == 0 || be && a.size == 0 {
				if surplusBlankLine == 0 {
					surplusBlankLine = line
				}
				continue
			}
			if surplusBlankLine != 0 {
				return surplusBlankLine, 1, false, nil
			}
			return line, 1, false, nil
		}
		offset, same, err := comparator.firstDifference(a, b)
		if err != nil {
			return 0, 0, false, err
		}
		if !same {
			wordA, err := comparator.wordOrdinal(actual, a, offset)
			if err != nil {
				return 0, 0, false, err
			}
			wordB, err := comparator.wordOrdinal(expected, b, offset)
			if err != nil {
				return 0, 0, false, err
			}
			word = min(wordA, wordB)
			if word < 1 {
				word = 1
			}
			return line, word, false, nil
		}
	}
}

type extent struct{ start, size int64 }
type extentReader struct {
	ctx    context.Context
	reader *bufio.Reader
	offset int64
}

func newExtentReader(ctx context.Context, file *os.File) *extentReader {
	return &extentReader{ctx: ctx, reader: bufio.NewReaderSize(io.NewSectionReader(file, 0, 1<<63-1), 64<<10)}
}
func (r *extentReader) line() (extent, bool, error) {
	result := extent{start: r.offset}
	saw := false
	var contentSize, trailingWhitespace int64
	for {
		if err := r.ctx.Err(); err != nil {
			return result, false, err
		}
		data, err := r.reader.ReadSlice('\n')
		newline := len(data) > 0 && data[len(data)-1] == '\n'
		content := data
		if newline {
			content = content[:len(content)-1]
		}
		for _, ch := range content {
			if ch == ' ' || ch == '\t' || ch == '\r' {
				trailingWhitespace++
				continue
			}
			contentSize += trailingWhitespace + 1
			trailingWhitespace = 0
		}
		r.offset += int64(len(data))
		saw = saw || len(data) > 0
		if newline || err == io.EOF {
			result.size = contentSize
			return result, !saw, nil
		}
		if err != nil && err != bufio.ErrBufferFull {
			return result, false, err
		}
	}
}
func (r *extentReader) token() (extent, bool, error) {
	var result extent
	saw := false
	for {
		if r.offset&65535 == 0 {
			if err := r.ctx.Err(); err != nil {
				return result, false, err
			}
		}
		ch, err := r.reader.ReadByte()
		if err == io.EOF {
			return result, !saw, nil
		}
		if err != nil {
			return result, false, err
		}
		r.offset++
		if isSpaceRune(rune(ch)) {
			if saw {
				return result, false, nil
			}
			continue
		}
		if !saw {
			result.start = r.offset - 1
			saw = true
		}
		result.size++
	}
}

func tokenFiles(ctx context.Context, request FileRequest) Outcome {
	actual, err := safefile.Open(request.ActualPath)
	if err != nil {
		return Outcome{Message: "read output failed", Fatal: true}
	}
	defer actual.Close()
	expected, _, err := openTrustedRegular(request.AnswerPath)
	if err != nil {
		return Outcome{Message: "read answer failed", Fatal: true}
	}
	defer expected.Close()
	actualCount, actualTokenErr := countTokens(newExtentReader(ctx, actual))
	expectedCount, expectedTokenErr := countTokens(newExtentReader(ctx, expected))
	if actualTokenErr != nil || expectedTokenErr != nil {
		return Outcome{Message: "read checker input failed", Fatal: true}
	}
	if actualCount != expectedCount {
		return Outcome{Message: fmt.Sprintf("expected %d tokens, got %d", expectedCount, actualCount)}
	}
	left, right := newExtentReader(ctx, actual), newExtentReader(ctx, expected)
	comparator := newRangeComparator(ctx, actual, expected)
	for i := int64(1); i <= actualCount; i++ {
		a, ae, err := left.token()
		if err != nil || ae {
			return Outcome{Message: "read output failed", Fatal: true}
		}
		b, be, err := right.token()
		if err != nil || be {
			return Outcome{Message: "read answer failed", Fatal: true}
		}
		if a.size != b.size {
			return Outcome{Message: fmt.Sprintf("token %d differs", i)}
		}
		equal, err := comparator.equal(a, b)
		if err != nil {
			return Outcome{Message: "read checker input failed", Fatal: true}
		}
		if !equal {
			return Outcome{Message: fmt.Sprintf("token %d differs", i)}
		}
	}
	return Outcome{Accepted: true, Score: 100}
}
func countTokens(reader *extentReader) (int64, error) {
	var count int64
	for {
		_, eof, err := reader.token()
		if err != nil {
			return 0, err
		}
		if eof {
			return count, nil
		}
		count++
	}
}

func isSpaceRune(ch rune) bool {
	switch ch {
	case ' ', '\t', '\n', '\r', '\v', '\f':
		return true
	}
	return false
}

// Reuse comparison buffers across all lines/tokens; allocating per item makes
// short-line output an allocation/GC denial of service even with bounded heap.
type rangeComparator struct {
	ctx         context.Context
	left, right *os.File
	a, b        []byte
}

func newRangeComparator(ctx context.Context, left, right *os.File) *rangeComparator {
	return &rangeComparator{ctx: ctx, left: left, right: right, a: make([]byte, 64<<10), b: make([]byte, 64<<10)}
}
func (c *rangeComparator) equal(a, b extent) (bool, error) {
	for offset := int64(0); offset < a.size; {
		if err := c.ctx.Err(); err != nil {
			return false, err
		}
		size := min(int64(len(c.a)), a.size-offset)
		n, err := c.left.ReadAt(c.a[:size], a.start+offset)
		if err != nil {
			return false, err
		}
		m, err := c.right.ReadAt(c.b[:size], b.start+offset)
		if err != nil {
			return false, err
		}
		if n != m || !bytes.Equal(c.a[:n], c.b[:m]) {
			return false, nil
		}
		offset += int64(n)
	}
	return true, nil
}

func (c *rangeComparator) firstDifference(a, b extent) (int64, bool, error) {
	limit := min(a.size, b.size)
	for offset := int64(0); offset < limit; {
		if err := c.ctx.Err(); err != nil {
			return 0, false, err
		}
		size := min(int64(len(c.a)), limit-offset)
		n, err := c.left.ReadAt(c.a[:size], a.start+offset)
		if err != nil {
			return 0, false, err
		}
		m, err := c.right.ReadAt(c.b[:size], b.start+offset)
		if err != nil {
			return 0, false, err
		}
		if n != m {
			return 0, false, io.ErrUnexpectedEOF
		}
		for i := 0; i < n; i++ {
			if c.a[i] != c.b[i] {
				return offset + int64(i), false, nil
			}
		}
		offset += int64(n)
	}
	return limit, a.size == b.size, nil
}

func (c *rangeComparator) wordOrdinal(file *os.File, line extent, position int64) (int64, error) {
	limit := min(position, line.size)
	var words int64
	inWord := false
	for offset := int64(0); offset < limit; {
		if err := c.ctx.Err(); err != nil {
			return 0, err
		}
		size := min(int64(len(c.a)), limit-offset)
		n, err := file.ReadAt(c.a[:size], line.start+offset)
		if err != nil {
			return 0, err
		}
		for _, ch := range c.a[:n] {
			if diagnosticWhitespace(ch) {
				inWord = false
				continue
			}
			if !inWord {
				words++
				inWord = true
			}
		}
		offset += int64(n)
	}
	if position >= line.size {
		return words + 1, nil
	}
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	_, err := file.ReadAt(c.a[:1], line.start+position)
	if err != nil {
		return 0, err
	}
	if diagnosticWhitespace(c.a[0]) || !inWord {
		return words + 1, nil
	}
	return words, nil
}

func diagnosticWhitespace(ch byte) bool {
	switch ch {
	case ' ', '\t', '\r', '\v', '\f':
		return true
	default:
		return false
	}
}
