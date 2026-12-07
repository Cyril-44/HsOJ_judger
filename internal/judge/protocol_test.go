package judge

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func uuid(n string) string {
	return (n + "-0000-4000-8000-000000000000")[:36]
}

func storage() StorageSpec {
	return StorageSpec{Kind: StorageMinio, Endpoint: "objects.test:9000", Bucket: "hs-oj"}
}

func entry(id, kind string) FileEntry {
	return FileEntry{ID: uuid(id), Kind: kind, ObjectKey: uuid(id),
		SHA256: "0000000000000000000000000000000000000000000000000000000000000000", Bytes: 10}
}

func validJob(problemType string) Job {
	input := entry("aaaa1111", FileInput)
	answer := entry("bbbb2222", FileAnswer)
	source := entry("cccc3333", FileSource)
	job := Job{
		JobID: "job", SubmissionID: "s", RunID: "run", Attempt: 1,
		ProblemID: "p", ProblemType: problemType, Language: "python",
		Storage: storage(), Files: []FileEntry{source, input, answer},
		Sources: []SourceSpec{{Role: RoleMain, FileID: source.ID}},
		Tests:   []TestCase{{CaseID: "case", Input: input.ID, Answer: answer.ID}},
	}
	switch problemType {
	case ProblemOutputOnly:
		job.Sources = nil
		job.Tests[0].Submission = source.ID
	case ProblemInteractive:
		interactor := entry("dddd4444", FileInteractor)
		job.Files = append(job.Files, interactor)
		job.Config.Interactor = &FileRef{FileID: interactor.ID}
	case ProblemCommunication:
		interactor := entry("dddd4444", FileInteractor)
		partner := entry("eeee5555", FileSource)
		job.Files = append(job.Files, interactor, partner)
		job.Sources = append(job.Sources, SourceSpec{Role: RolePartner, FileID: partner.ID})
		job.Config.Interactor = &FileRef{FileID: interactor.ID}
		job.Config.Communication = &CommunicationConfig{Mode: CommunicationDualSource}
	}
	return job
}

func TestValidateAcceptsAllProblemTypes(t *testing.T) {
	for _, problemType := range []string{ProblemTraditional, ProblemInteractive, ProblemCommunication, ProblemOutputOnly} {
		job := validJob(problemType)
		if problemType == ProblemOutputOnly {
			job.Language = ""
		}
		if err := job.Validate(); err != nil {
			t.Fatalf("%s: %v", problemType, err)
		}
	}
}

func TestRunOnlyValidation(t *testing.T) {
	job := validJob(ProblemTraditional)
	job.RunOnly = true
	job.Tests[0].Answer = ""
	if err := job.Validate(); err != nil {
		t.Fatalf("valid run-only job: %v", err)
	}
	for name, change := range map[string]func(*Job){
		"wrong problem type": func(j *Job) { j.ProblemType = ProblemInteractive },
		"multiple cases":     func(j *Job) { j.Tests = append(j.Tests, j.Tests[0]) },
		"answer reference":   func(j *Job) { j.Tests[0].Answer = validJob(ProblemTraditional).Tests[0].Answer },
	} {
		t.Run(name, func(t *testing.T) {
			invalid := job
			invalid.Tests = append([]TestCase(nil), job.Tests...)
			change(&invalid)
			if err := invalid.Validate(); err == nil {
				t.Fatal("accepted invalid run-only job")
			}
		})
	}
	payload, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := Parse(payload)
	if err != nil || !decoded.RunOnly {
		t.Fatalf("run_only wire round-trip: job=%+v err=%v", decoded, err)
	}
}

func TestOutputOnlyValidatesPerTestSubmittedFiles(t *testing.T) {
	missing := validJob(ProblemOutputOnly)
	missing.Tests[0].Submission = ""
	if err := missing.Validate(); err != nil {
		t.Fatalf("missing original answer file must reach testcase grading: %v", err)
	}
	for _, change := range []func(*Job){
		func(j *Job) { j.Tests[0].Submission = j.Tests[0].Answer },
		func(j *Job) { j.Tests[0].Submission = uuid("ffff6666") },
		func(j *Job) { j.Sources = []SourceSpec{{Role: RoleMain, FileID: j.Tests[0].Submission}} },
	} {
		job := validJob(ProblemOutputOnly)
		change(&job)
		if err := job.Validate(); err == nil {
			t.Fatal("accepted invalid output-only file mapping")
		}
	}
	job := validJob(ProblemTraditional)
	job.Tests[0].Submission = job.Sources[0].FileID
	if err := job.Validate(); err == nil {
		t.Fatal("traditional job accepted answer-upload mapping")
	}
}

