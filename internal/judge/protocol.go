// Package judge contains version 3 of the API/Worker wire protocol. The worker
// treats these types as untrusted input and validates every field that is used
// by the object storage, compiler, sandbox, or result publisher.
//
// v3 delivers every artifact through the job's file table plus an S3/MinIO
// storage pointer; jobs no longer carry server-local paths of any kind.
package judge

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const SchemaVersion = 3
const ResultSchemaVersion = 4

const (
	MessageTypeJob        = "judge.job"
	MessageTypeJobResult  = "judge.job_result"
	MessageTypeDeadLetter = "judge.job_dead_letter"
)

// Storage kinds. v3 ships exactly one adapter; the enum leaves room for a
// future non-S3 backend without another protocol break.
const (
	StorageMinio = "minio"
)

// File kinds partition the file table. Every reference in the job config is
// validated against the declared kind, so a mis-tagged entry can never be
// used as, say, a checker binary.
const (
	FileSource     = "source"
	FileInput      = "input"
	FileAnswer     = "answer"
	FileChecker    = "checker"
	FileInteractor = "interactor"
	FileHarness    = "harness"
	FileHeader     = "header"
	FileWrap       = "wrap"
)

// Source roles.
const (
	RoleMain    = "main"
	RolePartner = "partner"
)

// Checker kinds.
const (
	CheckerDefault = "default"
	CheckerToken   = "token"
	CheckerTestlib = "testlib"
)

// Communication modes.
const (
	CommunicationDualSource   = "dual_source"
	CommunicationSingleSource = "single_source"
	CommunicationSharedSource = "shared_source"
)

// Group scoring hints carried on each test.
const (
	ScoringSum = "sum"
	ScoringMin = "min"
)

const (
	ProblemTraditional   = "traditional"
	ProblemInteractive   = "interactive"
	ProblemCommunication = "communication"
	ProblemOutputOnly    = "output_only"
)

type Verdict string

const (
	VerdictAccepted           Verdict = "accepted"
	VerdictWrongAnswer        Verdict = "wrong_answer"
	VerdictTimeLimit          Verdict = "time_limit"
	VerdictMemoryLimit        Verdict = "memory_limit"
	VerdictOutputLimit        Verdict = "output_limit_exceeded"
	VerdictRuntimeError       Verdict = "runtime_error"
	VerdictCompileError       Verdict = "compile_error"
	VerdictSystemError        Verdict = "system_error"
	VerdictCheckerFailed      Verdict = "system_error"
	VerdictCancelled          Verdict = "system_error"
	VerdictChecksumMismatch   Verdict = "system_error"
	VerdictPathEscape         Verdict = "system_error"
	VerdictInvalidJob         Verdict = "system_error"
	VerdictUnsupportedProblem Verdict = "system_error"
	// VerdictSkipped represents a case that never started after a subtask cutoff.
	VerdictSkipped Verdict = "skipped"
	// VerdictUnknownError ("UKE") accompanies a dead letter when the job was
	// too malformed to grade: the API gets a terminal result immediately
	// instead of waiting for a submission that will never finish.
	VerdictUnknownError Verdict = "uke"
)

var (
	safeIDPattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	headerNameSafe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}\.(h|hpp|hh)$`)
	endpointPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]*:[0-9]{1,5}$`)
	uuidPattern     = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	sha256Pattern   = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

const (
	MaxTests       = 10000
	MaxObjectBytes = int64(512 << 20)
	// Compiler sandbox output is limited to 64 MiB; compile artifacts cannot exceed it.
	MaxCompileOutputBytes = int64(64 << 20)
	MaxDependencies       = 64
	MaxParticipants       = 64
	// Only duration representability bounds time settings; Wall defaults to 2*CPU.
	MaxWallMs       = int64((1<<63 - 1) / time.Millisecond)
	MaxCPUMs        = MaxWallMs / 2
	MaxMemoryBytes  = int64(16 << 30)
	MaxOutputBytes  = int64(512 << 20)
	MaxProcesses    = 256
	MaxConfigBytes  = 64 << 10
	MaxCheckerBytes = 16 << 10
	MaxFiles        = 1024
	MaxSources      = 4
	MaxHeaders      = 64
	// MaxLanguageOptions bounds the problem-pinned compiler flag string.
	MaxLanguageOptions = 256
)

