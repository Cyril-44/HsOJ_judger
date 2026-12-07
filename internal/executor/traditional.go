package executor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/cyril/HsOJ_judger/internal/checker"
	"github.com/cyril/HsOJ_judger/internal/compiler"
	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
	"github.com/cyril/HsOJ_judger/internal/scheduler"
)

type TraditionalExecutor struct{}

func (TraditionalExecutor) Kind() string { return judge.ProblemTraditional }

func (TraditionalExecutor) Execute(ctx context.Context, request Request) judge.JobResult {
	start := time.Now()
	job := request.Job
	if request.Runner == nil || request.Compiler.Runner == nil {
		return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, "sandbox is not configured"), start, time.Now())
	}
	definition, ok := languageDefinition(request, job.Language)
	if !ok {
		return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, "language is not configured"), start, time.Now())
	}

	unit, err := assembleUnit(ctx, request.Files, job, judge.RoleMain, definition.Extension)
	if err != nil {
		return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, fetchFailure(err)), start, time.Now())
	}
	build, outcome := compileAssembled(ctx, request, job.Language, definition, unit, "objects")
	if build == nil {
		return compileTerminal(ctx, request, outcome, start)
	}
	defer build.Cleanup()
	request.report(judge.ProgressCompiled, -1, nil)

	var plan *checkerPlan
	if !job.RunOnly {
		plan, err = prepareChecker(ctx, request)
		if err != nil {
			return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, err.Error()), start, time.Now())
		}
		if plan.build != nil {
			defer plan.build.Cleanup()
		}
	}

	results := runCases(ctx, request, func(ctx context.Context, index int) judge.CaseResult {
		return runTraditionalCase(ctx, request, index, build, plan)
	})
	return terminalResult(job, overallVerdict(results), results, start, time.Now())
}

type checkerPlan struct {
	config checker.Config
	// executable is set for testlib checkers.
	executable string
	build      *compiler.FileBuild
}

// prepareChecker resolves the job's checker config, compiling the testlib
// checker binary once per job when configured.
func prepareChecker(ctx context.Context, request Request) (*checkerPlan, error) {
	job := request.Job
	cfg := checker.Config{Kind: checker.KindDefault}
	if job.Config.Checker != nil {
		switch job.Config.Checker.Kind {
		case "", judge.CheckerDefault:
			cfg.Kind = checker.KindDefault
		case judge.CheckerToken:
			cfg.Kind = checker.KindToken
		case judge.CheckerTestlib:
			cfg.Kind = checker.KindTestlib
		default:
			return nil, errors.New("invalid checker kind")
		}
	}
	plan := &checkerPlan{config: cfg}
	if cfg.Kind != checker.KindTestlib {
		return plan, nil
	}
	if job.Config.Checker == nil || job.Config.Checker.Source == nil {
		return nil, errors.New("testlib checker requires a source file")
	}
	entry, err := request.Files.Entry(job.Config.Checker.Source.FileID, judge.FileChecker)
	if err != nil {
		return nil, errors.New("checker file is missing")
	}
	build, outcome := compileTestlibProgram(ctx, request, request.Files, entry, request.WorkRoot, "checker")
	if build == nil {
		defer outcome.Cleanup()
		if outcome.Failure == compiler.FailureCompileError {
			message, _ := wireText(outcome.Message, 512)
			return nil, fmt.Errorf("checker compilation failed: %s", message)
		}
		return nil, errors.New("checker preparation failed")
	}
	plan.build = build
	plan.executable = build.Executable
	return plan, nil
}

// compileUnit compiles an assembled unit through the shared cache.
func compileAssembled(ctx context.Context, request Request, language string, definition compiler.Language, unit *compileUnit, workspace string) (*compiler.FileBuild, compiler.FileResult) {
	return compileFromPath(ctx, request, language, definition, unit.Path, unit.SHA, unit.IncludeFiles, unit.CacheKey, workspace)
}

