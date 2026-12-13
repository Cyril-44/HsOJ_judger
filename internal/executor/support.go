package executor

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/object"
	"github.com/cyril/HsOJ_judger/internal/safefile"
)

var errFatalObject = errors.New("object transfer failed")
var absolutePathPattern = regexp.MustCompile(`(?:/(?:tmp|var|home|root|oj))(?:/[A-Za-z0-9._@%+=:,{}-]+)*`)

func caseResult(job judge.Job, index int, test judge.TestCase, verdict judge.Verdict, score int) judge.CaseResult {
	message := ""
	switch verdict {
	case judge.VerdictAccepted:
		message = ""
	case judge.VerdictTimeLimit:
		message = "time limit exceeded"
	case judge.VerdictMemoryLimit:
		message = "memory limit exceeded"
	case judge.VerdictOutputLimit:
		message = "output limit exceeded"
	case judge.VerdictRuntimeError:
		message = "runtime error"
	}
	return judge.CaseResult{
		JobID: job.JobID, RunID: job.RunID, CaseID: test.CaseID, CaseNo: index + 1,
		Verdict: verdict, Score: clampScore(score), Message: message,
	}
}

func allCases(job judge.Job, verdict judge.Verdict, message string) []judge.CaseResult {
	result := make([]judge.CaseResult, len(job.Tests))
	for i, test := range job.Tests {
		result[i] = caseResult(job, i, test, verdict, 0)
		result[i].Message = message
	}
	return result
}

func terminalResult(job judge.Job, verdict judge.Verdict, cases []judge.CaseResult, started, finished time.Time) judge.JobResult {
	for i := range cases {
		if cases[i].Verdict == judge.VerdictCompileError || cases[i].Verdict == judge.VerdictSystemError {
			cases[i].CheckerMessage = ""
		}
	}
	total, peak := totals(cases)
	message := ""
	if verdict == judge.VerdictCompileError || verdict == judge.VerdictSystemError {
		for _, item := range cases {
			if item.Verdict == verdict && item.Message != "" {
				message = item.Message
				break
			}
		}
	}
	return judge.JobResult{
		JobID: job.JobID, RunID: job.RunID, Attempt: job.Attempt, SubmissionID: job.SubmissionID,
		ProblemID: job.ProblemID, Verdict: verdict, Score: jobScore(job, cases), CaseCount: len(cases),
		Message: message, CaseResults: cases, TotalTimeMS: total, PeakMemoryKB: peak, StartedAt: started, FinishedAt: finished,
	}
}

func totals(cases []judge.CaseResult) (int64, int64) {
	var total, peak int64
	for _, item := range cases {
		total += item.TimeMS
		if item.MemoryKB > peak {
			peak = item.MemoryKB
		}
	}
	return total, peak
}

// jobScore reports the worker-side percentage total. The API recomputes the
// authoritative points and dependency gating from its pinned snapshot. Here a
// sum group earns the mean of its case percentages, a min group the weakest
// percentage, weighted by case count; dependencies never alter raw case scores.
func jobScore(job judge.Job, cases []judge.CaseResult) int {
	if len(cases) == 0 || len(job.Tests) == 0 {
		return 0
	}
	var earned, total float64
	for _, group := range planGroups(job.Tests) {
		var sum float64
		worst := 100.0
		for _, i := range group.indices {
			percent := float64(cases[i].Score)
			if cases[i].Verdict != judge.VerdictAccepted {
				percent = 0
			}
			sum += percent
			if percent < worst {
				worst = percent
			}
		}
		factor := sum / float64(len(group.indices))
		if group.min {
			factor = worst
		}
		earned += factor * float64(len(group.indices)) / 100
		total += float64(len(group.indices))
	}
	if total == 0 {
		return 0
	}
	return clampScore(int(earned * 100 / total))
}

func clampScore(score int) int {
	if score < 0 {
		return 0
	}
	if score > 100 {
		return 100
	}
	return score
}

var (
	errChecksum = object.ErrChecksum
	errSize     = object.ErrSize
	errPath     = object.ErrPath
)

func copyFile(source, destination string, mode os.FileMode) error {
	return copyFileLimit(source, destination, mode, judge.MaxObjectBytes)
}

