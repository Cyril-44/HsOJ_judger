package compiler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/safefile"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
)

var absolutePathPattern = regexp.MustCompile(`(?:/(?:tmp|var|home|root|oj))(?:/[A-Za-z0-9._@%+=:,{}-]+)*`)

type FailureKind string

const (
	FailureNone          FailureKind = "none"
	FailureCompileError  FailureKind = "compile_error"
	FailureTimeLimit     FailureKind = "compile_time_limit"
	FailureOutputLimit   FailureKind = "compile_output_limit"
	FailureMemoryLimit   FailureKind = "compile_memory_limit"
	FailureSandbox       FailureKind = "system_error"
	FailureConfiguration FailureKind = "configuration_error"
)

type FileRequest struct {
	Language   string
	Definition Language
	SourcePath string
	SourceSHA  string
	Entrypoint string
	WorkDir    string
	Limits     judge.Limits
	// IncludeFiles are copied next to the staged source so quoted includes
	// resolve (v3 config.headers). They never execute.
	IncludeFiles map[string]string
	// CacheKey overrides the cache identity. Set it when the compiled unit is
	// more than the source file itself (headers, wrap, harness linking).
	CacheKey string
}

type FileBuild struct {
	WorkDir     string
	SourcePath  string
	Executable  string
	Run         []string
	FromCache   bool
	cleanupRoot string
}

func (b *FileBuild) Cleanup() error {
	if b.cleanupRoot == "" {
		return nil
	}
	return os.RemoveAll(b.cleanupRoot)
}

type FileResult struct {
	Build          *FileBuild
	Failure        FailureKind
	Message        string
	DiagnosticPath string
	cleanupRoot    string
}

// Cleanup removes a retained compiler diagnostic workspace, if any. Successful
// build workspaces remain owned by FileBuild.Cleanup.
func (r *FileResult) Cleanup() error {
	if r.cleanupRoot == "" {
		return nil
	}
	root := r.cleanupRoot
	r.cleanupRoot = ""
	return os.RemoveAll(root)
}

type FileService struct {
	Runner        sandbox.Runner
	CacheRoot     string
	Languages     map[string]Language
	ToolchainTag  string
	CacheMaxBytes int64
	CacheMaxItems int
}