// compileFromPath compiles through the shared cache; workspaceName is joined
// under the job work root so it can never escape into the process CWD.
// LanguageVersion/LanguageOptions are applied here so traditional,
// interactive, and communication submissions all honor them.
func compileFromPath(ctx context.Context, request Request, language string, definition compiler.Language, sourcePath, sourceSHA string, includes map[string]string, cacheKey, workspaceName string) (*compiler.FileBuild, compiler.FileResult) {
	var err error
	definition, err = definition.ForVersion(request.Job.LanguageVersion)
	if err != nil {
		return nil, compiler.FileResult{Failure: compiler.FailureConfiguration, Message: err.Error()}
	}
	definition = applyLanguageConfig(language, definition, request.Job)
	workspace := filepath.Join(request.WorkRoot, workspaceName)
	if err := os.MkdirAll(workspace, 0700); err != nil {
		return nil, compiler.FileResult{Failure: compiler.FailureSandbox, Message: "create object workspace failed"}
	}
	// C/C++ submissions may reach testlib.h through a provided header (for
	// example an interaction.h wrapper), so it is staged for every C/C++
	// compile alongside any declared config.headers.
	stagedTestlib := false
	if isCFamily(definition.Extension) && request.TestlibDir != "" {
		if includes == nil {
			includes = make(map[string]string, 1)
		}
		if _, ok := includes["testlib.h"]; !ok {
			includes["testlib.h"] = filepath.Join(request.TestlibDir, "testlib.h")
			stagedTestlib = true
		}
	}
	if stagedTestlib && cacheKey == "" && request.TestlibSHA != "" {
		// The compiled unit silently includes testlib.h; fold its digest into
		// the cache identity so a testlib upgrade invalidates these entries.
		sum := sha256.Sum256([]byte(sourceSHA + "\x00" + request.TestlibSHA))
		cacheKey = hex.EncodeToString(sum[:])
	}
	result := request.Compiler.Compile(ctx, compiler.FileRequest{
		Language: language, Definition: definition, SourcePath: sourcePath,
		SourceSHA: sourceSHA, IncludeFiles: includes, CacheKey: cacheKey,
		WorkDir: request.WorkRoot, Limits: request.Job.Limits,
	})
	if result.Failure != compiler.FailureNone {
		return nil, result
	}
	return result.Build, result
}

