package stream

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"

	"github.com/cyril/HsOJ_judger/internal/judge"
)

type Envelope struct {
	SchemaVersion int             `json:"schema_version"`
	MessageType   string          `json:"message_type"`
	Payload       json.RawMessage `json:"payload"`
	// Version/Type/job are intentionally omitted from v2 decoding. They are
	// v1 fields and must not be mixed into the new stream.
}

func ParseJob(message Message) (judge.Job, error) {
	version, messageType, payload, err := parseEnvelope(message)
	if err != nil {
		return judge.Job{}, err
	}
	if version != judge.SchemaVersion {
		return judge.Job{}, fmt.Errorf("message %q has unsupported schema_version %d", message.ID, version)
	}
	if messageType != judge.MessageTypeJob {
		return judge.Job{}, fmt.Errorf("message %q has unsupported message_type %q", message.ID, messageType)
	}
	return judge.Decode(payload)
}

func parseEnvelope(message Message) (int, string, json.RawMessage, error) {
	if len(message.Body) > MaxMessageBytes {
		return 0, "", nil, errors.New("job envelope exceeds byte limit")
	}
	if len(message.Body) == 0 {
		return 0, "", nil, fmt.Errorf("message %q has empty body", message.ID)
	}
	var envelope Envelope
	dec := json.NewDecoder(bytes.NewReader(message.Body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&envelope); err != nil {
		return 0, "", nil, fmt.Errorf("message %q has invalid envelope: %w", message.ID, err)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return 0, "", nil, fmt.Errorf("message %q has trailing envelope data", message.ID)
	}
	if len(envelope.Payload) == 0 {
		return 0, "", nil, fmt.Errorf("message %q has empty payload", message.ID)
	}
	return envelope.SchemaVersion, envelope.MessageType, envelope.Payload, nil
}

func DecodeHeader(message Message, key string) (string, bool) {
	if value, ok := message.Headers[key]; ok {
		return value, true
	}
	var envelope Envelope
	if err := json.Unmarshal(message.Body, &envelope); err == nil {
		switch key {
		case "schema_version":
			return strconv.Itoa(envelope.SchemaVersion), true
		case "message_type":
			return envelope.MessageType, true
		}
	}
	return "", false
}

type ResultEnvelope struct {
	SchemaVersion int             `json:"schema_version"`
	MessageType   string          `json:"message_type"`
	Payload       json.RawMessage `json:"payload"`
}

func EncodeResult(result judge.JobResult) ([]byte, error) {
	payload, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	return json.Marshal(ResultEnvelope{
		SchemaVersion: judge.SchemaVersion, MessageType: judge.MessageTypeJobResult, Payload: payload,
	})
}

const MaxMessageBytes = 16 << 20

func ParseResult(data []byte) (judge.JobResult, error) {
	if len(data) > MaxMessageBytes {
		return judge.JobResult{}, errors.New("result envelope exceeds byte limit")
	}
	var envelope Envelope
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&envelope); err != nil {
		return judge.JobResult{}, err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return judge.JobResult{}, errors.New("trailing result envelope data")
	}
	if envelope.SchemaVersion != judge.SchemaVersion || envelope.MessageType != judge.MessageTypeJobResult {
		return judge.JobResult{}, errors.New("invalid result envelope")
	}
	var result judge.JobResult
	payloadDecoder := json.NewDecoder(bytes.NewReader(envelope.Payload))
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
