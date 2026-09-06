package storage

import (
	"context"
	"errors"
	"io"
	"sync"
)

var ErrNotFound = errors.New("artifact not found")

type Artifact struct {
	Name        string
	ContentType string
	Data        []byte
}

type ArtifactStore interface {
	Put(ctx context.Context, artifact Artifact) error
	Get(ctx context.Context, name string) (io.ReadCloser, error)
	Delete(ctx context.Context, name string) error
}

type MemoryStore struct {
	mu    sync.RWMutex
	files map[string]Artifact
}

func NewMemoryStore() *MemoryStore { return &MemoryStore{files: make(map[string]Artifact)} }

func (s *MemoryStore) Put(_ context.Context, a Artifact) error {
	if a.Name == "" {
		return errors.New("artifact name is required")
	}
	s.mu.Lock()
	s.files[a.Name] = Artifact{Name: a.Name, ContentType: a.ContentType, Data: append([]byte(nil), a.Data...)}
	s.mu.Unlock()
	return nil
}

func (s *MemoryStore) Get(_ context.Context, name string) (io.ReadCloser, error) {
	s.mu.RLock()
	a, ok := s.files[name]
	s.mu.RUnlock()
	if !ok {
		return nil, ErrNotFound
	}
	return io.NopCloser(bytesReader(a.Data)), nil
}

func (s *MemoryStore) Delete(_ context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.files[name]; !ok {
		return ErrNotFound
	}
	delete(s.files, name)
	return nil
}

type memoryReader struct {
	data []byte
	pos  int
}

func bytesReader(data []byte) *memoryReader { return &memoryReader{data: data} }
func (r *memoryReader) Read(p []byte) (int, error) {
	if r.pos == len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.pos:])
	r.pos += n
	return n, nil
}
func (r *memoryReader) Close() error { return nil }

// IdempotencyStore records terminal job IDs. Implementations may be backed by Redis.
type IdempotencyStore interface {
	Claim(ctx context.Context, jobID string) (bool, error)
	Complete(ctx context.Context, jobID string) error
}

type MemoryIdempotency struct {
	mu   sync.Mutex
	seen map[string]bool
}

func NewMemoryIdempotency() *MemoryIdempotency {
	return &MemoryIdempotency{seen: make(map[string]bool)}
}
func (s *MemoryIdempotency) Claim(_ context.Context, id string) (bool, error) {
	if id == "" {
		return false, errors.New("job id is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen[id] {
		return false, nil
	}
	s.seen[id] = true
	return true, nil
}
func (s *MemoryIdempotency) Complete(context.Context, string) error { return nil }
