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
		Group: test.Group, Verdict: verdict, Score: clampScore(score), Message: message,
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
		ProblemID: job.ProblemID, Verdict: verdict, Score: weightedScore(job, cases), CaseCount: len(cases),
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

func weightedScore(job judge.Job, cases []judge.CaseResult) int {
	if len(cases) == 0 {
		return 0
	}
	acceptedWeight := make(map[string]float64)
	totalWeight := make(map[string]float64)
	for i, item := range cases {
		group := item.Group
		if group == "" {
			group = job.Tests[i].CaseID
		}
		weight := job.Tests[i].Weight
		if weight <= 0 {
			weight = 1
		}
		totalWeight[group] += weight
		if item.Verdict == judge.VerdictAccepted {
			acceptedWeight[group] += weight
		}
	}
	var earned, total float64
	for group, weight := range totalWeight {
		total += weight
		if acceptedWeight[group] == weight {
			earned += weight
		}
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

func executionOrder(tests []judge.TestCase) []int {
	state := make([]uint8, len(tests))
	index := make(map[string]int, len(tests))
	for i, test := range tests {
		index[test.CaseID] = i
	}
	order := make([]int, 0, len(tests))
	var visit func(int)
	visit = func(i int) {
		if state[i] != 0 {
			return
		}
		state[i] = 1
		for _, dependency := range tests[i].DependsOn {
			visit(index[dependency])
		}
		state[i] = 2
		order = append(order, i)
	}
	for i := range tests {
		visit(i)
	}
	return order
}

func loadObject(request Request, ref judge.ObjectRef, destination string) error {
	if err := request.Loader.Load(request.Context, request.Job.Transfer, ref, destination); err != nil {
		if errors.Is(err, object.ErrPath) {
			return object.ErrPath
		}
		if errors.Is(err, object.ErrChecksum) || errors.Is(err, object.ErrSize) {
			return object.ErrChecksum
		}
		return errFatalObject
	}
	return nil
}

func copyFile(source, destination string, mode os.FileMode) error {
	in, err := os.Open(source)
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
	out, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func fileHash(path string) (string, error) {
	f, err := os.Open(path)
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
	f, err := os.Open(path)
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
	f, err := os.Open(path)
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
