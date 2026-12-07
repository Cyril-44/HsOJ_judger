package executor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/cyril/HsOJ_judger/internal/compiler"
	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
)

// compileUnit is the assembled compile input for one submission role: the
// (possibly wrapped) source plus staged include files, with a cache identity
// that covers everything the compiler will read.
type compileUnit struct {
	Path         string
	SHA          string
	IncludeFiles map[string]string
	// CacheKey is empty when the unit is the bare source file; otherwise it
	// folds wrap and header digests into the compiler cache identity.
	CacheKey string
}

// assembleUnit downloads the source for a role and applies config.wrap and
// config.headers. Extension is the staged source extension from the language
// definition; it only shapes the materialized wrap file name.
func assembleUnit(ctx context.Context, store *FileStore, job judge.Job, role string, extension string) (*compileUnit, error) {
	spec := sourceByRole(job, role)
	if spec == nil {
		return nil, fmt.Errorf("source role %q is missing", role)
	}
	sourcePath, err := store.Path(ctx, spec.FileID, judge.FileSource, "source-"+role+extension)
	if err != nil {
		return nil, err
	}
	unit := &compileUnit{Path: sourcePath, SHA: ""}
	if entry, err := store.Entry(spec.FileID, judge.FileSource); err == nil {
		unit.SHA = entry.SHA256
	} else {
		return nil, err
	}

	// 包装片段来源：该源码专属（双源通信题 sources[].prepend/append）优先，
	// 其次题目级 config.wrap（对所有角色生效）。
	var wrapPrepend, wrapAppend *judge.FileRef
	if spec.PrependFileID != "" {
		wrapPrepend = &judge.FileRef{FileID: spec.PrependFileID}
	} else if job.Config.Wrap != nil {
		wrapPrepend = job.Config.Wrap.Prepend
	}
	if spec.AppendFileID != "" {
		wrapAppend = &judge.FileRef{FileID: spec.AppendFileID}
	} else if job.Config.Wrap != nil {
		wrapAppend = job.Config.Wrap.Append
	}
	wrapped := false
	if wrapPrepend != nil || wrapAppend != nil {
		var prepend, appendage []byte
		if wrapPrepend != nil {
			if prepend, err = wrapBytes(ctx, store, wrapPrepend.FileID, "prepend"); err != nil {
				return nil, err
			}
		}
		if wrapAppend != nil {
			if appendage, err = wrapBytes(ctx, store, wrapAppend.FileID, "append"); err != nil {
				return nil, err
			}
		}
		source, err := os.ReadFile(sourcePath)
		if err != nil {
			return nil, err
		}
		combined := make([]byte, 0, len(prepend)+len(source)+len(appendage))
		combined = append(combined, prepend...)
		combined = append(combined, source...)
		combined = append(combined, appendage...)
		sum := sha256.Sum256(combined)
		wrapPath := filepath.Join(store.Root, "unit", "source-"+role+extension)
		if err := os.MkdirAll(filepath.Dir(wrapPath), 0700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(wrapPath, combined, 0600); err != nil {
			return nil, err
		}
		unit.Path, unit.SHA, wrapped = wrapPath, hex.EncodeToString(sum[:]), true
	}

	if len(job.Config.Headers) > 0 {
		unit.IncludeFiles = make(map[string]string, len(job.Config.Headers))
		for _, header := range job.Config.Headers {
			path, err := store.Path(ctx, header.FileID, judge.FileHeader, header.Name)
			if err != nil {
				return nil, err
			}
			unit.IncludeFiles[header.Name] = path
		}
	}
	if wrapped || len(unit.IncludeFiles) > 0 {
		unit.CacheKey = unitCacheKey(unit)
	}
	return unit, nil
}

func wrapBytes(ctx context.Context, store *FileStore, fileID, name string) ([]byte, error) {
	path, err := store.Path(ctx, fileID, judge.FileWrap, name)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}

// unitCacheKey derives the compiler cache identity from the assembled unit:
// the wrapped source digest plus every staged header's name and content digest.
func unitCacheKey(unit *compileUnit) string {
	names := make([]string, 0, len(unit.IncludeFiles))
	for name := range unit.IncludeFiles {
		names = append(names, name)
	}
	sort.Strings(names)
	hash := sha256.New()
	hash.Write([]byte(unit.SHA))
	for _, name := range names {
		data, err := os.ReadFile(unit.IncludeFiles[name])
		if err != nil {
			// An unreadable header cannot be hashed; fall back to path salt so
			// the entry simply never collides with a healthy one.
			hash.Write([]byte(name + "\x00unreadable\x00"))
			continue
		}
		sum := sha256.Sum256(data)
		hash.Write([]byte(name + "\x00" + hex.EncodeToString(sum[:]) + "\x00"))
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func sourceByRole(job judge.Job, role string) *judge.SourceSpec {
	for i := range job.Sources {
		if job.Sources[i].Role == role {
			return &job.Sources[i]
		}
	}
	return nil
}

// testlibLanguage returns the in-code definition used to compile testlib
// checkers, interactors, and harnesses. testlib.h itself is staged next to the
// source through IncludeFiles, so a quoted include resolves inside the sandbox
// without any host path being visible.
func testlibLanguage() compiler.Language {
	return compiler.Language{
		Name:      "cpp-testlib",
		Extension: ".cpp",
		Compile: []string{
			// -I. makes both quoted and angle-bracket testlib includes resolve:
			// the sandbox cwd is the workspace where testlib.h is staged.
			"/usr/bin/g++", "-std=c++17", "-O2", "-pipe", "-w", "-I.", "-o", "{output}", "{source}",
		},
		Run: []string{"{binary}"},
	}
}

// compileTestlibProgram compiles one testlib C++ unit (checker, interactor, or
// harness) with the shared compile cache. The returned build owns the binary's
// workspace; callers defer Cleanup.
func compileTestlibProgram(ctx context.Context, request Request, store *FileStore, entry judge.FileEntry, workspace, tag string) (*compiler.FileBuild, compiler.FileResult) {
	sourcePath, err := store.Path(ctx, entry.ID, entry.Kind, tag+".cpp")
	if err != nil {
		return nil, compiler.FileResult{Failure: compiler.FailureSandbox, Message: "load " + tag + " failed"}
	}
	// The cache identity covers the program source and the vendored testlib.h,
	// so upgrading testlib invalidates every cached checker binary.
	key := sha256.Sum256([]byte(entry.SHA256 + "\x00" + request.TestlibSHA + "\x00" + tag))
	cacheKey := hex.EncodeToString(key[:])
	result := request.Compiler.Compile(ctx, compiler.FileRequest{
		Language:     "cpp-testlib",
		Definition:   testlibLanguage(),
		SourcePath:   sourcePath,
		SourceSHA:    entry.SHA256,
		CacheKey:     cacheKey,
		IncludeFiles: map[string]string{"testlib.h": filepath.Join(request.TestlibDir, "testlib.h")},
		WorkDir:      workspace,
		Limits:       judge.Limits{CPUMs: 30000, WallMs: 60000, MemoryBytes: 1 << 30, Processes: 64},
	})
	if result.Failure != compiler.FailureNone {
		return nil, result
	}
	return result.Build, result
}

// linkSingleSourceProgram compiles the single_source communication program:
// harness.cpp and the user's source are separate translation units linked into
// one binary. Runs through the sandbox runner like every other compile.
func linkSingleSourceProgram(ctx context.Context, request Request, store *FileStore, job judge.Job, unit *compileUnit, harness judge.FileEntry, destination string) error {
	harnessPath, err := store.Path(ctx, harness.ID, judge.FileHarness, "harness.cpp")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0755); err != nil {
		return err
	}
	userCopy := filepath.Join(filepath.Dir(destination), "user"+filepath.Ext(unit.Path))
	if err := copyFileSimple(unit.Path, userCopy); err != nil {
		return err
	}
	harnessCopy := filepath.Join(filepath.Dir(destination), "harness.cpp")
	if err := copyFileSimple(harnessPath, harnessCopy); err != nil {
		return err
	}
	for name, path := range unit.IncludeFiles {
		if err := copyFileSimple(path, filepath.Join(filepath.Dir(destination), name)); err != nil {
			return err
		}
	}
	// Stage testlib.h beside the translation units so quoted includes resolve
	// without exposing any host path inside the sandbox.
	if err := copyFileSimple(filepath.Join(request.TestlibDir, "testlib.h"), filepath.Join(filepath.Dir(destination), "testlib.h")); err != nil {
		return err
	}
	runDir := filepath.Dir(destination)
	if err := os.Chmod(runDir, 0777); err != nil {
		return err
	}
	mounts := []sandbox.Mount{{Host: runDir, Container: runDir}}
	std := "-std=c++17"
	if job.LanguageVersion != "" {
		std = "-std=c++" + job.LanguageVersion
	}
	args := []string{
		"/usr/bin/g++", std, "-O2", "-pipe", "-w", "-I.",
		"-o", destination, harnessCopy, userCopy,
	}
	options := strings.Fields(job.LanguageOptions)
	if !slices.Contains(options, hsojCompileFlag) {
		args = append(args, hsojCompileFlag)
	}
	args = append(args, options...)
	runner := request.Compiler.Runner
	if runner == nil {
		runner = request.Runner
	}
	result := runner.Run(ctx, sandbox.Command{
		Program: args[0], Args: args[1:], Dir: runDir,
		Limits: sandbox.Limits{Wall: 60 * time.Second, CPU: 30 * time.Second,
			MemoryBytes: 1 << 30, OutputBytes: 16 << 20, Processes: 64},
		Mounts: mounts, Env: []string{"PATH=/usr/bin:/bin"},
		StderrPath: filepath.Join(runDir, "compiler.stderr"), StdoutPath: filepath.Join(runDir, "compiler.stdout"),
	})
	if result.SandboxError {
		return fmt.Errorf("harness compiler unavailable")
	}
	if result.TimedOut {
		return &linkCompileError{workspace: runDir, outcome: compiler.FileResult{Failure: compiler.FailureTimeLimit, Message: "compilation time limit exceeded"}}
	}
	if result.MemoryLimit {
		return &linkCompileError{workspace: runDir, outcome: compiler.FileResult{Failure: compiler.FailureMemoryLimit, Message: "compilation memory limit exceeded"}}
	}
	if result.OutputLimit {
		return &linkCompileError{workspace: runDir, outcome: compiler.FileResult{Failure: compiler.FailureOutputLimit, Message: "compiler output limit exceeded"}}
	}
	if result.ExitCode != 0 {
		stderrPath := filepath.Join(runDir, "compiler.stderr")
		return &linkCompileError{workspace: runDir, outcome: compiler.FileResult{Failure: compiler.FailureCompileError,
			Message: sanitizeMessage(boundedFileMessage(stderrPath, judge.MaxCheckerBytes)), DiagnosticPath: stderrPath}}
	}
	if result.Err != nil {
		return fmt.Errorf("harness compiler unavailable")
	}
	return os.Chmod(destination, 0755)
}

func copyFileSimple(source, destination string) error {
	return copyFile(source, destination, 0644)
}
