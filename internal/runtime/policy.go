package runtime

import (
	"errors"

	"github.com/cyril/HsOJ_judger/internal/judge"
)

// DefaultMaxMemoryBytes caps the sandbox memory requested by a job or testcase.
const DefaultMaxMemoryBytes int64 = 6 << 30

// resourcePolicy caps host-side staging independently of per-process sandbox
// limits. Queue messages cannot authorize more resources than the operator.
func (s JudgeService) resourcePolicy(job judge.Job) error {
	fileLimit, memoryLimit := s.MaxFileBytes, s.MaxMemoryBytes
	if fileLimit <= 0 {
		fileLimit = 1 << 30
	}
	if memoryLimit <= 0 {
		memoryLimit = DefaultMaxMemoryBytes
	}
	var total int64
	for _, file := range job.Files {
		total += file.Bytes
		if total > fileLimit {
			return errors.New("job file table exceeds worker byte budget")
		}
		code := file.Kind != judge.FileInput && file.Kind != judge.FileAnswer && !(file.Kind == judge.FileSource && job.ProblemType == judge.ProblemOutputOnly)
		if code && file.Bytes > 16<<20 {
			return errors.New("job code artifact exceeds worker byte budget")
		}
	}
	if job.Limits.Memory() > memoryLimit {
		return errors.New("job memory exceeds worker budget")
	}
	for _, test := range job.Tests {
		if test.Limits != nil && test.Limits.Memory() > memoryLimit {
			return errors.New("case memory exceeds worker budget")
		}
	}
	return nil
}
