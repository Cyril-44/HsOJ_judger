package stream

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/redis/go-redis/v9"
)

const validV3Job = `{"job_id":"j1","submission_id":"s1","run_id":"r1","attempt":1,"problem_id":"p1","problem_type":"output_only","storage":{"kind":"minio","endpoint":"objects.test:9000","bucket":"hs-oj"},"files":[{"id":"11111111-0000-4000-8000-000000000001","kind":"source","object_key":"11111111-0000-4000-8000-000000000001","sha256":"0000000000000000000000000000000000000000000000000000000000000000","bytes":0},{"id":"22222222-0000-4000-8000-000000000002","kind":"answer","object_key":"22222222-0000-4000-8000-000000000002","sha256":"0000000000000000000000000000000000000000000000000000000000000000","bytes":0}],"sources":[{"role":"main","file_id":"11111111-0000-4000-8000-000000000001"}],"tests":[{"case_id":"t1","answer":"22222222-0000-4000-8000-000000000002"}]}`

func TestParseJobV3(t *testing.T) {
	job, err := ParseJob(Message{ID: "1", Body: []byte(`{"schema_version":3,"message_type":"judge.job","payload":` + validV3Job + `}`)})
	if err != nil {
		t.Fatal(err)
	}
	if job.JobID != "j1" || job.ProblemType != "output_only" {
		t.Fatalf("unexpected job: %+v", job)
	}
}

func TestProtocolRejectsAllTrailingJSONAndEmptyRedisRecords(t *testing.T) {
	body := `{"schema_version":3,"message_type":"judge.job","payload":` + validV3Job + `}`
	for _, suffix := range []string{"]", "}", "{}", "null"} {
		if _, err := ParseJob(Message{Body: []byte(body + suffix)}); err == nil {
			t.Fatalf("accepted trailing %q", suffix)
		}
	}
	result := judge.JobResult{JobID: "j", RunID: "r", Attempt: 1, Verdict: judge.VerdictSystemError, StartedAt: time.Now(), FinishedAt: time.Now()}
	encoded, err := EncodeResult(result)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseResult(append(encoded, ']')); err == nil {
		t.Fatal("accepted trailing result data")
	}
	if _, err := ParseJob(redisMessage(redis.XMessage{ID: "1-1"})); err == nil {
		t.Fatal("accepted empty Redis record")
	}
}

func TestParseJobRejectsV1(t *testing.T) {
	message := Message{Body: []byte(`{"version":"1","type":"judge","job":{"id":"j1"}}`)}
	if _, err := ParseJob(message); err == nil {
		t.Fatal("v1 envelope was accepted")
	}
}

func TestRedisMessageRebuildsEnvelope(t *testing.T) {
	message := redisMessage(redis.XMessage{
		ID: "1-1",
		Values: map[string]any{
			"schema_version": "3",
			"message_type":   "judge.job",
			"payload":        validV3Job,
		},
	})
	job, err := ParseJob(message)
	if err != nil {
		t.Fatal(err)
	}
	if job.JobID != "j1" || message.Headers["schema_version"] != "3" {
		t.Fatalf("job=%+v headers=%v", job, message.Headers)
	}
}

