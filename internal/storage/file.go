package storage

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// FileStore is a local artifact store. It is useful for a single worker and keeps
// the storage contract independent from MinIO/S3 clients.
type FileStore struct{ Root string }

func (s FileStore) path(name string) (string, error) {
	if name == "" || filepath.IsAbs(name) || filepath.Clean(name) != name || name == "." || name == ".." {
		return "", fmt.Errorf("invalid artifact name")
	}
	return filepath.Join(s.Root, name), nil
}
func (s FileStore) Put(ctx context.Context, a Artifact) error {
	p, err := s.path(a.Name)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0750); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	_, err = f.Write(a.Data)
	return err
}
func (s FileStore) Get(_ context.Context, name string) (io.ReadCloser, error) {
	p, err := s.path(name)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if os.IsNotExist(err) {
		return nil, ErrNotFound
	}
	return f, err
}
func (s FileStore) Delete(_ context.Context, name string) error {
	p, err := s.path(name)
	if err != nil {
		return err
	}
	if err := os.Remove(p); os.IsNotExist(err) {
		return ErrNotFound
	} else {
		return err
	}
}
