package executor

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/cyril/HsOJ_judger/internal/checker"
	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
)

// TcClassExecutor grades TopCoder-style class submissions. The pipeline is the
// batch one (compile once, run one process per test, compare stdout with the
// answer file), plus a per-language harness: either the problem-provided
// grader file or a worker-generated driver built from config.grader_signature.
type TcClassExecutor struct{}

func (TcClassExecutor) Kind() string { return judge.ProblemTcClass }

type tcBuild struct {
	// program is the sandbox-visible command for one case run.
	program string
	args    []string
	// dir is the working directory for runs.
	dir string
	// adjust mutates the per-case sandbox limits (JVM headroom).
	adjust func(limits *sandbox.Limits)
}

func (TcClassExecutor) Execute(ctx context.Context, request Request) judge.JobResult {
	start := time.Now()
	job := request.Job
	if request.Runner == nil || request.Compiler.Runner == nil {
		return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, "sandbox is not configured"), start, time.Now())
	}
	var signature *tcSignature
	var signatureErr error
	if strings.TrimSpace(job.Config.GraderSignature) != "" {
		signature, signatureErr = parseTcSignature(job.Config.GraderSignature)
	}
	build, compileMessage := tcCompile(ctx, request, signature, signatureErr)
	if build == nil {
		return tcCompileTerminal(job, compileMessage, start)
	}

	plan, err := prepareChecker(ctx, request)
	if err != nil {
		return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, err.Error()), start, time.Now())
	}
	if plan.build != nil {
		defer plan.build.Cleanup()
	}

	results := make([]judge.CaseResult, len(job.Tests))
	for i := range job.Tests {
		results[i] = tcRunCase(ctx, request, plan, build, i)
		if results[i].Verdict == judge.VerdictSystemError {
			markRemainingAfterFatal(job, results, i)
			break
		}
	}
	return terminalResult(job, overallVerdict(results), results, start, time.Now())
}

func tcCompileTerminal(job judge.Job, message string, start time.Time) judge.JobResult {
	cases := allCases(job, judge.VerdictCompileError, "compilation failed")
	if len(message) <= 4096 {
		cases[0].Message = message
	}
	result := terminalResult(job, judge.VerdictCompileError, cases, start, time.Now())
	result.CompileError = truncateCompileLog(message)
	return result
}

func truncateCompileLog(message string) string {
	if len(message) > 16<<10 {
		return message[:16<<10]
	}
	return message
}