func (s FileService) Compile(ctx context.Context, request FileRequest) FileResult {
	def := request.Definition
	if def.Run == nil {
		var ok bool
		def, ok = s.language(request.Language)
		if !ok {
			return FileResult{Failure: FailureConfiguration, Message: "unsupported language"}
		}
	}
	if err := validateSource(request); err != nil {
		return FileResult{Failure: FailureConfiguration, Message: "invalid source artifact"}
	}
	if request.SourceSHA != "" {
		if err := validateDigest(request.SourceSHA); err != nil {
			return FileResult{Failure: FailureConfiguration, Message: "invalid source digest"}
		}
		digest, err := fileDigest(request.SourcePath)
		if err != nil || digest != request.SourceSHA {
			return FileResult{Failure: FailureSandbox, Message: "source checksum mismatch"}
		}
	}
	if request.WorkDir == "" {
		return FileResult{Failure: FailureConfiguration, Message: "compile work directory is required"}
	}
	workspace, err := os.MkdirTemp(request.WorkDir, "build-")
	if err != nil {
		return FileResult{Failure: FailureSandbox, Message: "create compile workspace failed"}
	}
	build := FileBuild{WorkDir: workspace, cleanupRoot: workspace}
	sourceName := def.SourceName
	if sourceName == "" {
		sourceName = "submission" + def.Extension
	}
	if filepath.Base(sourceName) != sourceName || sourceName == "." || strings.ContainsAny(sourceName, `/\\`) {
		_ = build.Cleanup()
		return FileResult{Failure: FailureConfiguration, Message: "invalid source filename"}
	}
	source, err := copyIntoWorkspace(request.SourcePath, workspace, sourceName)
	if err != nil {
		_ = build.Cleanup()
		return FileResult{Failure: FailureSandbox, Message: "stage source failed"}
	}
	for name, path := range request.IncludeFiles {
		if !safeIncludeName(name) {
			_ = build.Cleanup()
			return FileResult{Failure: FailureConfiguration, Message: "invalid include file name"}
		}
		if _, err := copyIntoWorkspace(path, workspace, name); err != nil {
			_ = build.Cleanup()
			return FileResult{Failure: FailureSandbox, Message: "stage include files failed"}
		}
	}
	build.SourcePath = source
	if def.Extension == ".java" {
		// Java 8 requires javac's -d directory to exist in advance.
		classes := filepath.Join(workspace, "classes")
		if err := os.Mkdir(classes, 0777); err != nil {
			_ = build.Cleanup()
			return FileResult{Failure: FailureSandbox, Message: "prepare class directory failed"}
		}
		// The sandbox UID differs from the worker; undo the service's 0077 umask.
		if err := os.Chmod(classes, 0777); err != nil {
			_ = build.Cleanup()
			return FileResult{Failure: FailureSandbox, Message: "prepare class permissions failed"}
		}
	}
	if def.Interpreted || len(def.Compile) == 0 {
		build.Run = substitute(def.Run, map[string]string{"source": source, "binary": source})
		result := FileResult{Build: &build, Failure: FailureNone}
		return result
	}

	executable := filepath.Join(workspace, "executable")
	cachePath, cacheDigest, cached, err := s.lookupCache(request, def)
	if err == nil && cached {
		if err := copyExecutable(cachePath, executable); err == nil {
			if copiedDigest, digestErr := fileDigest(executable); digestErr == nil && copiedDigest == cacheDigest {
				build.Executable = executable
				build.Run = substitute(def.Run, map[string]string{"source": source, "binary": executable})
				build.FromCache = true
				return FileResult{Build: &build, Failure: FailureNone}
			}
		}
		// A cache eviction or corrupt entry is a miss, never a judge failure.
		_ = os.Remove(executable)
	}

	args := substitute(def.Compile, map[string]string{"source": source, "output": executable})
	if len(args) == 0 {
		_ = build.Cleanup()
		return FileResult{Failure: FailureConfiguration, Message: "language has no compile command"}
	}
	limits := compileLimits(request.Limits)
	run := s.Runner
	if run == nil {
		_ = build.Cleanup()
		return FileResult{Failure: FailureSandbox, Message: "sandbox runner is required"}
	}
	compileCtx, cancel := context.WithTimeout(ctx, limits.Wall)
	defer cancel()
	steps := [][]string{args}
	if len(def.Package) > 0 {
		steps = append(steps, substitute(def.Package, map[string]string{"source": source, "output": executable}))
	}
	for step, command := range steps {
		stdoutPath := filepath.Join(workspace, fmt.Sprintf("compiler-%d.stdout", step))
		stderrPath := filepath.Join(workspace, fmt.Sprintf("compiler-%d.stderr", step))
		res := run.Run(compileCtx, sandbox.Command{
			Program: command[0], Args: command[1:], Dir: workspace,
			CompileFileLocks: def.Extension == ".go",
			Env:              compileEnvironment(def),
			Limits:           limits,
			StdoutPath:       stdoutPath,
			StderrPath:       stderrPath,
			Stdin:            []byte{},
		})
		message := sanitizeCompilerMessage(readCompilerMessage(stdoutPath, stderrPath))
		if res.TimedOut {
			_ = build.Cleanup()
			return FileResult{Failure: FailureTimeLimit, Message: "compilation time limit exceeded"}
		}
		if res.OutputLimit {
			_ = build.Cleanup()
			return FileResult{Failure: FailureOutputLimit, Message: "compiler output limit exceeded"}
		}
		if res.MemoryLimit {
			_ = build.Cleanup()
			return FileResult{Failure: FailureMemoryLimit, Message: "compilation memory limit exceeded"}
		}
		if res.SandboxError {
			_ = build.Cleanup()
			message := "sandbox compilation failed"
			if res.Err != nil {
				message += ": " + res.Err.Error()
			}
			return FileResult{Failure: FailureSandbox, Message: message}
		}
		if res.ExitCode != 0 {
			diagnosticPath := selectCompilerDiagnostic(stderrPath, stdoutPath)
			if diagnosticPath == "" {
				_ = build.Cleanup()
				return FileResult{Failure: FailureCompileError, Message: message}
			}
			return FileResult{Failure: FailureCompileError, Message: message,
				DiagnosticPath: diagnosticPath, cleanupRoot: workspace}
		}
		if res.Err != nil {
			_ = build.Cleanup()
			return FileResult{Failure: FailureSandbox, Message: "sandbox compilation failed"}
		}
		limits.CPU -= res.CPUTime
		if limits.CPU <= 0 {
			_ = build.Cleanup()
			return FileResult{Failure: FailureTimeLimit, Message: "compilation time limit exceeded"}
		}
	}
	if request.SourceSHA != "" {
		stagedDigest, digestErr := fileDigest(source)
		if digestErr != nil || stagedDigest != request.SourceSHA {
			_ = build.Cleanup()
			return FileResult{Failure: FailureSandbox, Message: "source checksum mismatch"}
		}
	}
	if len(def.Package) > 0 {
		// Archives belong to the sandbox UID and need not have execute bits.
		// Copy through safefile before assigning the worker-owned cache format.
		packaged := executable + ".packaged"
		if err := copyExecutable(executable, packaged); err != nil {
			_ = build.Cleanup()
			return FileResult{Failure: FailureSandbox, Message: "prepare packaged output failed"}
		}
		if err := os.Rename(packaged, executable); err != nil {
			_ = build.Cleanup()
			return FileResult{Failure: FailureSandbox, Message: "stage packaged output failed"}
		}
	}
	if err := validateExecutable(executable); err != nil {
		_ = build.Cleanup()
		return FileResult{Failure: FailureSandbox, Message: "compiler produced invalid output"}
	}
	if cachePath != "" {
		_ = s.storeCache(cachePath, executable)
	}
	build.Executable = executable
	build.Run = substitute(def.Run, map[string]string{"source": source, "binary": executable})
	return FileResult{Build: &build, Failure: FailureNone}
}

