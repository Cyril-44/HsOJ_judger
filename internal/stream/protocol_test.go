package stream

import (
	"testing"
	"time"

	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/redis/go-redis/v9"
)

const validV2Job = `{"schema_version":2,"message_type":"judge.job","payload":{"job_id":"j1","submission_id":"s1","revision_no":1,"run_id":"r1","attempt":1,"problem_id":"p1","problem_type":"output_only","source":{"transfer_kind":"temp_file","path":"answer.txt","sha256":"0000000000000000000000000000000000000000000000000000000000000000","size_bytes":0},"transfer":{"kind":"temp_directory","root_path":"/tmp/problem/s1/1"},"tests":[{"case_id":"t1","expected_output":{"transfer_kind":"temp_file","path":"expected.txt","sha256":"0000000000000000000000000000000000000000000000000000000000000000","size_bytes":0}}]}}`

func TestParseJobV2(t *testing.T) {
	job, err := ParseJob(Message{ID: "1", Body: []byte(validV2Job)})
	if err != nil {
		t.Fatal(err)
	}
	if job.JobID != "j1" || job.ProblemType != "output_only" {
		t.Fatalf("unexpected job: %+v", job)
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
			"schema_version": "2",
			"message_type":   "judge.job",
			"payload":        `{"job_id":"j1","submission_id":"s1","revision_no":1,"run_id":"r1","attempt":1,"problem_id":"p1","problem_type":"output_only","source":{"transfer_kind":"temp_file","path":"answer.txt","sha256":"0000000000000000000000000000000000000000000000000000000000000000","size_bytes":0},"transfer":{"kind":"temp_directory","root_path":"/tmp/problem/s1/1"},"tests":[{"case_id":"t1","expected_output":{"transfer_kind":"temp_file","path":"expected.txt","sha256":"0000000000000000000000000000000000000000000000000000000000000000","size_bytes":0}}]}`,
		},
	})
	job, err := ParseJob(message)
	if err != nil {
		t.Fatal(err)
	}
	if job.JobID != "j1" || message.Headers["schema_version"] != "2" {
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
		}},
	}
	data, err := EncodeResult(result)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseResult(data)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.JobID != result.JobID || parsed.CaseResults[0].CaseNo != 1 {
		t.Fatalf("parsed=%+v", parsed)
	}
}
