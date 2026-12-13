package stream

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/cyril/HsOJ_judger/internal/judge"
)

type Envelope struct {
	MessageType string          `json:"message_type"`
	Payload     json.RawMessage `json:"payload"`
}

const MaxJobMessageBytes = 16 << 20

func decodeEnvelope(data []byte, want string) (json.RawMessage, error) {
	var envelope Envelope
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&envelope); err != nil {
		return nil, fmt.Errorf("invalid envelope: %w", err)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return nil, errors.New("trailing envelope data")
	}
	if envelope.MessageType != want {
		return nil, fmt.Errorf("unexpected message type %q, want %q", envelope.MessageType, want)
	}
	if len(envelope.Payload) == 0 {
		return nil, errors.New("empty payload")
	}
	return envelope.Payload, nil
}

func ParseJob(message Message) (judge.Job, error) {
	if len(message.Body) > MaxJobMessageBytes {
		return judge.Job{}, errors.New("job envelope exceeds byte limit")
	}
	payload, err := decodeEnvelope(message.Body, judge.MessageTypeJob)
	if err != nil {
		return judge.Job{}, fmt.Errorf("message %q: %w", message.ID, err)
	}
	return judge.Decode(payload)
}

func EncodeResult(result judge.JobResult) ([]byte, error) {
	payload, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	return json.Marshal(Envelope{MessageType: judge.MessageTypeJobResult, Payload: payload})
}

func ParseResult(data []byte) (judge.JobResult, error) {
	payload, err := decodeEnvelope(data, judge.MessageTypeJobResult)
	if err != nil {
		return judge.JobResult{}, err
	}
	var result judge.JobResult
	payloadDecoder := json.NewDecoder(bytes.NewReader(payload))
	payloadDecoder.DisallowUnknownFields()
	if err := payloadDecoder.Decode(&result); err != nil {
		return judge.JobResult{}, err
	}
	if err := payloadDecoder.Decode(new(any)); err != io.EOF {
		return judge.JobResult{}, errors.New("trailing result payload data")
	}
	if err := result.Validate(); err != nil {
		return judge.JobResult{}, err
	}
	return result, nil
}

// JobIdentity is the minimal identity needed to answer an unparseable job.
type JobIdentity struct {
	JobID   string
	RunID   string
	Attempt int
}

// Valid reports whether the identity can back a contract-compliant result.
func (i JobIdentity) Valid() bool {
	return i.JobID != "" && i.RunID != "" && i.Attempt > 0
}

// ParseJobIdentity best-effort extracts job_id/run_id/attempt from a message
// body that failed strict parsing. It tries the body as the job itself and,
// failing that, an inner payload (double-envelope shape). Callers must treat
// !Valid as "cannot answer this message".
func ParseJobIdentity(body []byte) JobIdentity {
	var probe struct {
		JobID   string          `json:"job_id"`
		RunID   string          `json:"run_id"`
		Attempt int             `json:"attempt"`
		Payload json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		return JobIdentity{}
	}
	id := JobIdentity{JobID: probe.JobID, RunID: probe.RunID, Attempt: probe.Attempt}
	if !id.Valid() && len(probe.Payload) > 0 {
		var inner struct {
			JobID   string `json:"job_id"`
			RunID   string `json:"run_id"`
			Attempt int    `json:"attempt"`
		}
		// The payload may be an object or a JSON string wrapping one (the
		// stream layer re-embeds string payloads verbatim).
		if err := json.Unmarshal(probe.Payload, &inner); err != nil {
			var wrapped string
			if err2 := json.Unmarshal(probe.Payload, &wrapped); err2 == nil {
				_ = json.Unmarshal([]byte(wrapped), &inner)
			}
		}
		id = JobIdentity{JobID: inner.JobID, RunID: inner.RunID, Attempt: inner.Attempt}
	}
	if id.Attempt <= 0 {
		// Some producers default attempt; a result still needs a positive one.
		id.Attempt = 1
	}
	return id
}
