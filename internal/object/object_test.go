package object

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cyril/HsOJ_judger/internal/judge"
)

const zeroSHA = "0000000000000000000000000000000000000000000000000000000000000000"

// fakeLoader hands fixed bytes to materialize, which is where the digest and
// size enforcement under test lives.
type fakeLoader struct {
	data []byte
}

func (fakeLoader) Kind() string { return judge.StorageMinio }

func (f fakeLoader) Load(_ context.Context, _ judge.StorageSpec, entry judge.FileEntry, destination string) error {
	return materialize(context.Background(), strings.NewReader(string(f.data)), entry, destination)
}

func entryFor(data []byte) judge.FileEntry {
	sum := sha256.Sum256(data)
	return judge.FileEntry{ID: "00000000-0000-4000-8000-000000000000", Kind: judge.FileInput,
		ObjectKey: "testdata/x", SHA256: hex.EncodeToString(sum[:]), Bytes: int64(len(data))}
}

func storage() judge.StorageSpec {
	return judge.StorageSpec{Kind: judge.StorageMinio, Endpoint: "objects.test:9000", Bucket: "hs-oj"}
}

func TestLoadVerifiesChecksum(t *testing.T) {
	data := []byte("hello")
	entry := entryFor(data)
	registry := NewRegistry(fakeLoader{data})
	destination := filepath.Join(t.TempDir(), "staged")
	if err := registry.Load(context.Background(), storage(), entry, destination); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(destination)
	if err != nil || string(got) != "hello" {
		t.Fatalf("staged=%q err=%v", got, err)
	}
	entry.SHA256 = zeroSHA
	if err := registry.Load(context.Background(), storage(), entry, destination+"2"); !errors.Is(err, ErrChecksum) {
		t.Fatalf("checksum mismatch not reported: %v", err)
	}
}

func TestLoadRejectsSizeMismatch(t *testing.T) {
	data := []byte("hello")
	entry := entryFor(data)
	entry.Bytes = 99
	registry := NewRegistry(fakeLoader{data})
	if err := registry.Load(context.Background(), storage(), entry, filepath.Join(t.TempDir(), "staged")); !errors.Is(err, ErrSize) {
		t.Fatalf("size mismatch not reported: %v", err)
	}
}

func TestLoadRejectsUnsafeDestination(t *testing.T) {
	data := []byte("hello")
	registry := NewRegistry(fakeLoader{data})
	entry := entryFor(data)
	if err := registry.Load(context.Background(), storage(), entry, "relative/path"); err == nil {
		t.Fatal("relative destination was accepted")
	}
}

func TestRegistryRejectsUnknownAdapter(t *testing.T) {
	registry := NewRegistry(fakeLoader{})
	storage := storage()
	storage.Kind = "carrier-pigeon"
	if err := registry.Load(context.Background(), storage, entryFor([]byte("x")), filepath.Join(t.TempDir(), "x")); err == nil {
		t.Fatal("unknown adapter was accepted")
	}
}
