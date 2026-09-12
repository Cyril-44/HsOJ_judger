package judge

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestValidateOutputOnlyRejectsInput(t *testing.T) {
	job := validJob(ProblemOutputOnly)
	job.Tests[0].Input = &job.Source
	if err := job.Validate(); err == nil {
		t.Fatal("output-only input was accepted")
	}
}

func TestValidateAcceptsV2TraditionalAndOutputOnly(t *testing.T) {
	if err := validJob(ProblemTraditional).Validate(); err != nil {
		t.Fatalf("traditional: %v", err)
	}
	if err := validJob(ProblemOutputOnly).Validate(); err != nil {
		t.Fatalf("output-only: %v", err)
	}
	if err := validCommunicationJob().Validate(); err != nil {
		t.Fatalf("communication: %v", err)
	}
}

func TestValidateCommunicationRequiresTwoParticipants(t *testing.T) {
	job := validCommunicationJob()
	job.ExecutorConfig = []byte(`{"participants":1,"roles":[{"role":"a","language":"python","source":{"transfer_kind":"temp_file","path":"a.py","sha256":"0000000000000000000000000000000000000000000000000000000000000000","size_bytes":0}}]}`)
	if err := job.Validate(); err == nil {
		t.Fatal("one participant was accepted")
	}
}

func TestResolveTempObjectRejectsTraversal(t *testing.T) {
	job := validJob(ProblemTraditional)
	job.Source.Path = "../escape.txt"
	if _, err := job.ResolveTempObject(job.Source); err == nil {
		t.Fatal("parent traversal was accepted")
	}
	job.Source.Path = "/etc/passwd"
	if _, err := job.ResolveTempObject(job.Source); err == nil {
		t.Fatal("absolute path was accepted")
	}
	job.Source.Path = "a//b.txt"
	if _, err := job.ResolveTempObject(job.Source); err == nil {
		t.Fatal("repeated separator was accepted")
	}
}

func TestResolveTempObjectRejectsSymlink(t *testing.T) {
	root := filepath.Join(os.TempDir(), "problem", "symlink-submission", "1")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(filepath.Join(os.TempDir(), "problem", "symlink-submission"))
	escape := t.TempDir()
	target := filepath.Join(escape, "secret")
	if err := os.WriteFile(target, []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(root, "source.txt")); err != nil {
		t.Fatal(err)
	}
	job := validJob(ProblemTraditional)
	job.SubmissionID = "symlink-submission"
	job.Transfer.RootPath = root
	job.Source.Path = "source.txt"
	if _, err := job.ResolveTempObject(job.Source); err == nil {
		t.Fatal("symlink was accepted")
	}
}

func TestValidateRejectsMismatchedTempRoot(t *testing.T) {
	job := validJob(ProblemTraditional)
	job.Transfer.RootPath = "/tmp/problem/other/1"
	if err := job.Validate(); err == nil {
		t.Fatal("mismatched temp root was accepted")
	}
}

func TestResultValidateChecksOrderAndTotals(t *testing.T) {
	result := JobResult{JobID: "j", RunID: "r", Attempt: 1, Verdict: VerdictAccepted, CaseCount: 2, StartedAt: time.Unix(1, 0), FinishedAt: time.Unix(2, 0), TotalTimeMS: 30, PeakMemoryKB: 20,
		CaseResults: []CaseResult{
			{JobID: "j", RunID: "r", CaseID: "a", CaseNo: 1, Verdict: VerdictAccepted, Score: 100, TimeMS: 10, MemoryKB: 20},
			{JobID: "j", RunID: "r", CaseID: "b", CaseNo: 2, Verdict: VerdictWrongAnswer, TimeMS: 20, MemoryKB: 10},
		}}
	if err := result.Validate(); err != nil {
		t.Fatal(err)
	}
	result.CaseResults[1].CaseNo = 3
	if err := result.Validate(); err == nil {
		t.Fatal("case order was not validated")
	}
}

func validJob(problemType string) Job {
	ref := ObjectRef{
		TransferKind: ObjectTempFile, Path: "source.txt",
		SHA256: "0000000000000000000000000000000000000000000000000000000000000000",
	}
	job := Job{
		JobID: "job", SubmissionID: "s", RevisionNo: 1, RunID: "run", Attempt: 1,
		ProblemID: "p", ProblemType: problemType, Language: "python", Source: ref,
		Transfer: TransferSpec{Kind: TransferTempDirectory, RootPath: "/tmp/problem/s/1"},
	}
	if problemType == ProblemOutputOnly {
		job.Language = ""
		job.Tests = []TestCase{{CaseID: "case", ExpectedOutput: &ref}}
	} else {
		job.Tests = []TestCase{{CaseID: "case", Input: &ref, ExpectedOutput: &ref}}
	}
	return job
}

func validCommunicationJob() Job {
	job := validJob(ProblemCommunication)
	config := CommunicationConfig{
		Participants: 2, Turns: 1, Transport: "pipes", Handshake: "hello", HandshakeTimeoutMs: 1000,
		Roles: []ParticipantSpec{
			{Role: "a", Language: "python", Source: ObjectRef{TransferKind: ObjectTempFile, Path: "a.py", SHA256: zeroSHA}},
			{Role: "b", Language: "python", Source: ObjectRef{TransferKind: ObjectTempFile, Path: "b.py", SHA256: zeroSHA}},
		},
	}
	data, _ := json.Marshal(config)
	job.ExecutorConfig = data
	return job
}

const zeroSHA = "0000000000000000000000000000000000000000000000000000000000000000"

func TestCaseResultArtifactLimits(t *testing.T) {
	result := JobResult{JobID: "j", RunID: "r", Attempt: 1, Verdict: VerdictAccepted, CaseCount: 1,
		StartedAt: time.Unix(1, 0), FinishedAt: time.Unix(2, 0),
		CaseResults: []CaseResult{{JobID: "j", RunID: "r", CaseID: "a", CaseNo: 1,
			Verdict: VerdictAccepted, Score: 100,
			Output: strings.Repeat("x", MaxArtifactBytes), Feed: strings.Repeat("y", MaxArtifactBytes)}}}
	if err := result.Validate(); err != nil {
		t.Fatal(err)
	}
	result.CaseResults[0].Output += "x"
	if err := result.Validate(); err == nil {
		t.Fatal("oversized output artifact was not rejected")
	}
	result.CaseResults[0].Output = "ok"
	result.CaseResults[0].Feed += "y"
	if err := result.Validate(); err == nil {
		t.Fatal("oversized feed artifact was not rejected")
	}
}
