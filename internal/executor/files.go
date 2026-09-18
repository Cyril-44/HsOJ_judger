package executor

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/object"
)

// FileStore materializes the job's file table into a job-private directory.
// Each referenced file is downloaded at most once and verified against its
// table entry before any executor sees it.
type FileStore struct {
	Job    judge.Job
	Loader object.Registry
	Root   string

	mu    sync.Mutex
	paths map[string]string
}

func NewFileStore(job judge.Job, loader object.Registry, root string) *FileStore {
	return &FileStore{Job: job, Loader: loader, Root: root, paths: make(map[string]string)}
}

// Path returns a local path for the referenced file. Name selects the basename
// under Root/<kind>/ and must be a plain file name; the same (id, name) pair
// resolves to the same path across calls.
func (s *FileStore) Path(ctx context.Context, fileID, kind, name string) (string, error) {
	if !safeBaseName(name) {
		return "", fmt.Errorf("unsafe staged file name %q", name)
	}
	entry, err := s.Job.File(fileID, kind)
	if err != nil {
		return "", fmt.Errorf("%w: %v", errPath, err)
	}
	key := entry.ID + "\x00" + name
	s.mu.Lock()
	if path, ok := s.paths[key]; ok {
		s.mu.Unlock()
		return path, nil
	}
	s.mu.Unlock()
	destination := filepath.Join(s.Root, kind, name)
	if err := os.MkdirAll(filepath.Dir(destination), 0700); err != nil {
		return "", err
	}
	if err := s.Loader.Load(ctx, s.Job.Storage, entry, destination); err != nil {
		return "", err
	}
	s.mu.Lock()
	s.paths[key] = destination
	s.mu.Unlock()
	return destination, nil
}

func safeBaseName(name string) bool {
	if name == "" || len(name) > 128 || strings.ContainsAny(name, "/\\\x00") {
		return false
	}
	return name != "." && name != ".." && !strings.HasPrefix(name, ".")
}

// Prepare downloads a file and reports its verified digest from the table.
func (s *FileStore) Entry(fileID, kind string) (judge.FileEntry, error) {
	return s.Job.File(fileID, kind)
}
