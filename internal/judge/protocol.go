// Package judge contains version 2 of the API/Worker wire protocol. The worker
// treats these types as untrusted input and validates every field that is used
// by the filesystem, compiler, sandbox, or result publisher.
package judge

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	SchemaVersion = 2

	MessageTypeJob        = "judge.job"
	MessageTypeJobResult  = "judge.job_result"
	MessageTypeDeadLetter = "judge.job_dead_letter"
)

const (
	TransferTempDirectory = "temp_directory"
	TransferHTTPDownload  = "http_download"
	TransferRemoteAdapter = "remote_adapter"

	ObjectTempFile = "temp_file"
	ObjectHTTP     = "http_object"
	ObjectRemote   = "remote_object"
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
	VerdictSkippedDependency  Verdict = "wrong_answer"
	VerdictChecksumMismatch   Verdict = "system_error"
	VerdictPathEscape         Verdict = "system_error"
	VerdictInvalidJob         Verdict = "system_error"
	VerdictUnsupportedProblem Verdict = "system_error"
)

var safeIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

const (
	MaxTests        = 10000
	MaxObjectBytes  = int64(512 << 20)
	MaxPathBytes    = 1024
	MaxDependencies = 64
	MaxParticipants = 64
	MaxCPUMs        = int64(300000)
	MaxWallMs       = int64(600000)
	MaxMemoryBytes  = int64(16 << 30)
	MaxOutputBytes  = int64(512 << 20)
	MaxProcesses    = 256
	MaxConfigBytes  = 64 << 10
	MaxCheckerBytes = 16 << 10
	// MaxArtifactBytes is the soft cap for inline case artifacts (output/feed).
	// Executors truncate before publishing; the API persists the full copy.
	MaxArtifactBytes = 64 << 10
)

type TransferSpec struct {
	Kind     string `json:"kind"`
	RootPath string `json:"root_path,omitempty"`
	BaseURL  string `json:"base_url,omitempty"`
}

