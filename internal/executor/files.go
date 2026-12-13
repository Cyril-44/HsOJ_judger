package executor

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/object"
	"github.com/cyril/HsOJ_judger/internal/safefile"
)

// FileStore materializes job-scoped named compile/assembly inputs into a
// job-private directory. Reusable problem assets (headers, wrap, checker,
// interactor, harness) consult the worker's shared ObjectCache when present so
// Batch Tests do not re-download them per submission.
type FileStore struct {
	Job    judge.Job
	Loader object.Registry
	Cache  *object.Cache
	Root   string

	mu      sync.Mutex
	paths   map[string]string
	pending map[string]*fileTransfer
}

type fileTransfer struct {
	done chan struct{}
	path string
	err  error
}

func NewFileStore(job judge.Job, loader object.Registry, root string) *FileStore {
	return &FileStore{
		Job:     job,
		Loader:  loader,
		Root:    root,
		paths:   make(map[string]string),
		pending: make(map[string]*fileTransfer),
	}
}

func (s *FileStore) Path(ctx context.Context, fileID, kind, name string) (string, error) {
	if !safeBaseName(name) {
		return "", fmt.Errorf("unsafe staged file name %q", name)
	}
	entry, err := s.Job.File(fileID, kind)
	if err != nil {
		return "", fmt.Errorf("%w: %v", errPath, err)
	}
	key := entry.ID
	s.mu.Lock()
	if path, ok := s.paths[key]; ok {
		s.mu.Unlock()
		return path, nil
	}
	if transfer, ok := s.pending[key]; ok {
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-transfer.done:
			return transfer.path, transfer.err
		}
	}
	transfer := &fileTransfer{done: make(chan struct{})}
	s.pending[key] = transfer
	s.mu.Unlock()

	digest := sha256.Sum256([]byte(entry.Kind + "\x00" + entry.ID))
	destination := filepath.Join(s.Root, fmt.Sprintf("%x", digest), name)
	if err = os.MkdirAll(filepath.Dir(destination), 0700); err == nil {
		if s.Cache != nil && kind != judge.FileSource {
			var cachedPath string
			var release func()
			cachedPath, release, err = s.Cache.Acquire(ctx, s.Loader, s.Job.Storage, entry)
			if err == nil {
				err = copyTrustedToFile(cachedPath, destination, 0644)
				release()
			}
		} else {
			err = s.Loader.Load(ctx, s.Job.Storage, entry, destination)
		}
	}

	s.mu.Lock()
	transfer.err = err
	if err == nil {
		transfer.path = destination
		s.paths[key] = destination
	}
	delete(s.pending, key)
	close(transfer.done)
	s.mu.Unlock()
	return transfer.path, transfer.err
}

func (s *FileStore) Entry(fileID, kind string) (judge.FileEntry, error) {
	return s.Job.File(fileID, kind)
}

func safeBaseName(name string) bool {
	if name == "" || len(name) > 128 || strings.ContainsAny(name, "/\\\x00") {
		return false
	}
	return name != "." && name != ".." && !strings.HasPrefix(name, ".")
}

func copyTrustedToFile(source, destination string, mode os.FileMode) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Chmod(mode)
	}
	return errors.Join(err, out.Close())
}

// stagedCaseFiles holds read-only (0444) paths for one testcase's input and
// optional answer, pinned in ObjectCache (or ephemeral workDir) until Release.
type stagedCaseFiles struct {
	Input   string
	Answer  string
	release func()
}

func (s stagedCaseFiles) Release() {
	if s.release != nil {
		s.release()
	}
}

func prepareCaseForRun(ctx context.Context, request Request, index int, needAnswer bool) (stagedCaseFiles, func(), *judge.CaseResult) {
	test := request.Job.Tests[index]
	files, err := prepareCaseFiles(ctx, request, request.WorkRoot, test, needAnswer)
	if err != nil {
		failed := fetchCaseFailure(caseResult(request.Job, index, test, judge.VerdictSystemError, 0), err)
		return stagedCaseFiles{}, func() {}, &failed
	}
	return files, files.Release, nil
}