// StorageSpec is the non-secret pointer to the object storage backend.
// Credentials are injected into the worker by its own environment and must
// never travel inside a job.
type StorageSpec struct {
	Kind     string `json:"kind"`
	Endpoint string `json:"endpoint"`
	Bucket   string `json:"bucket"`
	UseSSL   bool   `json:"use_ssl,omitempty"`
}

// FileEntry describes one object in the job's file table. ID is the API-side
// file uuid; ObjectKey is the S3 key inside the storage bucket.
type FileEntry struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	ObjectKey string `json:"object_key"`
	SHA256    string `json:"sha256"`
	Bytes     int64  `json:"bytes"`
}

// SourceSpec binds a submission source role to a file-table entry.
// Prepend/AppendFileID reference wrap-fragment files private to this
// source (dual-source communication problems).
type SourceSpec struct {
	Role          string `json:"role"`
	FileID        string `json:"file_id"`
	PrependFileID string `json:"prepend_file_id,omitempty"`
	AppendFileID  string `json:"append_file_id,omitempty"`
	Entrypoint    string `json:"entrypoint,omitempty"`
}

// TestCase references input and answer files by table id. Both are optional;
// a missing reference is an empty input/answer. Array order defines stable case
// numbers, not execution order. Group supports fair case scheduling; Scoring
// and DependsOn allow cutoff before a case starts. Limits optionally
// overrides the job-level limits with the group's time/memory.
type TestCase struct {
	// Empty means this output-only answer file was never submitted. Grade WA;
	// a submitted empty file still has a non-empty UUID reference.
	Submission        string  `json:"submission,omitempty"`
	RecordInteraction *bool   `json:"record_interaction,omitempty"`
	CaseID            string  `json:"case_id"`
	Input             string  `json:"input,omitempty"`
	Answer            string  `json:"answer,omitempty"`
	Group             int     `json:"group,omitempty"`
	Scoring           string  `json:"scoring,omitempty"`
	DependsOn         []int   `json:"depends_on,omitempty"`
	Limits            *Limits `json:"limits,omitempty"`
}

// FileRef is the generic "reference by file id" shape used by configs.
type FileRef struct {
	FileID string `json:"file_id"`
}

type CheckerConfig struct {
	Kind   string   `json:"kind,omitempty"`
	Source *FileRef `json:"source,omitempty"`
}

type CommunicationConfig struct {
	Mode    string   `json:"mode"`
	Harness *FileRef `json:"harness,omitempty"`
}

type HeaderSpec struct {
	Name   string `json:"name"`
	FileID string `json:"file_id"`
}

type WrapConfig struct {
	// Prepend/Append reference wrap files concatenated around the submission
	// source before compilation.
	Prepend *FileRef `json:"prepend,omitempty"`
	Append  *FileRef `json:"append,omitempty"`
}

type ProblemConfig struct {
	Checker       *CheckerConfig       `json:"checker,omitempty"`
	Interactor    *FileRef             `json:"interactor,omitempty"`
	Communication *CommunicationConfig `json:"communication,omitempty"`
	Headers       []HeaderSpec         `json:"headers,omitempty"`
	Wrap          *WrapConfig          `json:"wrap,omitempty"`
	// FileIO redirects stdin/stdout to named sandbox files (traditional).
	FileIO *FileIOConfig `json:"file_io,omitempty"`
	// Judge tunes interactor-side judging (interactive/communication).
	Judge *JudgeOptions `json:"judge,omitempty"`
}

// JudgeOptions: when the interactor itself decides the score, ScoreMax is
// the upper bound of its quitp range (default 1 — the interactor reports a
// [0,1] ratio; e.g. 100 for [0,100] ranges).
type JudgeOptions struct {
	ScoreMax float64 `json:"score_max,omitempty"`
}

// FileIOConfig names the sandbox files the submission reads/writes.
type FileIOConfig struct {
	Input  string `json:"input"`
	Output string `json:"output"`
}

type Limits struct {
	CPUMs       int64 `json:"cpu_ms,omitempty"`
	WallMs      int64 `json:"wall_ms,omitempty"`
	MemoryBytes int64 `json:"memory_bytes,omitempty"`
	OutputBytes int64 `json:"output_bytes,omitempty"`
	Processes   int   `json:"processes,omitempty"`
}

func (l Limits) CPU() time.Duration {
	if l.CPUMs <= 0 {
		return 10 * time.Second
	}
	return time.Duration(l.CPUMs) * time.Millisecond
}