// tcCompile stages the submission (and optional grader), generates the
// harness when needed, and compiles everything inside the sandbox.
func tcCompile(ctx context.Context, request Request, signature *tcSignature, signatureErr error) (*tcBuild, string) {
	job := request.Job
	spec := sourceByRole(job, judge.RoleMain)
	if spec == nil {
		return nil, "submission source is missing"
	}
	buildDir := filepath.Join(request.WorkRoot, "build")
	if err := os.MkdirAll(buildDir, 0755); err != nil {
		return nil, "create build workspace failed"
	}

	ext := map[string]string{"cpp": ".cpp", "java": ".java", "pascal": ".pas"}[job.Language]
	sourcePath, err := request.Files.Path(ctx, spec.FileID, judge.FileSource, "user"+ext)
	if err != nil {
		return nil, fetchFailure(err)
	}
	source, err := os.ReadFile(sourcePath)
	if err != nil {
		return nil, "read submission failed"
	}

	var runProgram string
	var runArgs []string
	var userKeepInline bool
	switch job.Language {
	case "cpp":
		files := []string{}
		if job.Config.Grader != nil {
			graderPath, err := request.Files.Path(ctx, job.Config.Grader.FileID, judge.FileHarness, "grader.cpp")
			if err != nil {
				return nil, fetchFailure(err)
			}
			if err := copyFileSimple(graderPath, filepath.Join(buildDir, "grader.cpp")); err != nil {
				return nil, "stage grader failed"
			}
			graderSource, _ := os.ReadFile(graderPath)
			if strings.Contains(string(graderSource), "tc_user_source.inc") {
				// Include-style grader: it pulls the submission in itself.
				if err := os.WriteFile(filepath.Join(buildDir, "tc_user_source.inc"), source, 0644); err != nil {
					return nil, "stage submission failed"
				}
				files = append(files, "grader.cpp")
			} else {
				// Independent-main grader: two translation units. The
				// submission TU needs -fkeep-inline-functions because
				// class-body member functions are implicitly inline and
				// would otherwise emit no linkable symbols.
				if err := os.WriteFile(filepath.Join(buildDir, "user.cpp"), source, 0644); err != nil {
					return nil, "stage submission failed"
				}
				files = append(files, "user.cpp", "grader.cpp")
				userKeepInline = true
			}
		} else {
			if signature == nil {
				if signatureErr != nil {
					return nil, signatureErr.Error()
				}
				return nil, "tc_class requires config.grader_signature when no grader file is provided"
			}
			name := tcClassName(string(source), cppClassNamePattern)
			if name == "" {
				return nil, "cannot find a class declaration in the submission"
			}
			if err := os.WriteFile(filepath.Join(buildDir, "tc_user_source.inc"), source, 0644); err != nil {
				return nil, "stage submission failed"
			}
			main := tcCppMain(name, signature)
			if err := os.WriteFile(filepath.Join(buildDir, "tc_main.cpp"), []byte(main), 0644); err != nil {
				return nil, "stage harness failed"
			}
			files = append(files, "tc_main.cpp")
		}
		args := append([]string{"/usr/bin/g++", "-std=" + tcCppStd(job.LanguageVersion), "-O2", "-pipe", "-w", "-I."}, files...)
		if userKeepInline {
			args = append(args, "-fkeep-inline-functions")
		}
		args = append(args, "-o", "program")
		// After the sources: g++ linker options such as -lfoo are order-sensitive.
		args = append(args, tcExtraArgs(job)...)
		if message := tcSandboxCompile(ctx, request, buildDir, args); message != "" {
			return nil, message
		}
		runProgram = filepath.Join(buildDir, "program")

	case "java":
		if job.Config.Grader == nil && signature == nil {
			return nil, "tc_class requires config.grader_signature when no grader file is provided"
		}
		name := tcClassName(string(source), javaClassNamePattern)
		if name == "" {
			return nil, "cannot find a class declaration in the submission"
		}
		if public := javaPublicClass.FindStringSubmatch(string(source)); public != nil && public[1] != name {
			return nil, "submission declares more than one public class"
		}
		staged := filepath.Join(buildDir, name+".java")
		if err := os.WriteFile(staged, source, 0644); err != nil {
			return nil, "stage submission failed"
		}
		entry := "TCRunner"
		sources := []string{name + ".java"}
		if job.Config.Grader != nil {
			graderPath, err := request.Files.Path(ctx, job.Config.Grader.FileID, judge.FileHarness, "grader.java")
			if err != nil {
				return nil, fetchFailure(err)
			}
			graderSource, err := os.ReadFile(graderPath)
			if err != nil {
				return nil, "read grader failed"
			}
			graderName := tcClassName(string(graderSource), javaPublicClass)
			if graderName == "" {
				return nil, "cannot find a public class in the grader"
			}
			entry = graderName
			if err := copyFileSimple(graderPath, filepath.Join(buildDir, graderName+".java")); err != nil {
				return nil, "stage grader failed"
			}
			sources = append(sources, graderName+".java")
		} else {
			runner := filepath.Join(buildDir, "TCRunner.java")
			if err := os.WriteFile(runner, []byte(tcJavaRunner(name, signature)), 0644); err != nil {
				return nil, "stage harness failed"
			}
			sources = append(sources, "TCRunner.java")
		}
		args := append([]string{resolveBinary("javac"), "-J-Xmx512m", "--release", tcJavaRelease(job.LanguageVersion), "-nowarn", "-d", "."}, sources...)
		args = append(args, tcExtraArgs(job)...)
		if message := tcSandboxCompile(ctx, request, buildDir, args); message != "" {
			return nil, message
		}
		runProgram = resolveBinary("java")
		runArgs = append([]string{"-cp", buildDir}, entry)

	case "pascal":
		if job.Config.Grader == nil && signature == nil {
			return nil, "tc_class requires config.grader_signature when no grader file is provided"
		}
		unit := pascalUnitPattern.FindStringSubmatch(string(source))
		if unit == nil {
			return nil, "pascal submissions must declare a unit"
		}
		staged := filepath.Join(buildDir, unit[1]+".pas")
		if err := os.WriteFile(staged, source, 0644); err != nil {
			return nil, "stage submission failed"
		}
		var sources []string
		if job.Config.Grader != nil {
			graderPath, err := request.Files.Path(ctx, job.Config.Grader.FileID, judge.FileHarness, "grader.pas")
			if err != nil {
				return nil, fetchFailure(err)
			}
			if err := copyFileSimple(graderPath, filepath.Join(buildDir, "grader.pas")); err != nil {
				return nil, "stage grader failed"
			}
			sources = append(sources, "grader.pas")
		} else {
			main := filepath.Join(buildDir, "tcmain.pas")
			if err := os.WriteFile(main, []byte(tcPascalMain(unit[1], signature)), 0644); err != nil {
				return nil, "stage harness failed"
			}
			sources = append(sources, "tcmain.pas")
		}
		// The fpc backend resolves unit paths relative to the working
		// directory; everything is staged inside buildDir so relative names
		// survive the sandbox view of the workspace.
		backend := resolveFpc()
		// fpc options must come before the source names: anything trailing is
		// parsed as another source file.
		args := append([]string{backend, "-O2", "-Fu.", "-oprogram"}, tcExtraArgs(job)...)
		args = append(args, sources...)
		if rtl := fpcRTLDir(backend); rtl != "" {
			// The sandbox has no fpc.cfg; without the RTL unit path even
			// `uses SysUtils` fails to compile.
			args = append(args, "-Fu"+rtl)
		}
		if message := tcSandboxCompile(ctx, request, buildDir, args); message != "" {
			return nil, message
		}
		runProgram = filepath.Join(buildDir, "program")

	default:
		return nil, "unsupported tc_class language"
	}

	if _, err := os.Stat(runProgram); err != nil && job.Language != "java" {
		return nil, "compiler produced no runnable output"
	}
	build := &tcBuild{program: runProgram, args: runArgs, dir: buildDir}
	if job.Language == "java" {
		build.adjust = func(limits *sandbox.Limits) {
			// JVM needs threads and virtual address space well above the heap.
			limits.Processes = maxInt(limits.Processes, 128)
			limits.MemoryBytes = maxI64(limits.MemoryBytes*4, 1<<30)
		}
	}
	return build, ""
}