func runTraditionalCase(ctx context.Context, request Request, index int, build *compiler.FileBuild, plan *checkerPlan) (returned judge.CaseResult) {
	job := request.Job
	test := job.Tests[index]
	base := caseResult(job, index, test, judge.VerdictRuntimeError, 0)
	caseDir, err := os.MkdirTemp(request.WorkRoot, "case-")
	if err != nil {
		base.Verdict, base.Message = judge.VerdictSystemError, "create case workspace failed"
		return base
	}
	defer os.RemoveAll(caseDir)
	privateDir, err := os.MkdirTemp(request.WorkRoot, "private-")
	if err != nil {
		base.Verdict, base.Message = judge.VerdictSystemError, "create private case workspace failed"
		return base
	}
	defer os.RemoveAll(privateDir)
	actual := filepath.Join(privateDir, "actual")
	runDir := filepath.Join(caseDir, "run")
	stderrPath := filepath.Join(runDir, "stderr")
	defer func() {
		artifactCtx, cancel := artifactContext(ctx)
		defer cancel()
		storeCaseArtifact(artifactCtx, request, &returned, "output", actual)
		storeCaseArtifact(artifactCtx, request, &returned, "stderr", stderrPath)
		storeCheckerMessage(artifactCtx, request, &returned, caseDir)
	}()

	input := filepath.Join(privateDir, "input")
	answer := filepath.Join(privateDir, "answer")
	// The contestant output lives beside input/answer so a single read-only
	// mount exposes all three files to a testlib checker.
	if err := os.MkdirAll(runDir, 0755); err != nil {
		base.Verdict, base.Message = judge.VerdictSystemError, "create run workspace failed"
		return base
	}
	if err := stageCaseFile(ctx, request, test.Input, judge.FileInput, input, "input"); err != nil {
		return fetchCaseFailure(base, err)
	}
	// 文件 IO 重定向：把测试点输入复制为运行目录里的命名输入文件，
	// 程序读它、写同名输出文件；评测读输出文件作为 contestant 输出。
	fileIO := job.Config.FileIO
	if fileIO != nil {
		if err := copyFileSimple(input, filepath.Join(runDir, fileIO.Input)); err != nil {
			base.Verdict, base.Message = judge.VerdictSystemError, "stage file-io input failed"
			return base
		}
	}
	if !job.RunOnly {
		if err := stageCaseFile(ctx, request, test.Answer, judge.FileAnswer, answer, "answer"); err != nil {
			return fetchCaseFailure(base, err)
		}
	}
	program, args, err := stageProgram(build, caseDir)
	if err != nil {
		base.Verdict, base.Message = judge.VerdictSystemError, "prepare program failed"
		return base
	}

	lease, err := leaseCPU(ctx, request)
	if err != nil {
		base.Verdict, base.Message = judge.VerdictSystemError, "cpu allocation failed"
		return base
	}
	defer lease.Release()
	limits := caseLimits(job, test)
	args, env, runtimeLimits := contestantRuntime(job.Language, limits, args)
	command := sandbox.Command{
		Program: program, Args: args, Dir: runDir,
		Limits: runtimeLimits, Env: env,
		StdinPath: input, StdoutPath: actual, StderrPath: stderrPath,
		CPU: lease.CPU, HasCPU: true,
		Mounts: []sandbox.Mount{{Host: filepath.Join(caseDir, "program"), Container: filepath.Join(caseDir, "program"), ReadOnly: true}},
	}
	if fileIO != nil {
		// 程序自己打开文件：不给管道 stdin/stdout；运行目录可写，
		// 输出文件落在运行后由评测侧读取。
		command.StdinPath = ""
		command.StdoutPath = ""
	}
	result := request.Runner.Run(ctx, command)
	fileIOMissing := false
	if fileIO != nil {
		// 把程序写出的输出文件搬到 contestant 输出位置，评测管道不变。
		if copyErr := copyFileLimit(filepath.Join(runDir, fileIO.Output), actual, 0600, limits.Output()); copyErr != nil {
			fileIOMissing = true
			if errors.Is(copyErr, errSize) {
				result.OutputLimit = true
			}
		}
	}
	base.TimeMS = milliseconds(result.CPUTime)
	base.WallTimeMS = milliseconds(result.Elapsed)
	base.MemoryKB = result.MaxMemoryKB
	base.OutputBytes = fileSize(actual)
	base.ExitCode = normalizeExitCode(result.ExitCode)
	finish := func() judge.CaseResult { return base }
	verdict, message := classifyExecution(result, stderrPath)
	base.Verdict, base.Message = verdict, message
	if verdict != judge.VerdictAccepted {
		return finish()
	}
	if job.RunOnly {
		base.Score = 100
		return finish()
	}
	if fileIOMissing {
		// 程序正常结束但没写输出文件：视为答案错误而不是系统错误。
		base.Verdict, base.Message = judge.VerdictWrongAnswer, "file-io output file was not created"
		return finish()
	}

	outcome := (checker.Evaluator{Config: plan.config, Runner: request.Runner}).Check(ctx, checker.FileRequest{
		InputPath: input, AnswerPath: answer, ActualPath: actual, WorkDir: caseDir,
		CPU: lease.CPU, HasCPU: true,
		PrivateDir: privateDir, ExecutablePath: plan.executable, Limits: caseLimits(job, test),
	})
	if outcome.Fatal {
		base.Verdict, base.Message = judge.VerdictSystemError, outcome.Message
		return finish()
	}
	if !outcome.Accepted {
		base.Verdict = judge.VerdictWrongAnswer
		if plan.config.Kind != checker.KindDefault {
			base.Message = outcome.Message
		}
		base.CheckerMessage = outcome.Message
		return finish()
	}
	base.Score = clampScore(outcome.Score)
	base.CheckerMessage = outcome.Message
	return finish()
}