func (l Limits) Wall() time.Duration {
	if l.WallMs > 0 {
		return time.Duration(l.WallMs) * time.Millisecond
	}
	if l.CPUMs > 0 {
		return 2 * time.Duration(l.CPUMs) * time.Millisecond
	}
	return 20 * time.Second
}

func (l Limits) Memory() int64 {
	if l.MemoryBytes <= 0 {
		return 512 << 20
	}
	return l.MemoryBytes
}

func (l Limits) Output() int64 {
	if l.OutputBytes <= 0 {
		return 64 << 20
	}
	return l.OutputBytes
}

func (l Limits) ProcessCount() int {
	if l.Processes <= 0 {
		return 1
	}
	return l.Processes
}

type Job struct {
	JobID        string `json:"job_id"`
	SubmissionID string `json:"submission_id,omitempty"`
	RunID        string `json:"run_id"`
	Attempt      int    `json:"attempt"`
	ProblemID    string `json:"problem_id,omitempty"`
	ProblemType  string `json:"problem_type"`
	// RunOnly executes a traditional submission without checking its output.
	// It is reserved for a single test case with no answer file.
	RunOnly  bool   `json:"run_only,omitempty"`
	Language string `json:"language,omitempty"`
	// LanguageVersion selects a catalog standard/toolchain: C++ 11/14/17/20/23,
	// C 11/17, Java 8/11/17/21/25, Python 3, or Pascal fpc.
	LanguageVersion string `json:"language_version,omitempty"`
	// LanguageOptions carries problem-pinned extra compiler flags (<=256
	// chars, server-validated charset). The worker splits on whitespace and
	// appends them to the compiler argv verbatim; never a shell string.
	LanguageOptions string        `json:"language_options,omitempty"`
	Storage         StorageSpec   `json:"storage"`
	Files           []FileEntry   `json:"files"`
	Sources         []SourceSpec  `json:"sources,omitempty"`
	Tests           []TestCase    `json:"tests"`
	Limits          Limits        `json:"limits,omitempty"`
	Config          ProblemConfig `json:"config"`
	CreatedAt       time.Time     `json:"created_at,omitempty"`
}

type CaseResult struct {
	JobID                 string               `json:"job_id"`
	RunID                 string               `json:"run_id"`
	CaseID                string               `json:"case_id"`
	CaseNo                int                  `json:"case_no"`
	Verdict               Verdict              `json:"verdict"`
	Score                 int                  `json:"score"`
	StageATimeMS          *int64               `json:"stage_a_time_ms,omitempty"`
	StageBTimeMS          *int64               `json:"stage_b_time_ms,omitempty"`
	TimeMS                int64                `json:"time_ms"`
	WallTimeMS            int64                `json:"wall_time_ms,omitempty"`
	MemoryKB              int64                `json:"peak_memory_kb,omitempty"`
	OutputBytes           int64                `json:"output_bytes,omitempty"`
	ExitCode              int                  `json:"exit_code,omitempty"`
	CheckerMessage        string               `json:"checker_message,omitempty"`
	Message               string               `json:"message,omitempty"`
	OutputFile            *ArtifactRef         `json:"output_file,omitempty"`
	FeedFile              *ArtifactRef         `json:"feed_file,omitempty"`
	StageAOutputFile      *ArtifactRef         `json:"stage_a_output_file,omitempty"`
	StderrFile            *ArtifactRef         `json:"stderr_file,omitempty"`
	CheckerOutputFile     *ArtifactRef         `json:"checker_output_file,omitempty"`
	OutputPreview         *CaseArtifactPreview `json:"output_preview,omitempty"`
	FeedPreview           *CaseArtifactPreview `json:"feed_preview,omitempty"`
	StageAOutputPreview   *CaseArtifactPreview `json:"stage_a_output_preview,omitempty"`
	StderrPreview         *CaseArtifactPreview `json:"stderr_preview,omitempty"`
	CheckerOutputPreview  *CaseArtifactPreview `json:"checker_output_preview,omitempty"`
	OutputTruncated       bool                 `json:"output_truncated,omitempty"`
	FeedTruncated         bool                 `json:"feed_truncated,omitempty"`
	StageAOutputTruncated bool                 `json:"stage_a_output_truncated,omitempty"`
}

// CaseArtifactPreview keeps a small, wire-safe sample of a per-test output.
type CaseArtifactPreview struct {
	Preview   string `json:"preview"`
	Bytes     int64  `json:"bytes"`
	Truncated bool   `json:"truncated,omitempty"`
}