func prepareCaseFiles(ctx context.Context, request Request, workDir string, test judge.TestCase, needAnswer bool) (stagedCaseFiles, error) {
	if !needAnswer {
		inPath, inRel, err := acquireCaseObject(ctx, request, workDir, test.Input, judge.FileInput, "input")
		if err != nil {
			return stagedCaseFiles{}, err
		}
		return stagedCaseFiles{Input: inPath, release: inRel}, nil
	}
	var (
		inPath, ansPath string
		inRel, ansRel   func()
		inErr, ansErr   error
	)
	if test.Input != "" && test.Answer != "" {
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			inPath, inRel, inErr = acquireCaseObject(ctx, request, workDir, test.Input, judge.FileInput, "input")
		}()
		ansPath, ansRel, ansErr = acquireCaseObject(ctx, request, workDir, test.Answer, judge.FileAnswer, "answer")
		wg.Wait()
	} else {
		inPath, inRel, inErr = acquireCaseObject(ctx, request, workDir, test.Input, judge.FileInput, "input")
		if inErr == nil {
			ansPath, ansRel, ansErr = acquireCaseObject(ctx, request, workDir, test.Answer, judge.FileAnswer, "answer")
		}
	}
	if inErr != nil {
		if ansRel != nil {
			ansRel()
		}
		return stagedCaseFiles{}, inErr
	}
	if ansErr != nil {
		if inRel != nil {
			inRel()
		}
		return stagedCaseFiles{}, ansErr
	}
	return stagedCaseFiles{
		Input:  inPath,
		Answer: ansPath,
		release: sync.OnceFunc(func() {
			if inRel != nil {
				inRel()
			}
			if ansRel != nil {
				ansRel()
			}
		}),
	}, nil
}

func acquireCaseObject(ctx context.Context, request Request, workDir, fileID, kind, tag string) (string, func(), error) {
	if !safeBaseName(tag) {
		return "", nil, fmt.Errorf("unsafe staged file name %q", tag)
	}
	if fileID == "" {
		dir, err := os.MkdirTemp(workDir, "empty-"+tag+"-")
		if err != nil {
			return "", nil, err
		}
		p := filepath.Join(dir, tag)
		if err := os.WriteFile(p, nil, 0444); err != nil {
			_ = os.RemoveAll(dir)
			return "", nil, err
		}
		if err := os.Chmod(p, 0444); err != nil {
			_ = os.RemoveAll(dir)
			return "", nil, err
		}
		if err := os.Chmod(dir, 0711); err != nil {
			_ = os.RemoveAll(dir)
			return "", nil, err
		}
		return p, sync.OnceFunc(func() { _ = os.RemoveAll(dir) }), nil
	}

	var entry judge.FileEntry
	var err error
	if request.Files != nil {
		entry, err = request.Files.Entry(fileID, kind)
	} else {
		entry, err = request.Job.File(fileID, kind)
	}
	if err != nil {
		return "", nil, fmt.Errorf("%w: %v", errPath, err)
	}

	loader := request.Loader
	if len(loader.Loaders) == 0 && request.Files != nil {
		loader = request.Files.Loader
	}
	if request.ObjectCache != nil {
		return request.ObjectCache.Acquire(ctx, loader, request.Job.Storage, entry)
	}

	dir, err := os.MkdirTemp(workDir, "case-"+tag+"-")
	if err != nil {
		return "", nil, err
	}
	p := filepath.Join(dir, tag)
	if err := loader.Load(ctx, request.Job.Storage, entry, p); err != nil {
		_ = os.RemoveAll(dir)
		return "", nil, err
	}
	if err := os.Chmod(p, 0444); err != nil {
		_ = os.RemoveAll(dir)
		return "", nil, err
	}
	if err := os.Chmod(dir, 0711); err != nil {
		_ = os.RemoveAll(dir)
		return "", nil, err
	}
	return p, sync.OnceFunc(func() { _ = os.RemoveAll(dir) }), nil
}

// stageFileIOInput exposes the verified read-only (0444) input blob inside the
// contestant run directory via a zero-copy hard link (falling back to a 0444
// copy only when cache and work directories sit on different filesystems).
func stageFileIOInput(sourcePath, destination string) error {
	info, err := os.Lstat(sourcePath)
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("file-io input source must be a regular file")
	}
	if info.Mode().Perm() != 0444 {
		if err := os.Chmod(sourcePath, 0444); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0755); err != nil {
		return err
	}
	err = os.Link(sourcePath, destination)
	if err == nil {
		return nil
	}
	if !errors.Is(err, syscall.EXDEV) {
		return err
	}
	if err := copyTrustedToFile(sourcePath, destination, 0444); err != nil {
		return err
	}
	return nil
}

// After the sandbox exits, move its verified output into the private
// checker directory. Preserve the bounded preview even on output overflow.
func collectFileIOOutput(source, destination string, limit int64) error {
	f, err := safefile.Open(source)
	if err != nil {
		return err
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0700); err != nil {
		return err
	}
	if err := os.Rename(source, destination); err != nil {
		if !errors.Is(err, syscall.EXDEV) {
			return err
		}
		if err := copyOpenedFileLimit(f, destination, 0600, limit); err != nil {
			return err
		}
		return os.Remove(source)
	}
	after, err := os.Lstat(destination)
	if err != nil {
		return err
	}
	if !os.SameFile(before, after) {
		_ = os.Remove(destination)
		return errors.New("file-io output changed during collection")
	}
	if limit > 0 && before.Size() > limit {
		return errSize
	}
	return nil
}