// selectCompilerDiagnostic prefers raw stderr and falls back to stdout when a
// compiler reports its errors there. The files remain in the private build
// workspace and are later read through safefile by the artifact store.
func selectCompilerDiagnostic(stderrPath, stdoutPath string) string {
	for _, path := range []string{stderrPath, stdoutPath} {
		file, err := safefile.Open(path)
		if err != nil {
			continue
		}
		info, statErr := file.Stat()
		_ = file.Close()
		if statErr == nil && info.Size() > 0 {
			return path
		}
	}
	return ""
}

func (s FileService) language(name string) (Language, bool) {
	if s.Languages != nil {
		def, ok := s.Languages[name]
		return def, ok
	}
	def, ok := DefaultLanguages[name]
	return def, ok
}

func (s FileService) lookupCache(request FileRequest, def Language) (string, string, bool, error) {
	cacheKey := request.cacheKey()
	if s.CacheRoot == "" || cacheKey == "" || def.Interpreted {
		return "", "", false, nil
	}
	if err := validateDigest(cacheKey); err != nil {
		return "", "", false, err
	}
	toolchain := s.ToolchainTag
	if toolchain == "" {
		toolchain = "unversioned"
	}
	if len(def.Compile) > 0 {
		program := def.Compile[0]
		if !filepath.IsAbs(program) {
			if absolute, lookupErr := exec.LookPath(program); lookupErr == nil {
				program = absolute
			}
		}
		if info, statErr := os.Stat(program); statErr == nil {
			toolchain += fmt.Sprintf("|%s|%d|%d", program, info.Size(), info.ModTime().UnixNano())
		}
	}
	fingerprint, err := languageFingerprint(def, toolchain)
	if err != nil {
		return "", "", false, err
	}
	sum := sha256.Sum256([]byte("hs-oj-compiler-v3\x00" + request.Language + "\x00" + cacheKey + "\x00" + fingerprint))
	cachePath := filepath.Join(s.CacheRoot, hex.EncodeToString(sum[:]), "executable")
	checksumPath := cachePath + ".sha256"
	info, err := os.Lstat(cachePath)
	if err != nil || !info.Mode().IsRegular() || info.IsDir() {
		return cachePath, "", false, nil
	}
	expected, readErr := safefile.ReadLimit(checksumPath, 128)
	if readErr != nil || validateDigest(strings.TrimSpace(string(expected))) != nil {
		return cachePath, "", false, nil
	}
	actual, digestErr := fileDigest(cachePath)
	if digestErr != nil || actual != strings.TrimSpace(string(expected)) {
		_ = os.Remove(cachePath)
		_ = os.Remove(checksumPath)
		return cachePath, "", false, nil
	}
	return cachePath, strings.TrimSpace(string(expected)), true, nil
}

func (s FileService) storeCache(cachePath, executable string) error {
	cacheMu.Lock()
	defer cacheMu.Unlock()
	checksumPath := cachePath + ".sha256"
	if cachePath == "" {
		return nil
	}
	dir := filepath.Dir(cachePath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	temp, err := os.CreateTemp(dir, ".executable-*")
	if err != nil {
		return err
	}
	name := temp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = temp.Close()
			_ = os.Remove(name)
		}
	}()
	source, err := safefile.Open(executable)
	if err != nil {
		return err
	}
	defer source.Close()
	if _, err := io.Copy(temp, source); err != nil {
		return err
	}
	if err := temp.Chmod(0700); err != nil {
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, cachePath); err != nil && !os.IsExist(err) {
		return err
	}
	digest, digestErr := fileDigest(cachePath)
	if digestErr != nil {
		return digestErr
	}
	checksumTemp, err := os.CreateTemp(dir, ".checksum-*")
	if err != nil {
		return err
	}
	checksumName := checksumTemp.Name()
	checksumCommitted := false
	defer func() {
		if !checksumCommitted {
			_ = checksumTemp.Close()
			_ = os.Remove(checksumName)
		}
	}()
	if _, err := checksumTemp.WriteString(digest); err != nil {
		return err
	}
	if err := checksumTemp.Close(); err != nil {
		return err
	}
	if err := os.Rename(checksumName, checksumPath); err != nil && !os.IsExist(err) {
		return err
	}
	checksumCommitted = true
	ok = true
	return pruneCache(s.CacheRoot, s.CacheMaxBytes, s.CacheMaxItems)
}