// ArtifactRef identifies an opaque, worker-uploaded result artifact.
type ArtifactRef struct {
	ID     string `json:"id"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

type JobResult struct {
	JobID        string       `json:"job_id"`
	RunID        string       `json:"run_id"`
	Attempt      int          `json:"attempt"`
	SubmissionID string       `json:"submission_id,omitempty"`
	ProblemID    string       `json:"problem_id,omitempty"`
	Verdict      Verdict      `json:"verdict"`
	Score        int          `json:"score"`
	CaseCount    int          `json:"case_count"`
	CaseResults  []CaseResult `json:"case_results"`
	TotalTimeMS  int64        `json:"total_time_ms"`
	PeakMemoryKB int64        `json:"peak_memory_kb"`
	CompileFile  *ArtifactRef `json:"compile_file,omitempty"`
	Message      string       `json:"message,omitempty"`
	StartedAt    time.Time    `json:"started_at"`
	FinishedAt   time.Time    `json:"finished_at"`
	SandboxName  string       `json:"sandbox,omitempty"`
}

func Parse(data []byte) (Job, error) {
	j, err := Decode(data)
	if err != nil {
		return Job{}, err
	}
	if err := j.Validate(); err != nil {
		return Job{}, err
	}
	return j, nil
}

// Decode parses JSON without semantic validation. It lets the Worker retain
// valid identity fields from a payload that must be answered with system_error.
func Decode(data []byte) (Job, error) {
	var j Job
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&j); err != nil {
		return Job{}, fmt.Errorf("decode judge job: %w", err)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return Job{}, errors.New("trailing data after judge job")
	}
	return j, nil
}

// File returns the file-table entry for id and verifies its declared kind.
func (j Job) File(id, kind string) (FileEntry, error) {
	if id == "" {
		return FileEntry{}, errors.New("file reference is empty")
	}
	for _, entry := range j.Files {
		if entry.ID != id {
			continue
		}
		if entry.Kind != kind {
			return FileEntry{}, fmt.Errorf("file %s has kind %q, want %q", shortID(id), entry.Kind, kind)
		}
		return entry, nil
	}
	return FileEntry{}, fmt.Errorf("file %s is not in the file table", shortID(id))
}

// shortID keeps object identifiers out of logs while staying recognizable.
func shortID(id string) string {
	if len(id) <= 12 {
		return id
	}
	return id[:12]
}

func (j Job) Validate() error {
	if !safeID(j.JobID) {
		return errors.New("job_id is required and must be safe")
	}
	if !safeID(j.RunID) {
		return errors.New("run_id is required and must be safe")
	}
	if j.Attempt <= 0 {
		return errors.New("attempt must be positive")
	}
	if j.ProblemID != "" && !safeID(j.ProblemID) {
		return errors.New("problem_id must be safe")
	}
	if j.SubmissionID != "" && !safeID(j.SubmissionID) {
		return errors.New("submission_id must be safe")
	}
	switch j.ProblemType {
	case ProblemTraditional, ProblemInteractive, ProblemCommunication, ProblemOutputOnly:
	default:
		return fmt.Errorf("unsupported problem_type %q", j.ProblemType)
	}
	if err := validateStorage(j.Storage); err != nil {
		return err
	}
	if len(j.Files) == 0 {
		return errors.New("the file table is empty")
	}
	if len(j.Files) > MaxFiles {
		return fmt.Errorf("the file table must not exceed %d entries", MaxFiles)
	}
	seen := make(map[string]bool, len(j.Files))
	for _, entry := range j.Files {
		if !uuidPattern.MatchString(entry.ID) {
			return fmt.Errorf("file id %q must be a lowercase uuid", shortID(entry.ID))
		}
		if seen[entry.ID] {
			return fmt.Errorf("duplicate file id %s", shortID(entry.ID))
		}
		seen[entry.ID] = true
		if !validFileKind(entry.Kind) {
			return fmt.Errorf("file %s has unsupported kind %q", shortID(entry.ID), entry.Kind)
		}
		if entry.ObjectKey != entry.ID {
			return fmt.Errorf("file %s has an unsafe object key", shortID(entry.ID))
		}
		if err := validateDigest(entry.SHA256); err != nil {
			return fmt.Errorf("file %s sha256: %w", shortID(entry.ID), err)
		}
		if entry.Bytes < 0 || entry.Bytes > MaxObjectBytes {
			return fmt.Errorf("file %s size is outside the allowed range", shortID(entry.ID))
		}
	}
	if len(j.Sources) > MaxSources {
		return fmt.Errorf("sources must not exceed %d entries", MaxSources)
	}
	for i, source := range j.Sources {
		if source.Role == "" {
			return fmt.Errorf("sources[%d].role is required", i)
		}
		if _, err := j.File(source.FileID, FileSource); err != nil {
			return fmt.Errorf("sources[%d]: %w", i, err)
		}
	}
	if len(j.Tests) == 0 {
		return errors.New("at least one test case is required")
	}
	if len(j.Tests) > MaxTests {
		return fmt.Errorf("tests must not exceed %d items", MaxTests)
	}
	if len(j.Language) > 64 {
		return errors.New("language is too long")
	}
	if j.LanguageVersion != "" && !validLanguageVersion(j.Language, j.LanguageVersion) {
		return fmt.Errorf("unsupported language_version %q for %q", j.LanguageVersion, j.Language)
	}
	if len(j.LanguageOptions) > MaxLanguageOptions {
		return fmt.Errorf("language_options must not exceed %d characters", MaxLanguageOptions)
	}
	if strings.ContainsAny(j.LanguageOptions, "\x00\n\r") {
		return errors.New("language_options contains control characters")
	}
	if err := validateLimits(j.Limits); err != nil {
		return fmt.Errorf("limits: %w", err)
	}
	if err := j.validateTests(); err != nil {
		return err
	}
	if err := j.validateConfig(); err != nil {
		return err
	}
	return j.validateByProblem()
}

func validateStorage(s StorageSpec) error {
	if s.Kind != StorageMinio {
		return fmt.Errorf("unsupported storage kind %q", s.Kind)
	}
	if !endpointPattern.MatchString(s.Endpoint) {
		return errors.New("storage endpoint must be host:port")
	}
	if !safeID(s.Bucket) {
		return errors.New("storage bucket is required and must be safe")
	}
	return nil
}

// plainFileName accepts single-component names (letters, digits, ._-):
// no separators, no traversal, no control characters.
func plainFileName(name string) bool {
	if name == "" || len(name) > 128 || strings.ContainsAny(name, "/\\") || strings.Contains(name, "..") {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func validFileKind(kind string) bool {
	switch kind {
	case FileSource, FileInput, FileAnswer, FileChecker, FileInteractor, FileHarness, FileHeader, FileWrap:
		return true
	}
	return false
}

func (j Job) validateTests() error {
	seen := make(map[string]bool, len(j.Tests))
	for i := range j.Tests {
		test := &j.Tests[i]
		if j.ProblemType == ProblemOutputOnly {
			if test.Submission != "" {
				if _, err := j.File(test.Submission, FileSource); err != nil {
					return fmt.Errorf("tests[%d].submission: %w", i, err)
				}
			}
		} else if test.Submission != "" {
			return errors.New("submission files are only valid for output-only problems")
		}
		if !safeID(test.CaseID) {
			return fmt.Errorf("tests[%d].case_id is required and must be safe", i)
		}
		if seen[test.CaseID] {
			return fmt.Errorf("duplicate case_id %q", test.CaseID)
		}
		seen[test.CaseID] = true
		if test.Group < 0 {
			return fmt.Errorf("tests[%d].group must be a non-negative ordinal", i)
		}
		switch test.Scoring {
		case "", ScoringSum, ScoringMin:
		default:
			return fmt.Errorf("tests[%d].scoring must be %q or %q", i, ScoringSum, ScoringMin)
		}
		if len(test.DependsOn) > MaxDependencies {
			return fmt.Errorf("tests[%d].depends_on must not exceed %d entries", i, MaxDependencies)
		}
		for _, dep := range test.DependsOn {
			if dep <= 0 {
				return fmt.Errorf("tests[%d].depends_on entries must be positive", i)
			}
		}
		if test.Limits != nil {
			if err := validateLimits(*test.Limits); err != nil {
				return fmt.Errorf("tests[%d].limits: %w", i, err)
			}
		}
		if test.Input != "" {
			if _, err := j.File(test.Input, FileInput); err != nil {
				return fmt.Errorf("tests[%d].input: %w", i, err)
			}
		}
		if test.Answer != "" {
			if _, err := j.File(test.Answer, FileAnswer); err != nil {
				return fmt.Errorf("tests[%d].answer: %w", i, err)
			}
		}
	}
	return nil
}

func (j Job) validateConfig() error {
	if c := j.Config.FileIO; c != nil {
		if j.ProblemType != ProblemTraditional {
			return errors.New("file_io is only valid for traditional problems")
		}
		if !plainFileName(c.Input) || !plainFileName(c.Output) {
			return errors.New("file_io names must be plain file names")
		}
	}
	if j.Config.Checker != nil {
		switch j.Config.Checker.Kind {
		case "", CheckerDefault:
			if j.Config.Checker.Source != nil {
				return errors.New("built-in checker must not reference a source file")
			}
		case CheckerToken:
			if j.Config.Checker.Source != nil {
				return errors.New("built-in checker must not reference a source file")
			}
		case CheckerTestlib:
			if j.Config.Checker.Source == nil {
				return errors.New("testlib checker requires a source file")
			}
			if _, err := j.File(j.Config.Checker.Source.FileID, FileChecker); err != nil {
				return fmt.Errorf("checker.source: %w", err)
			}
		default:
			return fmt.Errorf("unsupported checker kind %q", j.Config.Checker.Kind)
		}
	}
	if j.Config.Interactor != nil {
		if _, err := j.File(j.Config.Interactor.FileID, FileInteractor); err != nil {
			return fmt.Errorf("interactor: %w", err)
		}
	}
	if j.Config.Communication != nil {
		switch j.Config.Communication.Mode {
		case CommunicationDualSource, CommunicationSingleSource, CommunicationSharedSource:
		default:
			return fmt.Errorf("unsupported communication mode %q", j.Config.Communication.Mode)
		}
		if j.Config.Communication.Harness != nil && j.Config.Communication.Mode != CommunicationSingleSource {
			return errors.New("harness is only valid for single_source communication")
		}
		if j.Config.Communication.Harness != nil {
			if _, err := j.File(j.Config.Communication.Harness.FileID, FileHarness); err != nil {
				return fmt.Errorf("communication.harness: %w", err)
			}
		}
	}
	if len(j.Config.Headers) > MaxHeaders {
		return fmt.Errorf("headers must not exceed %d entries", MaxHeaders)
	}
	names := make(map[string]bool, len(j.Config.Headers))
	for i, header := range j.Config.Headers {
		if !headerNameSafe.MatchString(header.Name) {
			return fmt.Errorf("headers[%d].name must be a safe header file name", i)
		}
		if names[header.Name] {
			return fmt.Errorf("duplicate header name %q", header.Name)
		}
		names[header.Name] = true
		if _, err := j.File(header.FileID, FileHeader); err != nil {
			return fmt.Errorf("headers[%d]: %w", i, err)
		}
	}
	if j.Config.Wrap != nil {
		if j.Config.Wrap.Prepend != nil {
			if _, err := j.File(j.Config.Wrap.Prepend.FileID, FileWrap); err != nil {
				return fmt.Errorf("wrap.prepend: %w", err)
			}
		}
		if j.Config.Wrap.Append != nil {
			if _, err := j.File(j.Config.Wrap.Append.FileID, FileWrap); err != nil {
				return fmt.Errorf("wrap.append: %w", err)
			}
		}
		if j.Config.Wrap.Prepend == nil && j.Config.Wrap.Append == nil {
			return errors.New("wrap must reference at least one file")
		}
	}
	return nil
}

func (j Job) validateByProblem() error {
	if j.RunOnly {
		if j.ProblemType != ProblemTraditional {
			return errors.New("run_only is only valid for traditional problems")
		}
		if len(j.Tests) != 1 {
			return errors.New("run_only requires exactly one test case")
		}
		if j.Tests[0].Answer != "" {
			return errors.New("run_only must not include an answer file")
		}
	}
	switch j.ProblemType {
	case ProblemTraditional:
		if err := j.requireSources(1, RoleMain); err != nil {
			return err
		}
		if strings.TrimSpace(j.Language) == "" {
			return errors.New("language is required")
		}
	case ProblemOutputOnly:
		if len(j.Sources) != 0 {
			return errors.New("output-only submissions use per-test submission files")
		}
	case ProblemInteractive:
		if err := j.requireSources(1, RoleMain); err != nil {
			return err
		}
		if strings.TrimSpace(j.Language) == "" {
			return errors.New("language is required")
		}
		if j.Config.Interactor == nil {
			return errors.New("interactive requires config.interactor")
		}
	case ProblemCommunication:
		if strings.TrimSpace(j.Language) == "" {
			return errors.New("language is required")
		}
		if j.Config.Interactor == nil {
			return errors.New("communication requires config.interactor")
		}
		if j.Config.Communication == nil {
			return errors.New("communication requires config.communication.mode")
		}
		switch j.Config.Communication.Mode {
		case CommunicationDualSource:
			if err := j.requireSources(2, RoleMain, RolePartner); err != nil {
				return err
			}
		case CommunicationSharedSource:
			if j.Config.Communication.Harness != nil {
				return errors.New("shared_source does not accept a harness")
			}
			if err := j.requireSources(1, RoleMain); err != nil {
				return err
			}
		case CommunicationSingleSource:
			if err := j.requireSources(1, RoleMain); err != nil {
				return err
			}
		}
	}
	return nil
}

func (j Job) requireSources(count int, roles ...string) error {
	if len(j.Sources) != count {
		return fmt.Errorf("problem type requires exactly %d source(s)", count)
	}
	seen := make(map[string]bool, count)
	for _, source := range j.Sources {
		if !seen[source.Role] {
			seen[source.Role] = true
		}
	}
	for _, role := range roles {
		if !seen[role] {
			return fmt.Errorf("sources must include role %q", role)
		}
	}
	return nil
}

func validateLimits(l Limits) error {
	if l.CPUMs < 0 || l.CPUMs > MaxCPUMs {
		return errors.New("cpu_ms is outside the allowed range")
	}
	if l.WallMs < 0 || l.WallMs > MaxWallMs {
		return errors.New("wall_ms is outside the allowed range")
	}
	if l.MemoryBytes < 0 || l.MemoryBytes > MaxMemoryBytes {
		return errors.New("memory_bytes is outside the allowed range")
	}
	if l.OutputBytes < 0 || l.OutputBytes > MaxOutputBytes {
		return errors.New("output_bytes is outside the allowed range")
	}
	if l.Processes < 0 || l.Processes > MaxProcesses {
		return errors.New("processes is outside the allowed range")
	}
	return nil
}

// CanProduceResult reports whether enough identity information survived
// validation to construct a contract-compliant terminal result. Payloads that
// cannot satisfy the identity invariant are dead-lettered instead.
func (j Job) CanProduceResult() bool {
	if !safeID(j.JobID) || !safeID(j.RunID) || j.Attempt <= 0 {
		return false
	}
	if len(j.Tests) > MaxTests {
		return false
	}
	seenCases := make(map[string]bool, len(j.Tests))
	for _, test := range j.Tests {
		if !safeID(test.CaseID) {
			return false
		}
		if seenCases[test.CaseID] {
			return false
		}
		seenCases[test.CaseID] = true
	}
	return true
}

func validateDigest(value string) error {
	if len(value) != 64 {
		return errors.New("digest must be 64 hexadecimal characters")
	}
	for _, ch := range value {
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')) {
			return errors.New("digest must be lowercase hexadecimal")
		}
	}
	return nil
}

func safeID(id string) bool { return safeIDPattern.MatchString(id) }

// validLanguageVersion checks the catalog selector, including runtime versions.
func validLanguageVersion(language, version string) bool {
	switch language {
	case "cpp":
		switch version {
		case "11", "14", "17", "20", "23":
			return true
		}
	case "c":
		switch version {
		case "11", "17":
			return true
		}
	case "java":
		switch version {
		case "8", "11", "17", "21", "25":
			return true
		}
	case "pascal":
		return version == "fpc"
	case "python":
		return version == "3"
	}
	return false
}

func (r *JobResult) Validate() error {
	if !safeID(r.JobID) || !safeID(r.RunID) || r.Attempt <= 0 {
		return errors.New("result identity is invalid")
	}
	if r.CaseCount != len(r.CaseResults) {
		return errors.New("case_count does not match case_results")
	}
	if r.Score < 0 || r.Score > 100 {
		return errors.New("result score is outside the allowed range")
	}
	var total int64
	var peak int64
	seenCases := make(map[string]bool, len(r.CaseResults))
	for i := range r.CaseResults {
		c := &r.CaseResults[i]
		if c.JobID != r.JobID || c.RunID != r.RunID {
			return fmt.Errorf("case_results[%d] identity mismatch", i)
		}
		if !safeID(c.CaseID) || c.CaseID == "" {
			return fmt.Errorf("case_results[%d].case_id is invalid", i)
		}
		if c.CaseNo != i+1 {
			return fmt.Errorf("case_results[%d].case_no must be %d", i, i+1)
		}
		if seenCases[c.CaseID] {
			return fmt.Errorf("duplicate case_id %q", c.CaseID)
		}
		seenCases[c.CaseID] = true
		if c.Score < 0 || c.Score > 100 {
			return fmt.Errorf("case_results[%d] has invalid score", i)
		}
		switch c.Verdict {
		case VerdictAccepted, VerdictWrongAnswer, VerdictTimeLimit, VerdictMemoryLimit,
			VerdictOutputLimit, VerdictRuntimeError, VerdictCompileError, VerdictSystemError, VerdictSkipped:
		default:
			return fmt.Errorf("case_results[%d] has invalid verdict %q", i, c.Verdict)
		}
		if c.TimeMS < 0 || c.MemoryKB < 0 || c.OutputBytes < 0 || !validStageTimes(c.TimeMS, c.StageATimeMS, c.StageBTimeMS) {
			return fmt.Errorf("case_results[%d] has negative resource usage", i)
		}
		if c.ExitCode < -1 || c.ExitCode > 255 {
			return fmt.Errorf("case_results[%d] has invalid exit code", i)
		}
		if len(c.CheckerMessage) > 4096 || len(c.Message) > 4096 {
			return fmt.Errorf("case_results[%d] message exceeds the result limit", i)
		}
		for _, ref := range []*ArtifactRef{c.OutputFile, c.FeedFile, c.StageAOutputFile, c.StderrFile, c.CheckerOutputFile} {
			if err := validateArtifactRef(ref); err != nil {
				return fmt.Errorf("case_results[%d] artifact: %w", i, err)
			}
		}
		for _, preview := range []*CaseArtifactPreview{c.OutputPreview, c.FeedPreview, c.StageAOutputPreview, c.StderrPreview, c.CheckerOutputPreview} {
			if preview != nil && (preview.Bytes < 0 || len(preview.Preview) > 1024 || !utf8.ValidString(preview.Preview)) {
				return fmt.Errorf("case_results[%d] has invalid output preview", i)
			}
		}
		newTotal, overflow := addInt64(total, c.TimeMS)
		if overflow {
			return errors.New("total time overflows")
		}
		total = newTotal
		if c.MemoryKB > peak {
			peak = c.MemoryKB
		}
	}
	if r.TotalTimeMS != total || r.PeakMemoryKB != peak {
		return errors.New("resource totals do not match case results")
	}
	switch r.Verdict {
	case VerdictAccepted, VerdictWrongAnswer, VerdictTimeLimit, VerdictMemoryLimit,
		VerdictOutputLimit, VerdictRuntimeError, VerdictCompileError, VerdictSystemError:
	case VerdictUnknownError:
		// A UKE result is terminal and carries no case data by construction.
		if r.CaseCount != 0 || len(r.CaseResults) != 0 {
			return errors.New("unknown-error result must not carry case results")
		}
		if r.Score != 0 {
			return errors.New("unknown-error result must score zero")
		}
	default:
		return fmt.Errorf("invalid verdict %q", r.Verdict)
	}
	if len(r.Message) > 4096 || len(r.SandboxName) > 64 {
		return errors.New("result message exceeds the result limit")
	}
	if err := validateArtifactRef(r.CompileFile, MaxCompileOutputBytes); err != nil {
		return fmt.Errorf("compile artifact: %w", err)
	}
	if r.StartedAt.IsZero() || r.FinishedAt.IsZero() {
		return errors.New("result timestamps are required")
	}
	if r.FinishedAt.Before(r.StartedAt) {
		return errors.New("finished_at precedes started_at")
	}
	return nil
}

func validateArtifactRef(ref *ArtifactRef, maxBytes ...int64) error {
	if ref == nil {
		return nil
	}
	maxSize := MaxObjectBytes
	if len(maxBytes) != 0 {
		maxSize = maxBytes[0]
	}
	if !uuidPattern.MatchString(ref.ID) || ref.Bytes < 0 || ref.Bytes > maxSize || !sha256Pattern.MatchString(ref.SHA256) {
		return errors.New("invalid artifact reference")
	}
	return nil
}

func addInt64(a, b int64) (int64, bool) {
	sum := a + b
	if (b > 0 && sum < a) || (b < 0 && sum > a) {
		return 0, true
	}
	return sum, false
}