// stageCaseFile materializes an optional test file; missing references mean
// an empty file, matching "缺省即空输入/空答案".
func stageCaseFile(ctx context.Context, request Request, fileID, kind, destination, name string) error {
	if fileID == "" {
		return os.WriteFile(destination, nil, 0644)
	}
	if !safeBaseName(name) {
		return fmt.Errorf("unsafe staged file name %q", name)
	}
	entry, err := request.Files.Entry(fileID, kind)
	if err != nil {
		return fmt.Errorf("%w: %v", errPath, err)
	}
	// Test data lives only in the case directory, which is removed when that
	// case is complete. The loader still verifies the object before publishing
	// it at destination, avoiding a job-lifetime cache plus a second copy.
	if err := os.MkdirAll(filepath.Dir(destination), 0700); err != nil {
		return err
	}
	return request.Files.Loader.Load(ctx, request.Files.Job.Storage, entry, destination)
}

func fetchCaseFailure(base judge.CaseResult, err error) judge.CaseResult {
	base.Verdict = judge.VerdictSystemError
	switch {
	case errors.Is(err, errChecksum):
		base.Message = "object checksum mismatch"
	case errors.Is(err, errSize):
		base.Message = "object size mismatch"
	case errors.Is(err, errPath):
		base.Message = "unsafe object reference"
	default:
		base.Message = "object transfer failed"
	}
	return base
}

func fetchFailure(err error) string {
	switch {
	case errors.Is(err, errChecksum):
		return "object checksum mismatch"
	case errors.Is(err, errSize):
		return "object size mismatch"
	case errors.Is(err, errPath):
		return "unsafe object reference"
	default:
		return "object transfer failed"
	}
}

func stageProgram(build *compiler.FileBuild, caseDir string) (string, []string, error) {
	programDir := filepath.Join(caseDir, "program")
	if err := os.MkdirAll(programDir, 0755); err != nil {
		return "", nil, err
	}
	// UMask=0077 otherwise leaves this nested directory at 0700. The
	// sandbox changes the mounted root's mode, but its distinct UID must
	// also be able to traverse the program directory below that root.
	if err := os.Chmod(programDir, 0755); err != nil {
		return "", nil, err
	}
	binary := build.Executable
	if binary != "" {
		destination := filepath.Join(programDir, "program")
		if err := copyBinary(binary, destination); err != nil {
			return "", nil, err
		}
		binary = destination
	}
	if len(build.Run) == 0 {
		return "", nil, errors.New("empty run command")
	}
	program := build.Run[0]
	if program == build.Executable {
		program = binary
	}
	args := make([]string, len(build.Run)-1)
	source := filepath.Join(programDir, "submission")
	for i, arg := range build.Run[1:] {
		if arg == build.Executable && binary != "" {
			arg = binary
		}
		if arg == build.SourcePath {
			if err := copyFileSimple(build.SourcePath, source); err != nil {
				return "", nil, err
			}
			arg = source
		}
		args[i] = arg
	}
	return program, args, nil
}

func leaseCPU(ctx context.Context, request Request) (*scheduler.Lease, error) {
	if request.Allocator == nil {
		return nil, errors.New("cpu allocator is not configured")
	}
	return request.Allocator.Lease(ctx)
}

func classifyExecution(result sandbox.Result, stderrPath string) (judge.Verdict, string) {
	switch {
	case result.SandboxError:
		return judge.VerdictSystemError, "sandbox failed"
	case result.TimedOut:
		return judge.VerdictTimeLimit, "time limit exceeded"
	case result.MemoryLimit:
		return judge.VerdictMemoryLimit, "memory limit exceeded"
	case result.OutputLimit:
		return judge.VerdictOutputLimit, "output limit exceeded"
	case result.ExitCode != 0 || result.Err != nil:
		message := boundedFileMessage(stderrPath, 4096)
		if message == "" {
			message = "runtime error"
		}
		return judge.VerdictRuntimeError, message
	default:
		return judge.VerdictAccepted, ""
	}
}