func compileLimits(l judge.Limits) sandbox.Limits {
	wall := 30 * time.Second
	if l.Wall() > wall {
		wall = l.Wall()
	}
	cpu := 20 * time.Second
	if l.CPU() > cpu {
		cpu = l.CPU()
	}
	return sandbox.Limits{
		Wall: wall, CPU: cpu, MemoryBytes: maxInt64(l.Memory(), int64(512<<20)),
		OutputBytes: int64(64 << 20), Processes: maxInt(l.ProcessCount(), 64),
	}
}

func compileEnvironment(def Language) []string {
	if def.Extension == ".go" || strings.EqualFold(def.Name, "go") {
		// GOMAXPROCS keeps the toolchain's parallel worker processes well under
		// the sandbox process limit; without it go build can fail with EAGAIN.
		return []string{"HOME=/oj", "GOCACHE=/oj/.gocache", "GOPATH=/oj/.gopath", "GOPROXY=off", "GOTOOLCHAIN=local", "GO111MODULE=off", "CGO_ENABLED=0", "GOMAXPROCS=1", "PATH=/usr/bin:/bin"}
	}
	return []string{"HOME=/oj", "PATH=/usr/bin:/bin"}
}

func copyIntoWorkspace(source, workspace, name string) (string, error) {
	in, err := safefile.Open(source)
	if err != nil {
		return "", err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.New("source is not regular")
	}
	destination := filepath.Join(workspace, name)
	out, err := safefile.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return "", err
	}
	if err := out.Close(); err != nil {
		return "", err
	}
	if err := os.Chmod(destination, 0644); err != nil {
		return "", err
	}
	return destination, nil
}

func copyExecutable(source, destination string) error {
	in, err := safefile.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := safefile.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0755)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	if copyErr == nil {
		copyErr = out.Chmod(0755)
	}
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func validateExecutable(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode()&0111 == 0 {
		return errors.New("not an executable")
	}
	return nil
}

func validateSource(request FileRequest) error {
	if request.SourcePath == "" || filepath.IsAbs(request.SourcePath) == false {
		return errors.New("source path must be absolute")
	}
	info, err := os.Lstat(request.SourcePath)
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("source is not regular")
	}
	return nil
}

func validateDigest(value string) error {
	if len(value) != 64 {
		return errors.New("invalid digest length")
	}
	if _, err := hex.DecodeString(value); err != nil {
		return err
	}
	return nil
}

func languageFingerprint(def Language, toolchain string) (string, error) {
	body, err := json.Marshal([]any{def, toolchain})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:]), nil
}

func fileDigest(path string) (string, error) {
	f, err := safefile.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

func readCompilerMessage(paths ...string) []byte {
	var result []byte
	const max = 16 << 10
	for _, path := range paths {
		data, err := safefile.ReadLimit(path, int64(max-len(result)))
		if err != nil || len(data) == 0 {
			continue
		}
		if len(result) != 0 {
			result = append(result, '\n')
		}
		result = append(result, data...)
		if len(result) >= max {
			return result[:max]
		}
	}
	return result
}

func sanitizeCompilerMessage(message []byte) string {
	const max = 16 << 10
	if len(message) > max {
		message = message[:max]
	}
	lines := strings.Split(strings.TrimSpace(string(message)), "\n")
	if len(lines) > 100 {
		lines = lines[:100]
	}
	return strings.TrimSpace(absolutePathPattern.ReplaceAllString(strings.Join(lines, "\n"), "[path]"))
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// cacheKey returns the cache identity: the explicit key when the compiled
// unit extends beyond the source file, otherwise the source digest.
func (r FileRequest) cacheKey() string {
	if r.CacheKey != "" {
		return r.CacheKey
	}
	return r.SourceSHA
}

// safeIncludeName keeps staged include files to plain header names so they can
// neither escape the compile workspace nor shadow other staged files.
func safeIncludeName(name string) bool {
	if name == "" || len(name) > 128 || strings.ContainsAny(name, "/\\\x00") {
		return false
	}
	return name != "." && name != ".." && !strings.HasPrefix(name, ".")
}
