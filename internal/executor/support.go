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
	total, peak := totals(cases)
	return judge.JobResult{
		JobID: job.JobID, RunID: job.RunID, Attempt: job.Attempt, SubmissionID: job.SubmissionID,
		ProblemID: job.ProblemID, Verdict: verdict, Score: jobScore(job, cases), CaseCount: len(cases),
		CaseResults: cases, TotalTimeMS: total, PeakMemoryKB: peak, StartedAt: started, FinishedAt: finished,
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
// authoritative points from its pinned snapshot; this mirrors it for uniform
// problems: a sum group earns the mean of its case percentages, a min group
// the weakest case percentage, weighted by case count.
func jobScore(job judge.Job, cases []judge.CaseResult) int {
	if len(cases) == 0 || len(job.Tests) == 0 {
		return 0
	}
	var earned, total float64
	for _, group := range planGroups(job.Tests) {
		var sum, worst float64
		for _, i := range group.indices {
			percent := float64(cases[i].Score)
			if cases[i].Verdict != judge.VerdictAccepted {
				percent = 0
			}
			sum += percent
			if worst == 0 || percent < worst {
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
	return sanitizeMessage(string(data[:n]))
}

// artifactText reads up to limit bytes of raw text from path. Unlike
// boundedFileMessage it never sanitizes: contestant output must reach the API
// verbatim. It reports whether the source exceeded the limit.
func artifactText(path string, limit int64) (string, bool) {
	if limit <= 0 {
		limit = judge.MaxArtifactBytes
	}
	f, err := safefile.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	data := make([]byte, limit+1)
	n, _ := io.ReadFull(f, data)
	if int64(n) > limit {
		return trimPartialRune(string(data[:limit])), true
	}
	return string(data[:n]), false
}

func trimPartialRune(value string) string {
	for i := 0; i < utf8.UTFMax-1 && len(value) > 0; i++ {
		if utf8.ValidString(value) {
			break
		}
		value = value[:len(value)-1]
	}
	return value
}

// combinedArtifact concatenates per-participant stdout captures in role order
// into a single artifact within the shared budget.
func combinedArtifact(paths []string) (string, bool) {
	var builder strings.Builder
	budget := int64(judge.MaxArtifactBytes)
	truncated := false
	for i, path := range paths {
		if i > 0 && budget > 0 {
			builder.WriteByte('\n')
			budget--
		}
		if budget <= 0 {
			truncated = true
			break
		}
		text, fileTruncated := artifactText(path, budget)
		builder.WriteString(text)
		budget -= int64(len(text))
		if fileTruncated {
			truncated = true
			break
		}
	}
	return builder.String(), truncated
}

// noteArtifactTruncation flags a truncated artifact in the case message while
// keeping the combined message within the 4096-byte protocol limit.
func noteArtifactTruncation(message, artifact string) string {
	note := artifact + " truncated"
	if message == "" {
		return note
	}
	if strings.Contains(message, note) {
		return message
	}
	joined := message + "; " + note
	if len(joined) > 4096 {
		cut := 4096 - len("; "+note)
		if cut < 0 || cut > len(message) {
			return note
		}
		joined = message[:cut] + "; " + note
	}
	return joined
}

func sanitizeMessage(value string) string {
	return strings.TrimSpace(absolutePathPattern.ReplaceAllString(value, "[path]"))
}

// teeWriter fans a process stream out to a pipe and a capture file; it is how
// case artifacts (output/feed) are recorded without breaking process wiring.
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