func copyFileLimit(source, destination string, mode os.FileMode, limit int64) error {
	in, err := safefile.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	return copyOpenedFileLimit(in, destination, mode, limit)
}

func copyOpenedFileLimit(in *os.File, destination string, mode os.FileMode, limit int64) error {
	info, err := in.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("source is not regular")
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0700); err != nil {
		return err
	}
	out, err := safefile.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	written, copyErr := io.Copy(out, io.LimitReader(in, limit+1))
	if copyErr == nil && written > limit {
		copyErr = errSize
	}
	if copyErr == nil {
		// The worker uses umask 0077. Guest-readable copies must retain their
		// requested mode even though the guest runs under a different UID.
		copyErr = out.Chmod(mode.Perm())
	}
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func fileHash(path string) (string, error) {
	f, err := safefile.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

func boundedFileMessage(path string, limit int64) string {
	if limit <= 0 || limit > 16<<10 {
		limit = 4096
	}
	f, err := safefile.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	data := make([]byte, limit+1)
	n, _ := io.ReadFull(f, data)
	if int64(n) > limit {
		n = int(limit)
	}
	text, _ := wireText(sanitizeMessage(string(data[:n])), int(limit))
	return text
}

// previewCaseFile keeps only a bounded, wire-safe preview of per-case output.
func previewCaseFile(result *judge.CaseResult, kind, path string) {
	if path == "" {
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		return
	}
	storeCasePreview(result, kind, path, info.Size())
}

func storeCasePreview(result *judge.CaseResult, kind, path string, originalBytes int64) {
	preview := previewFile(path, originalBytes)
	switch kind {
	case "output":
		result.OutputPreview = preview
	case "feed":
		result.FeedPreview = preview
	case "stageAOutput":
		result.StageAOutputPreview = preview
	case "stderr":
		result.StderrPreview = preview
	case "checkerOutput":
		result.CheckerOutputPreview = preview
	}
}

func previewFile(path string, size int64) *judge.CaseArtifactPreview {
	const previewLimit = 1024
	f, err := safefile.Open(path)
	if err != nil {
		return &judge.CaseArtifactPreview{Preview: "", Bytes: size, Truncated: size > 0}
	}
	defer f.Close()
	data := make([]byte, previewLimit+4)
	n, _ := io.ReadFull(f, data)
	text := string(data[:n])
	invalidUTF8 := !utf8.Valid(data[:n])
	// Keep control characters out of the JSON preview while retaining line layout.
	text = strings.Map(func(r rune) rune {
		if (r < 0x20 && r != '\n' && r != '\r' && r != '\t') || r == 0x7f {
			return '\uFFFD'
		}
		return r
	}, text)
	text, clipped := wireText(text, previewLimit)
	return &judge.CaseArtifactPreview{Preview: text, Bytes: size, Truncated: size > int64(n) || clipped || invalidUTF8}
}

func storeCheckerMessage(result *judge.CaseResult) {
	if result.CheckerMessage == "" {
		return
	}
	result.CheckerOutputPreview = previewString(result.CheckerMessage)
}

func previewString(value string) *judge.CaseArtifactPreview {
	const previewLimit = 1024
	originalBytes := len(value)
	valid := utf8.ValidString(value)
	value = strings.Map(func(r rune) rune {
		if (r < 0x20 && r != '\n' && r != '\r' && r != '\t') || r == 0x7f {
			return '\uFFFD'
		}
		return r
	}, value)
	value, clipped := wireText(value, previewLimit)
	return &judge.CaseArtifactPreview{Preview: value, Bytes: int64(originalBytes), Truncated: clipped || !valid}
}

// wireText ensures JSON encoding cannot expand invalid UTF-8 beyond the
// byte budget. Runtime transfer files/pipes remain byte-for-byte unchanged.
func wireText(value string, limit int) (string, bool) {
	value = strings.ToValidUTF8(value, "\uFFFD")
	if len(value) <= limit {
		return value, false
	}
	end := limit
	for end > 0 && !utf8.RuneStart(value[end]) {
		end--
	}
	return value[:end], true
}
func trimPartialRune(value string) string { text, _ := wireText(value, len(value)); return text }

func sanitizeMessage(value string) string {
	return strings.TrimSpace(absolutePathPattern.ReplaceAllString(value, "[path]"))
}
