package executor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/object"
)

func TestStageCaseFileLeavesNoPersistentTestCopies(t *testing.T) {
	b := newJobBuilder(judge.ProblemTraditional, "python")
	content := []byte("large test data\x00with bytes\n")
	id := b.addFile(judge.FileInput, content)
	request := testRequest(t, b.job2(), b.store)
	request.Files.Root = filepath.Join(request.WorkRoot, "file-cache")

	for i := 0; i < 3; i++ {
		destination := filepath.Join(request.WorkRoot, "cases", string(rune('a'+i)), "input")
		if err := stageCaseFile(context.Background(), request, id, judge.FileInput, destination, "input"); err != nil {
			t.Fatalf("stage case %d: %v", i, err)
		}
		got, err := os.ReadFile(destination)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(content) {
			t.Fatalf("case %d bytes = %q, want %q", i, got, content)
		}
		info, err := os.Stat(destination)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0644 {
			t.Fatalf("case destination mode = %o, want 644", info.Mode().Perm())
		}
	}
	if _, err := os.Stat(request.Files.Root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("persistent FileStore root exists after staging, stat error = %v", err)
	}
}

func TestStageCaseFilePreservesEmptyAndTransferErrors(t *testing.T) {
	b := newJobBuilder(judge.ProblemTraditional, "python")
	id := b.addFile(judge.FileInput, []byte("valid"))
	request := testRequest(t, b.job2(), b.store)
	request.Files.Root = filepath.Join(request.WorkRoot, "file-cache")
	empty := filepath.Join(request.WorkRoot, "empty")
	if err := stageCaseFile(context.Background(), request, "", judge.FileInput, empty, "input"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(empty)
	if err != nil || len(data) != 0 {
		t.Fatalf("empty input = %q, err %v", data, err)
	}

	b.store.corrupt(id)
	err = stageCaseFile(context.Background(), request, id, judge.FileInput, filepath.Join(request.WorkRoot, "bad"), "input")
	if !errors.Is(err, object.ErrChecksum) {
		t.Fatalf("corrupt object error = %v, want checksum error", err)
	}
	err = stageCaseFile(context.Background(), request, "missing", judge.FileInput, filepath.Join(request.WorkRoot, "missing"), "input")
	if !errors.Is(err, errPath) {
		t.Fatalf("missing file error = %v, want unsafe-reference error", err)
	}
	if err := stageCaseFile(context.Background(), request, id, judge.FileInput, filepath.Join(request.WorkRoot, "unsafe"), "../input"); err == nil {
		t.Fatal("unsafe name was accepted")
	}
}
