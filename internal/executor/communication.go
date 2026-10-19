package executor

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/cyril/HsOJ_judger/internal/checker"
	"github.com/cyril/HsOJ_judger/internal/compiler"
	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/safefile"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
)

// CommunicationExecutor runs multi-party problems. A trusted testlib
// interactor orchestrates the contestant processes:
//
//   - dual_source: two full contestant programs. Each participant's stdout is
//     forwarded to the interactor's stdin as "<role>\t<line>"; lines the
//     interactor writes as "<role>\t<line>" are routed to that participant's
//     stdin. The interactor receives [input, answer, roles...] as argv.
//   - single_source: harness.cpp and the submission are linked into one
//     program that interacts with the interactor exactly like an interactive
//     submission ([input, answer] argv, plain stdio).
type CommunicationExecutor struct{}

func (CommunicationExecutor) Kind() string { return judge.ProblemCommunication }

func (CommunicationExecutor) Execute(ctx context.Context, request Request) judge.JobResult {
	start := time.Now()
	job := request.Job
	if request.GroupRunner == nil || request.Runner == nil {
		return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, "communication sandbox is not configured"), start, time.Now())
	}
	interactorEntry, err := request.Files.Entry(job.Config.Interactor.FileID, judge.FileInteractor)
	if err != nil {
		return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, "interactor file is missing"), start, time.Now())
	}
	interactorBuild, _ := compileTestlibProgram(ctx, request, request.Files, interactorEntry, request.WorkRoot, "interactor")
	if interactorBuild == nil {
		return trustedCompileTerminal(job, start)
	}
	defer interactorBuild.Cleanup()

	definition, ok := languageDefinition(request, job.Language)
	if !ok {
		return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, "language is not configured"), start, time.Now())
	}

	results := make([]judge.CaseResult, len(job.Tests))
	switch job.Config.Communication.Mode {
	case judge.CommunicationSingleSource:
		binary, err := buildSingleSourceProgram(ctx, request, definition)
		if err != nil {
			reason := "harness preparation failed"
			if err == errLinkFailure {
				reason = "harness link failed"
			}
			return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, reason), start, time.Now())
		}
		results = runGroupedCases(ctx, request, func(ctx context.Context, index int) judge.CaseResult {
			return runInteractiveCase(ctx, request, index, linkedProgramFactory(binary), interactorBuild.Executable)
		})
	case judge.CommunicationDualSource:
		builds := map[string]*compiler.FileBuild{}
		for _, role := range []string{judge.RoleMain, judge.RolePartner} {
			unit, err := assembleUnit(ctx, request.Files, job, role, definition.Extension)
			if err != nil {
				return terminalResult(job, judge.VerdictSystemError, allCases(job, judge.VerdictSystemError, fetchFailure(err)), start, time.Now())
			}
			build, outcome := compileAssembled(ctx, request, job.Language, definition, unit, "communication-"+role)
			if build == nil {
				return compileTerminal(job, outcome, start)
			}
			defer build.Cleanup()
			builds[role] = build
		}
		results = runGroupedCases(ctx, request, func(ctx context.Context, index int) judge.CaseResult {
			return runSequentialPhases(ctx, request, index, builds, interactorBuild.Executable)
		})
	}
	return terminalResult(job, overallVerdict(results), results, start, time.Now())
}

// buildSingleSourceProgram links harness.cpp with the assembled submission
// unit into one contestant program.
func buildSingleSourceProgram(ctx context.Context, request Request, definition compiler.Language) (string, error) {
	job := request.Job
	unit, err := assembleUnit(ctx, request.Files, job, judge.RoleMain, definition.Extension)
	if err != nil {
		return "", err
	}
	harness, err := request.Files.Entry(job.Config.Communication.Harness.FileID, judge.FileHarness)
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(request.WorkRoot, "linked-")
	if err != nil {
		return "", err
	}
	binary := filepath.Join(dir, "program")
	if err := linkSingleSourceProgram(ctx, request, request.Files, job, unit, harness, binary); err != nil {
		return "", errLinkFailure
	}
	return binary, nil
}

var errLinkFailure = fmt.Errorf("harness link failed")

func linkedProgramFactory(binary string) programFactory {
	return func(dir string) (string, []string, error) {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return "", nil, err
		}
		destination := filepath.Join(dir, "program")
		if err := copyBinary(binary, destination); err != nil {
			return "", nil, err
		}
		return destination, nil, nil
	}
}

