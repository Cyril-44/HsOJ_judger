package executor

import (
	"context"
	"crypto/sha256"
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
	return &FileStore{Job: job, Loader: loader, Root: root, paths: make(map[string]string), pending: make(map[string]*fileTransfer)}
}

// Path returns the one verified local object for this table identity. The first
// caller chooses a safe basename (including its compiler extension); later
// aliases reuse the same verified file without another transfer.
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
	// The identity directory prevents equal basenames in different cases from
	// aliasing. Hashing also keeps unvalidated identities out of path syntax.
	digest := sha256.Sum256([]byte(entry.Kind + "\x00" + entry.ID))
	destination := filepath.Join(s.Root, fmt.Sprintf("%x", digest), name)
	err = os.MkdirAll(filepath.Dir(destination), 0700)
	if err == nil {
		err = s.Loader.Load(ctx, s.Job.Storage, entry, destination)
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