func TestValidateRejectsWrongKindReference(t *testing.T) {
	job := validJob(ProblemTraditional)
	job.Files[1].Kind = FileAnswer // input slot now points at an answer file
	if err := job.Validate(); err == nil {
		t.Fatal("kind mismatch was not rejected")
	}
}

func TestValidateAcceptsSelfDependency(t *testing.T) {
	job := validJob(ProblemTraditional)
	job.Tests[0].Group = 1
	job.Tests[0].DependsOn = []int{1}
	if err := job.Validate(); err != nil {
		t.Fatalf("API-supported self dependency was rejected: %v", err)
	}
	job.Tests[0].DependsOn = []int{0}
	if err := job.Validate(); err == nil {
		t.Fatal("accepted a non-positive dependency ordinal")
	}
}

func TestValidateRejectsUnknownReference(t *testing.T) {
	job := validJob(ProblemTraditional)
	job.Tests[0].Input = uuid("ffff6666")
	if err := job.Validate(); err == nil {
		t.Fatal("unknown file reference was not rejected")
	}
}

func TestValidateRejectsDuplicateFileID(t *testing.T) {
	job := validJob(ProblemTraditional)
	job.Files = append(job.Files, job.Files[0])
	if err := job.Validate(); err == nil {
		t.Fatal("duplicate file id was not rejected")
	}
}

func TestValidateCommunicationModeRules(t *testing.T) {
	job := validJob(ProblemCommunication)
	job.Config.Communication.Mode = CommunicationSingleSource
	if err := job.Validate(); err == nil {
		t.Fatal("single_source without harness was not rejected")
	}
	harness := entry("abab7777", FileHarness)
	job.Files = append(job.Files, harness)
	job.Config.Communication.Harness = &FileRef{FileID: harness.ID}
	// still two sources: single_source requires exactly one
	if err := job.Validate(); err == nil {
		t.Fatal("single_source with two sources was not rejected")
	}
	job.Sources = job.Sources[:1]
	if err := job.Validate(); err != nil {
		t.Fatalf("valid single_source job: %v", err)
	}
}

func TestValidateRejectsBadStorage(t *testing.T) {
	job := validJob(ProblemTraditional)
	job.Storage.Kind = "local_disk"
	if err := job.Validate(); err == nil {
		t.Fatal("unsupported storage kind was not rejected")
	}
	job = validJob(ProblemTraditional)
	job.Storage.Endpoint = "not a host"
	if err := job.Validate(); err == nil {
		t.Fatal("malformed endpoint was not rejected")
	}
}

func TestValidateCheckerRules(t *testing.T) {
	job := validJob(ProblemTraditional)
	job.Config.Checker = &CheckerConfig{Kind: CheckerTestlib}
	if err := job.Validate(); err == nil {
		t.Fatal("testlib checker without source was not rejected")
	}
	checker := entry("cccc8888", FileChecker)
	job.Files = append(job.Files, checker)
	job.Config.Checker.Source = &FileRef{FileID: checker.ID}
	if err := job.Validate(); err != nil {
		t.Fatalf("valid testlib checker: %v", err)
	}
	job.Config.Checker = &CheckerConfig{Kind: CheckerDefault, Source: &FileRef{FileID: checker.ID}}
	if err := job.Validate(); err == nil {
		t.Fatal("built-in checker with source was not rejected")
	}
}

func TestValidateHeadersAndWrap(t *testing.T) {
	job := validJob(ProblemTraditional)
	header := entry("cccc9999", FileHeader)
	wrap := entry("ccccaaaa", FileWrap)
	job.Files = append(job.Files, header, wrap)
	job.Config.Headers = []HeaderSpec{{Name: "helper.h", FileID: header.ID}}
	job.Config.Wrap = &WrapConfig{Append: &FileRef{FileID: wrap.ID}}
	if err := job.Validate(); err != nil {
		t.Fatalf("valid headers+wrap: %v", err)
	}
	job.Config.Headers = []HeaderSpec{{Name: "../escape.h", FileID: header.ID}}
	if err := job.Validate(); err == nil {
		t.Fatal("unsafe header name was not rejected")
	}
	job.Config.Headers = nil
	job.Config.Wrap = &WrapConfig{}
	if err := job.Validate(); err == nil {
		t.Fatal("empty wrap was not rejected")
	}
}

