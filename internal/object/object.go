// Package object materializes protocol objects into a per-run private
// directory. Object bytes never become command arguments and never appear in logs.
package object

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/cyril/HsOJ_judger/internal/judge"
)

var (
	ErrChecksum = errors.New("object checksum mismatch")
	ErrSize     = errors.New("object size mismatch")
	ErrPath     = errors.New("unsafe object path")
)

// Loader fetches one file-table entry from a storage backend into destination.
type Loader interface {
	Kind() string
	Load(ctx context.Context, storage judge.StorageSpec, entry judge.FileEntry, destination string) error
}

// ArtifactStore streams worker-produced files to private object storage.
type ArtifactStore interface {
	Store(ctx context.Context, job judge.Job, caseID, kind, path string) (*judge.ArtifactRef, error)
}

// Registry chooses a storage adapter without leaking backend details into executors.
type Registry struct {
	Loaders map[string]Loader
}

func NewRegistry(items ...Loader) Registry {
	r := Registry{Loaders: make(map[string]Loader, len(items))}
	for _, item := range items {
		if item != nil {
			r.Loaders[item.Kind()] = item
		}
	}
	return r
}

func (r Registry) Load(ctx context.Context, storage judge.StorageSpec, entry judge.FileEntry, destination string) error {
	loader, ok := r.Loaders[storage.Kind]
	if !ok {
		return fmt.Errorf("object storage adapter %q is not configured", storage.Kind)
	}
	return loader.Load(ctx, storage, entry, destination)
}

func materialize(ctx context.Context, source io.Reader, entry judge.FileEntry, destination string) error {
	if err := validateDestination(destination); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0700); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(destination), ".object-*")
	if err != nil {
		return err
	}
	tempName := temp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = temp.Close()
			_ = os.Remove(tempName)
		}
	}()
	if err := temp.Chmod(0600); err != nil {
		return err
	}
	hash := sha256.New()
	readLimit := entry.Bytes + 1
	if readLimit <= 0 {
		readLimit = judge.MaxObjectBytes + 1
	}
	written, err := io.Copy(io.MultiWriter(temp, hash), io.LimitReader(source, readLimit))
	if err != nil {
		return err
	}
	if written != entry.Bytes {
		return fmt.Errorf("%w: got %d want %d", ErrSize, written, entry.Bytes)
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != entry.SHA256 {
		return ErrChecksum
	}
	if err := temp.Sync(); err != nil {
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	// Re-read the staged object after the transfer. This catches truncated or
	// concurrently modified sources and guarantees the sandbox sees verified bytes.
	verify, err := os.Open(tempName)
	if err != nil {
		return err
	}
	hash2 := sha256.New()
	size2, err := io.Copy(hash2, verify)
	closeErr := verify.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if size2 != entry.Bytes || hex.EncodeToString(hash2.Sum(nil)) != entry.SHA256 {
		return ErrChecksum
	}
	if err := os.Rename(tempName, destination); err != nil {
		return err
	}
	committed = true
	return os.Chmod(destination, 0644)
}

func validateDestination(destination string) error {
	if destination == "" || !filepath.IsAbs(destination) || filepath.Clean(destination) != destination {
		return fmt.Errorf("destination must be an absolute cleaned path")
	}
	if strings.Contains(destination, "\x00") {
		return errors.New("destination contains NUL")
	}
	return nil
}
