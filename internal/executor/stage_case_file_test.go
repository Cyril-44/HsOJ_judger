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

func TestPrepareCaseFilesLeavesNoPersistentFileStoreCopies(t *testing.T) {
	b := newJobBuilder(judge.ProblemTraditional, "python")
	content := []byte("large test data\x00with bytes\n")
	id := b.addFile(judge.FileInput, content)
	request := testRequest(t, b.job2(), b.store)
	request.Files.Root = filepath.Join(request.WorkRoot, "file-cache")

	for i := 0; i < 3; i++ {
		staged, err := prepareCaseFiles(context.Background(), request, request.WorkRoot, judge.TestCase{Input: id}, false)
		if err != nil {
			t.Fatalf("stage case %d: %v", i, err)
		}
		got, err := os.ReadFile(staged.Input)
		if err != nil {
			staged.Release()
			t.Fatal(err)
		}
		if string(got) != string(content) {
			staged.Release()
			t.Fatalf("case %d bytes = %q, want %q", i, got, content)
		}
		info, err := os.Stat(staged.Input)
		if err != nil {
			staged.Release()
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0444 {
			staged.Release()
			t.Fatalf("case input mode = %o, want 0444", info.Mode().Perm())
		}
		inputPath := staged.Input
		staged.Release()
		if _, err := os.Stat(inputPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("uncached staged input still exists after release: %v", err)
		}
	}
	if _, err := os.Stat(request.Files.Root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("persistent FileStore root exists after staging, stat error = %v", err)
	}
}

func TestPrepareCaseFilesPreservesEmptyAndTransferErrors(t *testing.T) {
	b := newJobBuilder(judge.ProblemTraditional, "python")
	id := b.addFile(judge.FileInput, []byte("valid"))
	request := testRequest(t, b.job2(), b.store)
	request.Files.Root = filepath.Join(request.WorkRoot, "file-cache")

	empty, err := prepareCaseFiles(context.Background(), request, request.WorkRoot, judge.TestCase{}, false)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(empty.Input)
	empty.Release()
	if err != nil || len(data) != 0 {
		t.Fatalf("empty input = %q, err %v", data, err)
	}

	b.store.corrupt(id)
	if _, err := prepareCaseFiles(context.Background(), request, request.WorkRoot, judge.TestCase{Input: id}, false); !errors.Is(err, object.ErrChecksum) {
		t.Fatalf("corrupt object error = %v, want checksum error", err)
	}
	if _, err := prepareCaseFiles(context.Background(), request, request.WorkRoot, judge.TestCase{Input: "missing"}, false); !errors.Is(err, errPath) {
		t.Fatalf("missing file error = %v, want unsafe-reference error", err)
	}
	if _, _, err := acquireCaseObject(context.Background(), request, request.WorkRoot, id, judge.FileInput, "../input"); err == nil {
		t.Fatal("unsafe name was accepted")
	}
}