type ObjectRef struct {
	TransferKind string `json:"transfer_kind"`
	Path         string `json:"path"`
	SHA256       string `json:"sha256"`
	SizeBytes    int64  `json:"size_bytes"`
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

type TestCase struct {
	CaseID         string          `json:"case_id"`
	Group          string          `json:"group,omitempty"`
	DependsOn      []string        `json:"depends_on,omitempty"`
	Weight         float64         `json:"weight,omitempty"`
	Input          *ObjectRef      `json:"input,omitempty"`
	ExpectedOutput *ObjectRef      `json:"expected_output,omitempty"`
	Checker        json.RawMessage `json:"checker,omitempty"`
}

type Job struct {
	JobID          string          `json:"job_id"`
	SubmissionID   string          `json:"submission_id"`
	RevisionNo     int64           `json:"revision_no"`
	RunID          string          `json:"run_id"`
	Attempt        int             `json:"attempt"`
	ProblemID      string          `json:"problem_id"`
	ProblemType    string          `json:"problem_type"`
	Language       string          `json:"language,omitempty"`
	Source         ObjectRef       `json:"source"`
	Entrypoint     string          `json:"entrypoint,omitempty"`
	Tests          []TestCase      `json:"tests"`
	Limits         Limits          `json:"limits,omitempty"`
	Transfer       TransferSpec    `json:"transfer"`
	Checker        json.RawMessage `json:"checker,omitempty"`
	ExecutorConfig json.RawMessage `json:"executor_config,omitempty"`
	CreatedAt      time.Time       `json:"created_at,omitempty"`
}

type InteractiveConfig struct {
	Interactor         ObjectRef `json:"interactor"`
	Language           string    `json:"language,omitempty"`
	HandshakeTimeoutMs int64     `json:"handshake_timeout_ms,omitempty"`
	Protocol           string    `json:"protocol,omitempty"`
	InputTo            string    `json:"input_to,omitempty"`
	UserArgs           []string  `json:"user_args,omitempty"`
	InteractorArgs     []string  `json:"interactor_args,omitempty"`
}

type ParticipantSpec struct {
	Role     string    `json:"role"`
	Language string    `json:"language,omitempty"`
	Source   ObjectRef `json:"source"`
	Args     []string  `json:"args,omitempty"`
}

type CommunicationConfig struct {
	Participants       int               `json:"participants"`
	Roles              []ParticipantSpec `json:"roles,omitempty"`
	Turns              int               `json:"turns,omitempty"`
	Transport          string            `json:"transport,omitempty"`
	Handshake          string            `json:"handshake,omitempty"`
	HandshakeTimeoutMs int64             `json:"handshake_timeout_ms,omitempty"`
	ServerRole         string            `json:"server_role,omitempty"`
}

type CaseResult struct {
	JobID          string  `json:"job_id"`
	RunID          string  `json:"run_id"`
	CaseID         string  `json:"case_id"`
	CaseNo         int     `json:"case_no"`
	Group          string  `json:"group,omitempty"`
	Verdict        Verdict `json:"verdict"`
	Score          int     `json:"score"`
	TimeMS         int64   `json:"time_ms"`
	MemoryKB       int64   `json:"peak_memory_kb,omitempty"`
	OutputBytes    int64   `json:"output_bytes,omitempty"`
	ExitCode       int     `json:"exit_code,omitempty"`
	Stderr         string  `json:"stderr,omitempty"`
	CheckerMessage string  `json:"checker_message,omitempty"`
	Message        string  `json:"message,omitempty"`
	// Output carries the contestant program's raw stdout text; Feed carries
	// what the interactor streamed to the contestant (interactive only). Both
	// are truncated to MaxArtifactBytes by the executors before publishing.
	Output string `json:"output,omitempty"`
	Feed   string `json:"feed,omitempty"`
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
	CompileError string       `json:"compile_error,omitempty"`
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
	if dec.More() {
		return Job{}, errors.New("trailing data after judge job")
	}
	return j, nil
}

func (j Job) Validate() error {
	if !safeID(j.JobID) {
		return errors.New("job_id is required and must be safe")
	}
	if !safeID(j.SubmissionID) {
		return errors.New("submission_id is required and must be safe")
	}
	if !safeID(j.RunID) {
		return errors.New("run_id is required and must be safe")
	}
	if j.RevisionNo < 0 {
		return errors.New("revision_no must not be negative")
	}
	if j.Attempt <= 0 {
		return errors.New("attempt must be positive")
	}
	if !safeID(j.ProblemID) {
		return errors.New("problem_id is required and must be safe")
	}
	if !safeID(j.ProblemType) {
		return errors.New("problem_type is required and must be safe")
	}
	if len(j.Tests) == 0 {
		return errors.New("at least one test case is required")
	}
	if len(j.Tests) > MaxTests {
		return fmt.Errorf("tests must not exceed %d items", MaxTests)
	}
	if len(j.ExecutorConfig) > MaxConfigBytes {
		return fmt.Errorf("executor_config must not exceed %d bytes", MaxConfigBytes)
	}
	if len(j.Checker) > MaxCheckerBytes {
		return fmt.Errorf("checker must not exceed %d bytes", MaxCheckerBytes)
	}
	if err := validateObject(j.Source, j.Transfer.Kind); err != nil {
		return fmt.Errorf("source: %w", err)
	}
	if strings.TrimSpace(j.Language) == "" &&
		(j.ProblemType == ProblemTraditional || j.ProblemType == ProblemInteractive || j.ProblemType == ProblemCommunication) {
		return errors.New("language is required")
	}
	if len(j.Language) > 64 || len(j.Entrypoint) > MaxPathBytes {
		return errors.New("language or entrypoint is too long")
	}
	if j.Entrypoint != "" && !ValidRelativePath(j.Entrypoint) {
		return errors.New("entrypoint must be a safe relative path")
	}

	seen := make(map[string]bool, len(j.Tests))
	for i := range j.Tests {
		c := &j.Tests[i]
		if !safeID(c.CaseID) {
			return fmt.Errorf("tests[%d].case_id is required and must be safe", i)
		}
		if seen[c.CaseID] {
			return fmt.Errorf("duplicate case_id %q", c.CaseID)
		}
		seen[c.CaseID] = true
		if c.Weight < 0 {
			return fmt.Errorf("tests[%d].weight must not be negative", i)
		}
		if c.Weight > 1_000_000 {
			return fmt.Errorf("tests[%d].weight is too large", i)
		}
		if c.Group != "" && !safeID(c.Group) {
			return fmt.Errorf("tests[%d].group is invalid", i)
		}
		if len(c.DependsOn) > MaxDependencies {
			return fmt.Errorf("tests[%d].depends_on is too large", i)
		}
		for _, dependency := range c.DependsOn {
			if !safeID(dependency) {
				return fmt.Errorf("tests[%d].depends_on contains an invalid case id", i)
			}
		}
		if c.Input != nil {
			if err := validateObject(*c.Input, j.Transfer.Kind); err != nil {
				return fmt.Errorf("tests[%d].input: %w", i, err)
			}
		}
		if c.ExpectedOutput != nil {
			if err := validateObject(*c.ExpectedOutput, j.Transfer.Kind); err != nil {
				return fmt.Errorf("tests[%d].expected_output: %w", i, err)
			}
		}
		if len(c.Checker) > 0 && !json.Valid(c.Checker) {
			return fmt.Errorf("tests[%d].checker is invalid JSON", i)
		}
		if len(c.Checker) > MaxCheckerBytes {
			return fmt.Errorf("tests[%d].checker is too large", i)
		}
	}
	if err := validateDependencies(j.Tests, seen); err != nil {
		return err
	}
	if err := j.validateByProblem(); err != nil {
		return err
	}
	if len(j.Checker) > 0 && !json.Valid(j.Checker) {
		return errors.New("checker is invalid JSON")
	}
	if len(j.ExecutorConfig) > 0 && !json.Valid(j.ExecutorConfig) {
		return errors.New("executor_config is invalid JSON")
	}
	if err := validateLimits(j.Limits); err != nil {
		return fmt.Errorf("limits: %w", err)
	}
	if err := validateTransfer(j.Transfer); err != nil {
		return err
	}
	if j.Transfer.Kind == TransferTempDirectory && filepath.Clean(j.Transfer.RootPath) != j.ExpectedTempRoot() {
		return errors.New("temp_directory root_path must match submission_id and revision_no")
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

func validateDependencies(tests []TestCase, seen map[string]bool) error {
	state := make([]uint8, len(tests))
	index := make(map[string]int, len(tests))
	for i, test := range tests {
		index[test.CaseID] = i
	}
	var visit func(int) error
	visit = func(i int) error {
		switch state[i] {
		case 1:
			return fmt.Errorf("test dependency cycle at %q", tests[i].CaseID)
		case 2:
			return nil
		}
		state[i] = 1
		for _, dependency := range tests[i].DependsOn {
			if dependency == tests[i].CaseID {
				return fmt.Errorf("test %q depends on itself", tests[i].CaseID)
			}
			if !seen[dependency] {
				return fmt.Errorf("test %q depends on unknown case %q", tests[i].CaseID, dependency)
			}
			if err := visit(index[dependency]); err != nil {
				return err
			}
		}
		state[i] = 2
		return nil
	}
	for i := range tests {
		if err := visit(i); err != nil {
			return err
		}
	}
	return nil
}

func (j Job) validateByProblem() error {
	switch j.ProblemType {
	case ProblemTraditional:
		for i := range j.Tests {
			if j.Tests[i].Input == nil || j.Tests[i].ExpectedOutput == nil {
				return fmt.Errorf("traditional test %q requires input and expected_output", j.Tests[i].CaseID)
			}
		}
	case ProblemOutputOnly:
		for i := range j.Tests {
			if j.Tests[i].Input != nil {
				return fmt.Errorf("output-only test %q must not carry input", j.Tests[i].CaseID)
			}
			if j.Tests[i].ExpectedOutput == nil {
				return fmt.Errorf("output-only test %q requires expected_output", j.Tests[i].CaseID)
			}
		}
	case ProblemInteractive:
		var cfg InteractiveConfig
		if err := decodeStrict(j.ExecutorConfig, &cfg); err != nil {
			return fmt.Errorf("interactive executor_config: %w", err)
		}
		if err := validateObject(cfg.Interactor, j.Transfer.Kind); err != nil {
			return fmt.Errorf("interactor: %w", err)
		}
		if strings.TrimSpace(cfg.Language) == "" {
			return errors.New("interactor language is required")
		}
		if cfg.Protocol != "stdio" {
			return fmt.Errorf("unsupported interactive protocol %q", cfg.Protocol)
		}
		if cfg.InputTo != "user" && cfg.InputTo != "interactor" && cfg.InputTo != "none" {
			return fmt.Errorf("unsupported interactive input_to %q", cfg.InputTo)
		}
		if cfg.HandshakeTimeoutMs <= 0 {
			return errors.New("interactive handshake_timeout_ms must be positive")
		}
		if err := validateArgs("interactive user_args", cfg.UserArgs); err != nil {
			return err
		}
		if err := validateArgs("interactive interactor_args", cfg.InteractorArgs); err != nil {
			return err
		}
	case ProblemCommunication:
		var cfg CommunicationConfig
		if err := decodeStrict(j.ExecutorConfig, &cfg); err != nil {
			return fmt.Errorf("communication executor_config: %w", err)
		}
		if cfg.Participants < 2 {
			return errors.New("communication requires at least two participants")
		}
		if len(cfg.Roles) == 0 {
			return errors.New("communication roles are required")
		}
		if len(cfg.Roles) != cfg.Participants {
			return errors.New("communication roles and participants must match")
		}
		if cfg.Participants > MaxParticipants {
			return fmt.Errorf("communication participants must not exceed %d", MaxParticipants)
		}
		seenRoles := map[string]bool{}
		for i, role := range cfg.Roles {
			if !safeID(role.Role) {
				return fmt.Errorf("communication roles[%d].role is invalid", i)
			}
			if seenRoles[role.Role] {
				return fmt.Errorf("duplicate communication role %q", role.Role)
			}
			seenRoles[role.Role] = true
			if strings.TrimSpace(role.Language) == "" {
				return fmt.Errorf("communication roles[%d].language is required", i)
			}
			if err := validateObject(role.Source, j.Transfer.Kind); err != nil {
				return fmt.Errorf("communication roles[%d].source: %w", i, err)
			}
			if err := validateArgs(fmt.Sprintf("communication roles[%d].args", i), role.Args); err != nil {
				return err
			}
		}
		if cfg.Transport != "pipes" && cfg.Transport != "socket" {
			return fmt.Errorf("unsupported communication transport %q", cfg.Transport)
		}
		if cfg.Turns <= 0 {
			return errors.New("communication turns must be positive")
		}
		if cfg.ServerRole != "" && !seenRoles[cfg.ServerRole] {
			return fmt.Errorf("communication server_role %q is unknown", cfg.ServerRole)
		}
		if cfg.Handshake != "none" && cfg.Handshake != "hello" {
			return fmt.Errorf("unsupported communication handshake %q", cfg.Handshake)
		}
		if cfg.HandshakeTimeoutMs <= 0 {
			return errors.New("communication handshake_timeout_ms must be positive")
		}
		if cfg.Transport == "socket" && cfg.Handshake != "hello" {
			return errors.New("socket communication requires hello handshake")
		}
	}
	return nil
}

func validateArgs(name string, values []string) error {
	if len(values) > 64 {
		return fmt.Errorf("%s contains too many arguments", name)
	}
	for _, value := range values {
		if len(value) > 4096 || strings.Contains(value, "\x00") {
			return fmt.Errorf("%s contains an invalid argument", name)
		}
	}
	return nil
}

func validateTransfer(t TransferSpec) error {
	switch t.Kind {
	case TransferTempDirectory:
		if t.RootPath == "" {
			return errors.New("temp_directory requires root_path")
		}
		clean := filepath.Clean(t.RootPath)
		parent, submission := filepath.Split(filepath.Dir(clean))
		revision, err := strconv.ParseInt(filepath.Base(clean), 10, 64)
		if filepath.Clean(parent) != "/tmp/problem" || !safeID(submission) || err != nil || revision < 0 {
			return errors.New("temp_directory root_path must be /tmp/problem/<submission_id>/<revision_no>")
		}
	case TransferHTTPDownload:
		if t.BaseURL == "" {
			return errors.New("http_download requires base_url")
		}
	case TransferRemoteAdapter:
		// A deployment may inject a named adapter in the Worker service.
	default:
		return fmt.Errorf("unsupported transfer kind %q", t.Kind)
	}
	return nil
}

func validateObject(ref ObjectRef, transferKind string) error {
	if ref.Path == "" {
		return errors.New("path is required")
	}
	if len(ref.Path) > MaxPathBytes {
		return errors.New("object path is too long")
	}
	if !ValidRelativePath(ref.Path) {
		return fmt.Errorf("unsafe object path %q", ref.Path)
	}
	if len(ref.SHA256) != 64 || strings.ToLower(ref.SHA256) != ref.SHA256 {
		return errors.New("sha256 must be 64 lowercase hexadecimal characters")
	}
	for _, ch := range ref.SHA256 {
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')) {
			return errors.New("sha256 must be hexadecimal")
		}
	}
	if ref.SizeBytes < 0 {
		return errors.New("size_bytes must not be negative")
	}
	if ref.SizeBytes > MaxObjectBytes {
		return errors.New("size_bytes is too large")
	}
	expectedKind := ObjectTempFile
	switch transferKind {
	case TransferHTTPDownload:
		expectedKind = ObjectHTTP
	case TransferRemoteAdapter:
		expectedKind = ObjectRemote
	}
	if ref.TransferKind != expectedKind {
		return fmt.Errorf("object transfer_kind must be %s", expectedKind)
	}
	return nil
}

func ValidRelativePath(p string) bool {
	if p == "" || p == "." || p == ".." || strings.Contains(p, "\x00") || strings.Contains(p, "\\") {
		return false
	}
	if filepath.IsAbs(p) || !pathHasParentSegment(p) || strings.Contains(p, "//") {
		return false
	}
	return filepath.ToSlash(filepath.Clean(p)) == p
}

func pathHasParentSegment(p string) bool {
	for _, part := range strings.Split(p, "/") {
		if part == ".." || part == "." {
			return false
		}
	}
	return true
}

func safeID(id string) bool { return safeIDPattern.MatchString(id) }

func decodeStrict(data []byte, target any) error {
	if len(data) == 0 {
		return errors.New("is required")
	}
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(target); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("has trailing data")
	}
	return nil
}

// ExpectedTempRoot returns the only root accepted for the temp_directory
// transfer adapter. It is part of the protocol, not an executor path.
func (j Job) ExpectedTempRoot() string {
	if j.SubmissionID == "" {
		return ""
	}
	return filepath.Clean("/tmp/problem/" + j.SubmissionID + "/" + strconv.FormatInt(j.RevisionNo, 10))
}

// ResolveTempObject returns ref.Path securely joined to this job's immutable
// transfer root. Symlinks and paths outside the root are rejected.
func (j Job) ResolveTempObject(ref ObjectRef) (string, error) {
	if j.Transfer.Kind != TransferTempDirectory {
		return "", fmt.Errorf("job transfer kind is %q, not temp_directory", j.Transfer.Kind)
	}
	if ref.TransferKind != ObjectTempFile {
		return "", fmt.Errorf("object transfer_kind is %q, not temp_file", ref.TransferKind)
	}
	if err := validateObject(ref, j.Transfer.Kind); err != nil {
		return "", err
	}
	root := j.ExpectedTempRoot()
	if filepath.Clean(j.Transfer.RootPath) != root {
		return "", fmt.Errorf("temp transfer root is outside the submission revision directory")
	}
	info, err := os.Lstat(root)
	if err != nil {
		return "", fmt.Errorf("inspect transfer root: %w", err)
	}
	if !info.IsDir() {
		return "", errors.New("transfer root is not a directory")
	}
	absolute := filepath.Join(root, filepath.FromSlash(ref.Path))
	current := root
	parts := strings.Split(ref.Path, "/")
	for i, part := range parts {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil {
			return "", fmt.Errorf("inspect object component %d: %w", i, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("symlink in object path")
		}
		if i < len(parts)-1 && !info.IsDir() {
			return "", errors.New("object parent is not a directory")
		}
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err == nil && resolvedRoot != root {
		return "", errors.New("transfer root changed")
	}
	return absolute, nil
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
			VerdictOutputLimit, VerdictRuntimeError, VerdictCompileError, VerdictSystemError:
		default:
			return fmt.Errorf("case_results[%d] has invalid verdict %q", i, c.Verdict)
		}
		if c.TimeMS < 0 || c.MemoryKB < 0 || c.OutputBytes < 0 {
			return fmt.Errorf("case_results[%d] has negative resource usage", i)
		}
		if c.ExitCode < -1 || c.ExitCode > 255 {
			return fmt.Errorf("case_results[%d] has invalid exit code", i)
		}
		if len(c.Stderr) > 4096 || len(c.CheckerMessage) > 4096 || len(c.Message) > 4096 {
			return fmt.Errorf("case_results[%d] message exceeds the result limit", i)
		}
		if len(c.Output) > MaxArtifactBytes || len(c.Feed) > MaxArtifactBytes {
			return fmt.Errorf("case_results[%d] artifact exceeds the result limit", i)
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
	default:
		return fmt.Errorf("invalid verdict %q", r.Verdict)
	}
	if len(r.CompileError) > 16<<10 || len(r.Message) > 4096 || len(r.SandboxName) > 64 {
		return errors.New("result message exceeds the result limit")
	}
	if r.StartedAt.IsZero() || r.FinishedAt.IsZero() {
		return errors.New("result timestamps are required")
	}
	if r.FinishedAt.Before(r.StartedAt) {
		return errors.New("finished_at precedes started_at")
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