func compileTerminal(ctx context.Context, request Request, outcome compiler.FileResult, start time.Time) judge.JobResult {
	job := request.Job
	defer outcome.Cleanup()
	verdict := judge.VerdictCompileError
	if outcome.Failure != compiler.FailureCompileError && outcome.Failure != compiler.FailureTimeLimit &&
		outcome.Failure != compiler.FailureOutputLimit && outcome.Failure != compiler.FailureMemoryLimit {
		verdict = judge.VerdictSystemError
	}
	cases := allCases(job, verdict, "compilation failed")
	message, _ := wireText(outcome.Message, judge.MaxCheckerBytes)
	if len(cases) > 0 && message != "" {
		cases[0].Message, _ = wireText(message, 4096)
	}
	result := terminalResult(job, verdict, cases, start, time.Now())
	if verdict == judge.VerdictCompileError && request.Artifacts != nil && outcome.DiagnosticPath != "" {
		ref, err := uploadCompileArtifact(ctx, request, outcome.DiagnosticPath)
		if err != nil {
			return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, "store artifact failed"), start, time.Now())
		}
		result.CompileFile = ref
		result.Message = ""
		for i := range result.CaseResults {
			result.CaseResults[i].Message = ""
		}
	}
	return result
}

func uploadCompileArtifact(ctx context.Context, request Request, path string) (*judge.ArtifactRef, error) {
	if request.Artifacts == nil || path == "" {
		return nil, nil
	}
	artifactCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ref, err := request.Artifacts.Store(artifactCtx, request.Job, "", "compileOutput", path)
	if err != nil {
		return nil, err
	}
	if ref == nil {
		return nil, errors.New("artifact store returned no reference")
	}
	return ref, nil
}

func markRemainingAfterFatal(job judge.Job, results []judge.CaseResult, failed int) {
	for i := range results {
		if i != failed && results[i].Verdict == judge.Verdict("") {
			results[i] = caseResult(job, i, job.Tests[i], judge.VerdictSystemError, 0)
			results[i].Message = "not run after system error"
		}
	}
}

func overallVerdict(results []judge.CaseResult) judge.Verdict {
	for _, result := range results {
		if result.Verdict == judge.VerdictSystemError {
			return judge.VerdictSystemError
		}
	}
	for _, result := range results {
		if result.Verdict != judge.VerdictAccepted && result.Verdict != judge.VerdictSkipped {
			return result.Verdict
		}
	}
	return judge.VerdictAccepted
}

func milliseconds(duration time.Duration) int64 {
	if duration < 0 {
		return 0
	}
	return duration.Milliseconds()
}

func normalizeExitCode(code int) int {
	if code < -1 {
		return -1
	}
	if code > 255 {
		return 255
	}
	return code
}

func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

func copyBinary(source, destination string) error {
	if err := copyFileSimple(source, destination); err != nil {
		return err
	}
	return os.Chmod(destination, 0755)
}

func mustMarshal(value any) []byte {
	data, err := json.Marshal(value)
	if err != nil {
		return []byte("{}")
	}
	return data
}

func isCFamily(extension string) bool {
	switch extension {
	case ".c", ".cpp", ".cc", ".cxx":
		return true
	}
	return false
}

const hsojCompileFlag = "-DHSOJ"

// applyLanguageConfig rewrites the language definition per the job's
// language_version (cpp/c -std selection) and appends language_options to the
// compile argv. The transformed definition participates in the compile-cache
// fingerprint, so different versions/options never share cache entries.
func applyLanguageConfig(language string, def compiler.Language, job judge.Job) compiler.Language {
	extra := []string{}
	if strings.TrimSpace(job.LanguageOptions) != "" {
		extra = strings.Fields(job.LanguageOptions)
	}
	if len(def.Compile) == 0 {
		return def
	}
	compile := append([]string(nil), def.Compile...)
	if isCFamily(def.Extension) && !slices.Contains(compile, hsojCompileFlag) && !slices.Contains(extra, hsojCompileFlag) {
		compile = append(compile, hsojCompileFlag)
	}
	prefix := ""
	switch language {
	case "cpp":
		prefix = "-std=c++"
	case "c":
		prefix = "-std=c"
	}
	if prefix != "" && job.LanguageVersion != "" {
		for i, arg := range compile {
			if strings.HasPrefix(arg, "-std=") {
				compile[i] = prefix + job.LanguageVersion
				break
			}
		}
	}
	compile = append(compile, extra...)
	def.Compile = compile
	return def
}