func TestEncodeAndParseResultEnvelope(t *testing.T) {
	result := judge.JobResult{
		JobID: "j1", RunID: "r1", Attempt: 1, Verdict: judge.VerdictAccepted, Score: 100,
		CaseCount: 1, TotalTimeMS: 3, PeakMemoryKB: 2,
		StartedAt: time.Unix(1, 0).UTC(), FinishedAt: time.Unix(2, 0).UTC(),
		CaseResults: []judge.CaseResult{{
			JobID: "j1", RunID: "r1", CaseID: "c1", CaseNo: 1,
			Verdict: judge.VerdictAccepted, Score: 100, TimeMS: 3, MemoryKB: 2,
			OutputFile: &judge.ArtifactRef{ID: "00000000-0000-4000-8000-000000000001", Bytes: 4, SHA256: strings.Repeat("a", 64)},
		}},
	}
	data, err := EncodeResult(result)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"schema_version":4`) {
		t.Fatalf("result envelope is not version 4: %s", data)
	}
	var envelope map[string]any
	if err := json.Unmarshal(data, &envelope); err != nil {
		t.Fatal(err)
	}
	casePayload := envelope["payload"].(map[string]any)["case_results"].([]any)[0].(map[string]any)
	if casePayload["output_file"] == nil || casePayload["output"] != nil || casePayload["feed"] != nil || casePayload["stderr"] != nil {
		t.Fatalf("result did not use artifact-only output fields: %s", data)
	}
	if _, err := ParseResult([]byte(strings.Replace(string(data), `"schema_version":4`, `"schema_version":3`, 1))); err == nil {
		t.Fatal("accepted a v3 terminal result")
	}
	parsed, err := ParseResult(data)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.JobID != result.JobID || parsed.CaseResults[0].CaseNo != 1 {
		t.Fatalf("parsed=%+v", parsed)
	}
}

func TestProtocolSchemaMatchesArtifactV4WireContract(t *testing.T) {
	data, err := os.ReadFile("../../api/judge-protocol.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		OneOf []struct {
			Properties map[string]struct {
				Const any `json:"const"`
			} `json:"properties"`
		} `json:"oneOf"`
		Definitions map[string]struct {
			Properties map[string]json.RawMessage `json:"properties"`
		} `json:"definitions"`
	}
	if err := json.Unmarshal(data, &schema); err != nil {
		t.Fatal(err)
	}
	versions := map[string]any{}
	for _, envelope := range schema.OneOf {
		kind := envelope.Properties["message_type"].Const
		versions[kind.(string)] = envelope.Properties["schema_version"].Const
	}
	if versions[judge.MessageTypeJob] != "3" || versions[judge.MessageTypeJobProgress] != "3" || versions[judge.MessageTypeJobResult] != "4" {
		t.Fatalf("unexpected protocol schema versions: %v", versions)
	}
	caseProps := schema.Definitions["case_result"].Properties
	for _, legacy := range []string{"output", "feed", "stage_a_output", "stderr"} {
		if _, exists := caseProps[legacy]; exists {
			t.Errorf("legacy inline result property %q remains in schema", legacy)
		}
	}
	resultProps := schema.Definitions["job_result"].Properties
	if _, exists := resultProps["compile_error"]; exists {
		t.Error("inline compile_error remains in result schema")
	}
	if _, exists := resultProps["compile_file"]; !exists {
		t.Error("compile_file is missing from result schema")
	}
}

func TestParseJobIdentity(t *testing.T) {
	id := ParseJobIdentity([]byte(`{"job_id":"j1","run_id":"r1","attempt":2,"limits":{}}`))
	if !id.Valid() || id.JobID != "j1" || id.Attempt != 2 {
		t.Fatalf("identity=%+v", id)
	}
	// double-envelope shape: identity lives in the inner payload
	id = ParseJobIdentity([]byte(`{"schema_version":3,"message_type":"judge.job","payload":{"job_id":"j2","run_id":"r2","attempt":1}}`))
	if !id.Valid() || id.JobID != "j2" {
		t.Fatalf("identity=%+v", id)
	}
	// garbage: no identity anywhere
	if id := ParseJobIdentity([]byte(`not json`)); id.Valid() {
		t.Fatal("garbage produced a valid identity")
	}
	// missing attempt defaults to 1 so the API still gets an answer
	id = ParseJobIdentity([]byte(`{"job_id":"j3","run_id":"r3"}`))
	if !id.Valid() || id.Attempt != 1 {
		t.Fatalf("identity=%+v", id)
	}
}

func TestParseJobIdentityStringPayload(t *testing.T) {
	// redisMessage re-embeds string payloads verbatim: the inner job arrives
	// as a JSON string, not an object.
	body := `{"schema_version":3,"message_type":"judge.job","payload":"{\"job_id\":\"j4\",\"run_id\":\"r4\",\"attempt\":1}"}`
	id := ParseJobIdentity([]byte(body))
	if !id.Valid() || id.JobID != "j4" {
		t.Fatalf("identity=%+v", id)
	}
}