func TestDecodeRejectsUnknownFields(t *testing.T) {
	job := validJob(ProblemTraditional)
	data, _ := json.Marshal(job)
	data = append(data[:len(data)-1], []byte(`,"transfer":{"kind":"minio"}}`)...)
	if _, err := Decode(data); err == nil {
		t.Fatal("v2-style transfer field was not rejected")
	}
}

func TestCaseResultAcceptsCompleteLargeArtifacts(t *testing.T) {
	result := JobResult{JobID: "j", RunID: "r", Attempt: 1, Verdict: VerdictAccepted, CaseCount: 1,
		StartedAt: time.Unix(1, 0), FinishedAt: time.Unix(2, 0),
		CaseResults: []CaseResult{{JobID: "j", RunID: "r", CaseID: "a", CaseNo: 1,
			Verdict: VerdictAccepted, Score: 100,
			OutputFile:       &ArtifactRef{ID: "00000000-0000-4000-8000-000000000000", Bytes: 700_000, SHA256: strings.Repeat("a", 64)},
			FeedFile:         &ArtifactRef{ID: "00000000-0000-4000-8000-000000000001", Bytes: 700_000, SHA256: strings.Repeat("b", 64)},
			StageAOutputFile: &ArtifactRef{ID: "00000000-0000-4000-8000-000000000002", Bytes: 700_000, SHA256: strings.Repeat("c", 64)}}}}
	if err := result.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestJobResultRejectsInvalidArtifactReferences(t *testing.T) {
	base := JobResult{JobID: "j", RunID: "r", Attempt: 1, Verdict: VerdictSystemError,
		StartedAt: time.Unix(1, 0), FinishedAt: time.Unix(2, 0)}
	for _, ref := range []*ArtifactRef{
		{ID: "not-a-uuid", Bytes: 1, SHA256: strings.Repeat("a", 64)},
		{ID: "00000000-0000-4000-8000-000000000000", Bytes: MaxObjectBytes + 1, SHA256: strings.Repeat("a", 64)},
		{ID: "00000000-0000-4000-8000-000000000000", Bytes: MaxCompileOutputBytes + 1, SHA256: strings.Repeat("a", 64)},
		{ID: "00000000-0000-4000-8000-000000000000", Bytes: 1, SHA256: strings.Repeat("A", 64)},
	} {
		result := base
		result.CompileFile = ref
		if err := result.Validate(); err == nil {
			t.Fatalf("invalid artifact reference accepted: %+v", ref)
		}
	}
}

func TestTimeLimitsOnlyRejectDurationOverflow(t *testing.T) {
	for _, ms := range []int64{90_000, 600_001, MaxCPUMs} {
		if err := validateLimits(Limits{CPUMs: ms, WallMs: ms * 2}); err != nil {
			t.Fatal(err)
		}
	}
	for _, limits := range []Limits{{CPUMs: MaxCPUMs + 1}, {WallMs: MaxWallMs + 1}, {CPUMs: -1}, {WallMs: -1}} {
		if err := validateLimits(limits); err == nil {
			t.Fatalf("invalid duration accepted: %+v", limits)
		}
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

func TestUkeResultValidation(t *testing.T) {
	result := JobResult{JobID: "j", RunID: "r", Attempt: 1, Verdict: VerdictUnknownError,
		Message: "malformed job: no tests", CaseCount: 0,
		StartedAt: time.Unix(1, 0), FinishedAt: time.Unix(2, 0)}
	if err := result.Validate(); err != nil {
		t.Fatal(err)
	}
	result.CaseCount = 1
	if err := result.Validate(); err == nil {
		t.Fatal("uke with case data was accepted")
	}
	result.CaseCount, result.Score = 0, 5
	if err := result.Validate(); err == nil {
		t.Fatal("uke with nonzero score was accepted")
	}
}
