package job

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

type ProblemType string

const (
	Standard     ProblemType = "standard"
	SpecialJudge ProblemType = "special_judge"
	OutputOnly   ProblemType = "output_only"
	Interactive  ProblemType = "interactive"
)

type Limits struct {
	CPU         time.Duration `json:"cpu_ms,omitempty"`
	MemoryBytes int64         `json:"memory_bytes,omitempty"`
	OutputBytes int64         `json:"output_bytes,omitempty"`
	Processes   int           `json:"processes,omitempty"`
	Wall        time.Duration `json:"wall_ms,omitempty"`
}

func (l Limits) CPUDuration() time.Duration { return l.CPU * time.Millisecond }
func (l Limits) WallDuration() time.Duration {
	if l.Wall > 0 {
		return l.Wall * time.Millisecond
	}
	return l.CPUDuration() * 2
}

type TestCase struct {
	ID             string `json:"id"`
	Input          string `json:"input"`
	ExpectedOutput string `json:"expected_output,omitempty"`
	AnswerKey      string `json:"answer_key,omitempty"`
}

type CheckerSpec struct {
	Kind    string `json:"kind,omitempty"`
	Command string `json:"command,omitempty"`
}

type Job struct {
	ID          string            `json:"id"`
	ProblemID   string            `json:"problem_id"`
	ProblemType ProblemType       `json:"problem_type,omitempty"`
	Language    string            `json:"language"`
	Source      string            `json:"source"`
	Entrypoint  string            `json:"entrypoint,omitempty"`
	Tests       []TestCase        `json:"tests"`
	Limits      Limits            `json:"limits,omitempty"`
	Checker     CheckerSpec       `json:"checker,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
}

func Parse(data []byte) (Job, error) {
	var j Job
	if err := json.Unmarshal(data, &j); err != nil {
		return j, fmt.Errorf("decode job: %w", err)
	}
	if j.ProblemType == "" {
		j.ProblemType = Standard
	}
	if err := j.Validate(); err != nil {
		return j, err
	}
	return j, nil
}

func (j Job) Validate() error {
	switch {
	case strings.TrimSpace(j.ID) == "":
		return errors.New("job id is required")
	case strings.TrimSpace(j.ProblemID) == "":
		return errors.New("problem_id is required")
	case strings.TrimSpace(j.Language) == "":
		return errors.New("language is required")
	case j.Source == "":
		return errors.New("source is required")
	case len(j.Tests) == 0:
		return errors.New("at least one test is required")
	}
	switch j.ProblemType {
	case "", Standard, SpecialJudge, OutputOnly, Interactive:
	default:
		return fmt.Errorf("unsupported problem_type %q", j.ProblemType)
	}
	for i, t := range j.Tests {
		if strings.TrimSpace(t.ID) == "" {
			return fmt.Errorf("tests[%d].id is required", i)
		}
	}
	return nil
}