// resolveFpc locates the real fpc backend compiler (ppcx64). The fpc driver
// re-execs the backend via PATH lookup, which does not survive the sandbox;
// the backend binary accepts the same command line.
func resolveFpc() string {
	// The version directory must be numeric: alternative links such as
	// "default" point into /etc/alternatives and cannot resolve inside the
	// sandbox (it does not mount /etc), even though they resolve on the host.
	versionDirPattern := regexp.MustCompile(`/fpc/([0-9]+(?:\.[0-9]+)*)/ppcx64$`)
	matches, _ := filepath.Glob("/usr/lib/*/fpc/*/ppcx64")
	best := ""
	for _, match := range matches {
		if !versionDirPattern.MatchString(match) {
			continue
		}
		if best == "" || match > best {
			best = match
		}
	}
	if best != "" {
		return best
	}
	return resolveBinary("fpc")
}

// fpcRTLDir derives the RTL unit directory from the backend path. The sandbox
// has no /etc/fpc.cfg, so the RTL must be passed with an explicit -Fu.
func fpcRTLDir(backend string) string {
	// backend: /usr/lib/<multiarch>/fpc/<version>/ppcx64 -> version dir
	base := filepath.Dir(backend)
	if rtlMatches, _ := filepath.Glob(filepath.Join(base, "units", "*", "rtl")); len(rtlMatches) > 0 {
		return rtlMatches[0]
	}
	return ""
}

