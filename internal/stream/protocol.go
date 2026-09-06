package stream

import (
	"encoding/json"
	"fmt"

	"github.com/cyril/HsOJ_judger/internal/job"
)

type Envelope struct {
	Version string          `json:"version,omitempty"`
	Type    string          `json:"type,omitempty"`
	Job     json.RawMessage `json:"job"`
}

func ParseJob(message Message) (job.Job, error) {
	if len(message.Body) == 0 {
		return job.Job{}, fmt.Errorf("message %q has empty body", message.ID)
	}
	var envelope Envelope
	if err := json.Unmarshal(message.Body, &envelope); err == nil && len(envelope.Job) > 0 {
		return job.Parse(envelope.Job)
	}
	return job.Parse(message.Body)
}

func EncodeJob(j job.Job) ([]byte, error) { return json.Marshal(j) }
