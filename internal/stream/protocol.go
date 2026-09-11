package stream

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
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
	if len(message.Body) == 0 {
		return 0, "", nil, fmt.Errorf("message %q has empty body", message.ID)
	}
	var envelope Envelope
	dec := json.NewDecoder(bytes.NewReader(message.Body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&envelope); err != nil {
		return 0, "", nil, fmt.Errorf("message %q has invalid envelope: %w", message.ID, err)
	}
	if dec.More() {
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

func ParseResult(data []byte) (judge.JobResult, error) {
	var envelope Envelope
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&envelope); err != nil {
		return judge.JobResult{}, err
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
	if payloadDecoder.More() {
		return judge.JobResult{}, errors.New("trailing result payload data")
	}
	if err := result.Validate(); err != nil {
		return judge.JobResult{}, err
	}
	return result, nil
}
