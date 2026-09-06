package result

import "time"

type Status string

const (
	StatusAccepted          Status = "accepted"
	StatusWrongAnswer       Status = "wrong_answer"
	StatusCompileError      Status = "compile_error"
	StatusRuntimeError      Status = "runtime_error"
	StatusTimeLimitExceeded Status = "time_limit_exceeded"
	StatusMemoryLimit       Status = "memory_limit_exceeded"
	StatusOutputLimit       Status = "output_limit_exceeded"
	StatusSystemError       Status = "system_error"
	StatusSkipped           Status = "skipped"
)

type TestResult struct {
	TestID      string        `json:"test_id"`
	Status      Status        `json:"status"`
	Time        time.Duration `json:"time_ns"`
	MemoryBytes int64         `json:"memory_bytes,omitempty"`
	Output      string        `json:"output,omitempty"`
	Error       string        `json:"error,omitempty"`
}

type JobResult struct {
	JobID        string       `json:"job_id"`
	ProblemID    string       `json:"problem_id"`
	Status       Status       `json:"status"`
	Score        int          `json:"score"`
	Tests        []TestResult `json:"tests,omitempty"`
	CompileError string       `json:"compile_error,omitempty"`
	Message      string       `json:"message,omitempty"`
	StartedAt    time.Time    `json:"started_at"`
	FinishedAt   time.Time    `json:"finished_at"`
}

func (r JobResult) Accepted() bool { return r.Status == StatusAccepted }