// resolveBinary resolves a PATH lookup and any symlink chain to a real path:
// sandboxed execve cannot follow links into /etc/alternatives because the
// sandbox does not mount /etc.
func resolveBinary(name string) string {
	path, err := exec.LookPath(name)
	if err != nil {
		return name
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return path
}

// tcExtraArgs splits job.LanguageOptions on whitespace into compiler argv
// entries. The server validates the charset; the worker only bounds and
// splits, always staying with a fixed argv array (never a shell string).
func tcExtraArgs(job judge.Job) []string {
	if strings.TrimSpace(job.LanguageOptions) == "" {
		return nil
	}
	return strings.Fields(job.LanguageOptions)
}

// tcSandboxCompile runs one compiler invocation inside the sandbox and
// returns "" on success or the sanitized compiler output.
func tcSandboxCompile(ctx context.Context, request Request, dir string, args []string) string {
	if err := os.Chmod(dir, 0777); err != nil {
		return "prepare build workspace failed"
	}
	stdoutPath := filepath.Join(dir, ".compile.stdout")
	stderrPath := filepath.Join(dir, ".compile.stderr")
	result := request.Runner.Run(ctx, sandbox.Command{
		Program: args[0], Args: args[1:], Dir: dir,
		Limits: sandbox.Limits{
			Wall: 90 * time.Second, CPU: 60 * time.Second,
			MemoryBytes: 2 << 30, OutputBytes: 16 << 20, Processes: 256,
		},
		StdoutPath: stdoutPath, StderrPath: stderrPath, Stdin: []byte{},
		Env: []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/oj"},
	})
	if result.SandboxError {
		return fmt.Sprintf("sandbox compilation failed (%s): err=%v exit=%d", args[0], result.Err, result.ExitCode)
	}
	if result.TimedOut {
		return "compilation time limit exceeded"
	}
	if result.ExitCode == 0 && result.Err == nil {
		return ""
	}
	message := boundedFileMessage(stderrPath, 4096)
	if message == "" {
		message = boundedFileMessage(stdoutPath, 4096)
	}
	if message == "" {
		message = "compilation failed"
	}
	return message
}

func tcCppStd(version string) string {
	if version == "" {
		return "c++17"
	}
	return "c++" + version
}

func tcJavaRelease(version string) string {
	if version == "" {
		return "17"
	}
	return version
}

// tcRunCase runs one test through the compiled harness and grades the output.
func tcRunCase(ctx context.Context, request Request, plan *checkerPlan, build *tcBuild, index int) judge.CaseResult {
	job := request.Job
	test := job.Tests[index]
	base := caseResult(job, index, test, judge.VerdictRuntimeError, 0)
	caseDir, err := os.MkdirTemp(request.WorkRoot, "tc-case-")
	if err != nil {
		base.Verdict, base.Message = judge.VerdictSystemError, "create case workspace failed"
		return base
	}
	defer os.RemoveAll(caseDir)
	privateDir, err := os.MkdirTemp(request.WorkRoot, "tc-private-")
	if err != nil {
		base.Verdict, base.Message = judge.VerdictSystemError, "create case workspace failed"
		return base
	}
	defer os.RemoveAll(privateDir)

	input := filepath.Join(privateDir, "input")
	answer := filepath.Join(privateDir, "answer")
	actual := filepath.Join(privateDir, "actual")
	runDir := filepath.Join(caseDir, "run")
	if err := os.MkdirAll(runDir, 0755); err != nil {
		base.Verdict, base.Message = judge.VerdictSystemError, "create run workspace failed"
		return base
	}
	if err := stageCaseFile(ctx, request, test.Input, judge.FileInput, input, "input"); err != nil {
		return fetchCaseFailure(base, err)
	}
	if err := stageCaseFile(ctx, request, test.Answer, judge.FileAnswer, answer, "answer"); err != nil {
		return fetchCaseFailure(base, err)
	}

	lease, err := leaseCPU(ctx, request)
	if err != nil {
		base.Verdict, base.Message = judge.VerdictSystemError, "cpu allocation failed"
		return base
	}
	defer lease.Release()
	limits := sandbox.Limits{
		Wall: job.Limits.Wall(), CPU: job.Limits.CPU(), MemoryBytes: job.Limits.Memory(),
		OutputBytes: job.Limits.Output(), Processes: job.Limits.ProcessCount(),
	}
	if build.adjust != nil {
		build.adjust(&limits)
	}
	stderrPath := filepath.Join(runDir, "stderr")
	command := sandbox.Command{
		Program: build.program, Args: build.args, Dir: runDir,
		Limits: limits,
		StdinPath: input, StdoutPath: actual, StderrPath: stderrPath,
		CPU: lease.CPU, HasCPU: true,
		Mounts: []sandbox.Mount{
			{Host: build.dir, Container: build.dir, ReadOnly: true},
			{Host: privateDir, Container: privateDir},
		},
	}
	result := request.Runner.Run(ctx, command)
	base.TimeMS = milliseconds(result.Elapsed)
	base.MemoryKB = result.MaxMemoryKB
	base.OutputBytes = fileSize(actual)
	base.ExitCode = normalizeExitCode(result.ExitCode)
	base.Stderr = boundedFileMessage(stderrPath, 4096)
	var outputTruncated bool
	base.Output, outputTruncated = artifactText(actual, judge.MaxArtifactBytes)
	finish := func() judge.CaseResult {
		if outputTruncated {
			base.Message = noteArtifactTruncation(base.Message, "output")
		}
		return base
	}
	verdict, message := classifyExecution(result, stderrPath)
	base.Verdict, base.Message = verdict, message
	if verdict != judge.VerdictAccepted {
		return finish()
	}

	outcome := (checker.Evaluator{Config: plan.config, Runner: request.Runner}).Check(ctx, checker.FileRequest{
		InputPath: input, AnswerPath: answer, ActualPath: actual, WorkDir: caseDir,
		PrivateDir: privateDir, ExecutablePath: plan.executable, Limits: job.Limits,
	})
	if outcome.Fatal {
		base.Verdict, base.Message = judge.VerdictSystemError, outcome.Message
		base.CheckerMessage = outcome.Message
		return finish()
	}
	if !outcome.Accepted {
		base.Verdict, base.Message = judge.VerdictWrongAnswer, outcome.Message
		base.CheckerMessage = outcome.Message
		return finish()
	}
	base.Score = clampScore(outcome.Score)
	base.CheckerMessage = outcome.Message
	return finish()
}

// tcClassName extracts the solution class (C++/Java) from the submission.
func tcClassName(source string, pattern *regexp.Regexp) string {
	match := pattern.FindStringSubmatch(source)
	if match == nil {
		return ""
	}
	return match[1]
}