// runSequentialPhases implements the two-phase dual-source protocol:
//
//	phase 1 — main ↔ interactor(argv: in, out1)：interactor 写出 out1；
//	phase 2 — partner ↔ interactor(argv: in, out2, out1)：interactor 读入
//	          阶段一的 out1，写出最终 out2 并以退出码/quitp 给出判定与分数。
//
// 阶段二的结果即本测试点结果；两个程序与 interactor 的对话各算各的时限。
func runSequentialPhases(ctx context.Context, request Request, index int, builds map[string]*compiler.FileBuild, interactorPath string) judge.CaseResult {
	out1, phase1 := runCommPhase(ctx, request, index, judge.RoleMain, builds, interactorPath, "")
	if out1 != "" {
		defer os.Remove(out1)
	}
	if phase1.Verdict == judge.VerdictSystemError {
		return phase1
	}
	out2, phase2 := runCommPhase(ctx, request, index, judge.RolePartner, builds, interactorPath, out1)
	if out2 != "" {
		defer os.Remove(out2)
	}
	return phase2
}

// runCommPhase runs one participant against a fresh interactor invocation.
// interactorOut is the previous phase's answer file ("" for phase 1); it is
// staged read-only beside the input as the third argv file.  The phase's own
// answer is written by the interactor to argv[2] and copied back to a host
// temp path, returned for the next phase (or judged directly).
func runCommPhase(ctx context.Context, request Request, index int, role string, builds map[string]*compiler.FileBuild, interactorPath, interactorOut string) (string, judge.CaseResult) {
	job := request.Job
	test := job.Tests[index]
	base := caseResult(job, index, test, judge.VerdictSystemError, 0)
	caseDir, err := os.MkdirTemp(request.WorkRoot, "comm-phase-")
	if err != nil {
		base.Message = "create case workspace failed"
		return "", base
	}
	defer os.RemoveAll(caseDir)
	input := filepath.Join(caseDir, "input")
	if err := stageCaseFile(ctx, request, test.Input, judge.FileInput, input, "input"); err != nil {
		return "", fetchCaseFailure(base, err)
	}
	// interactor argv：[in, out(本阶段可写), out1(上一阶段答案，仅阶段二)]。
	outLocal := filepath.Join(caseDir, "phase-out")
	if err := os.WriteFile(outLocal, nil, 0600); err != nil {
		base.Message = "prepare phase output failed"
		return "", base
	}
	fileArgs := []string{input, outLocal}
	if interactorOut != "" {
		shared := filepath.Join(caseDir, "out1")
		if err := copyFileSimple(interactorOut, shared); err != nil {
			base.Message = "stage phase output failed"
			return "", base
		}
		fileArgs = append(fileArgs, shared)
	}

	userDir := filepath.Join(caseDir, "user")
	interactorDir := filepath.Join(caseDir, "interactor")
	if err := os.MkdirAll(userDir, 0755); err != nil {
		base.Message = "create process workspace failed"
		return "", base
	}
	if err := os.MkdirAll(interactorDir, 0755); err != nil {
		base.Message = "create process workspace failed"
		return "", base
	}
	userProgram, userArgs, err := stageProgramIn(builds[role], userDir)
	if err != nil {
		base.Message = "prepare participant failed"
		return "", base
	}
	interactorProgram, interactorArgs, err := stageBinaryIn(interactorPath, interactorDir, fileArgs...)
	if err != nil {
		base.Message = "prepare interactor failed"
		return "", base
	}

	userStdout := filepath.Join(caseDir, "user.stdout")
	userStderr := filepath.Join(caseDir, "user.stderr")
	interactorStderr := filepath.Join(caseDir, "interactor.stderr")
	feedPath := filepath.Join(caseDir, "feed")
	userStdoutFile, err := os.OpenFile(userStdout, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		base.Message = "prepare output capture failed"
		return "", base
	}
	defer userStdoutFile.Close()
	feedFile, err := os.OpenFile(feedPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		base.Message = "prepare feed capture failed"
		return "", base
	}
	defer feedFile.Close()

	userToJudge, judgeToUser, closePipes, err := makePipePair()
	if err != nil {
		base.Message = "create interactive pipes failed"
		return "", base
	}
	defer closePipes()
	lease, err := leaseCPU(ctx, request)
	if err != nil {
		base.Message = "cpu allocation failed"
		return "", base
	}
	defer lease.Release()
	effective := caseLimits(job, test)
	limits := sandbox.Limits{
		Wall: effective.Wall(), CPU: effective.CPU(), MemoryBytes: effective.Memory(),
		OutputBytes: effective.Output(), Processes: effective.ProcessCount(),
	}
	specs := []sandbox.ProcessSpec{
		{
			Name: role, Stdin: judgeToUser.reader,
			Stdout: &startWriter{writer: &teeWriter{pipe: userToJudge.writer, capture: userStdoutFile}},
			Command: sandbox.Command{
				Program: userProgram, Args: userArgs, Dir: userDir, Limits: limits,
				StderrPath: userStderr, Stdin: []byte{}, CPU: lease.CPU, HasCPU: true,
				Mounts: []sandbox.Mount{{Host: userDir, Container: userDir, ReadOnly: true}},
			},
		},
		{
			Name: "interactor", Stdin: userToJudge.reader,
			Stdout: &teeWriter{pipe: judgeToUser.writer, capture: feedFile},
			Command: sandbox.Command{
				Program: interactorProgram, Args: interactorArgs, Dir: interactorDir,
				Limits:     interactorLimits(job, test),
				StderrPath: interactorStderr, Stdin: []byte{}, CPU: lease.CPU, HasCPU: true,
				Mounts: []sandbox.Mount{
					{Host: interactorDir, Container: interactorDir, ReadOnly: true},
					{Host: caseDir, Container: caseDir, ReadOnly: true},
				},
			},
		},
	}
	caseCtx, cancel := context.WithTimeout(ctx, effective.Wall())
	defer cancel()
	processResults := request.GroupRunner.RunGroup(caseCtx, specs)
	closePipes()
	userResult, judgeResult := processResult(processResults, role), processResult(processResults, "interactor")
	base.TimeMS = maxDuration(userResult.Elapsed, judgeResult.Elapsed).Milliseconds()
	base.MemoryKB = maxI64(userResult.MaxMemoryKB, judgeResult.MaxMemoryKB)
	base.OutputBytes = fileSize(userStdout)
	base.ExitCode = normalizeExitCode(userResult.ExitCode)
	base.Stderr = boundedFileMessage(userStderr, 4096)
	var outputTruncated, feedTruncated bool
	base.Output, outputTruncated = artifactText(userStdout, judge.MaxArtifactBytes)
	base.Feed, feedTruncated = artifactText(feedPath, judge.MaxArtifactBytes)
	finish := func(outPath string) (string, judge.CaseResult) {
		if outputTruncated {
			base.Message = noteArtifactTruncation(base.Message, "output")
		}
		if feedTruncated {
			base.Message = noteArtifactTruncation(base.Message, "feed")
		}
		return outPath, base
	}
	// 阶段答案：interactor 对 argv[2]（out1 副本）的写入是本阶段产物。
	hostOut, outErr := copyPhaseOutput(interactorArgs, request.WorkRoot, interactorLimits(job, test).OutputBytes)
	if outErr != nil {
		base.Verdict, base.Message = judge.VerdictSystemError, "collect phase output failed"
		return finish("")
	}
	userVerdict, message := classifyExecution(userResult, userStderr)
	base.Verdict, base.Message = userVerdict, message
	if userVerdict != judge.VerdictAccepted {
		return finish(hostOut)
	}
	switch {
	case judgeResult.SandboxError:
		base.Verdict, base.Message = judge.VerdictSystemError, "interactor sandbox failed"
	case judgeResult.TimedOut:
		base.Verdict, base.Message = judge.VerdictSystemError, "interactor time limit exceeded"
	case judgeResult.ExitCode == checker.ExitOk:
		base.Verdict, base.Score = judge.VerdictAccepted, 100
	case checker.IsWrongAnswerExit(judgeResult.ExitCode):
		base.Verdict, base.Message = judge.VerdictWrongAnswer, boundedFileMessage(interactorStderr, 4096)
		base.CheckerMessage = boundedFileMessage(interactorStderr, 4096)
	default:
		if points, max, found := checker.PointsOutcomeRaw(readAll(interactorStderr)); found {
			ratio := points / scoreMaximum(job)
			if max > 0 {
				ratio = points / max
			}
			base.Verdict = judge.VerdictAccepted
			base.Score = clampPercent(ratio * 100)
			return finish(hostOut)
		}
		base.Verdict = judge.VerdictSystemError
		base.Message = fmt.Sprintf("interactor failed (exit %d): %s", judgeResult.ExitCode, boundedFileMessage(interactorStderr, 512))
	}
	return finish(hostOut)
}

// copyPhaseOutput copies the interactor's argv[2] (the staged answer copy)
// out to a host temp file so the next phase (or judging) can read it after
// this phase's workspace is cleaned up.
func copyPhaseOutput(interactorArgs []string, root string, limit int64) (string, error) {
	if len(interactorArgs) < 2 {
		return "", nil
	}
	staged := interactorArgs[1]
	out, err := os.CreateTemp(root, "comm-phase-out-")
	if err != nil {
		return "", err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(out.Name())
		return "", err
	}
	if err := copyFileLimit(staged, out.Name(), 0600, limit); err != nil {
		_ = os.Remove(out.Name())
		return "", err
	}
	return out.Name(), nil
}

// scoreMaximum returns the configured quitp upper bound (default 1 = the
// interactor reports a [0,1] ratio directly).
func scoreMaximum(job judge.Job) float64 {
	if opts := job.Config.Judge; opts != nil && opts.ScoreMax > 0 {
		return opts.ScoreMax
	}
	return 1
}

func clampPercent(v float64) int {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return int(v + 0.5)
}

func readAll(path string) []byte {
	data, _ := safefile.ReadLimit(path, judge.MaxCheckerBytes)
	return data
}
