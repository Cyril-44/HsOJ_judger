package executor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/cyril/HsOJ_judger/internal/checker"
	"github.com/cyril/HsOJ_judger/internal/judge"
	"golang.org/x/sys/unix"
)

func TestCollectFileIOOutputZeroCopyRenameAndSafety(t *testing.T) {
	root := t.TempDir()
	runDir := filepath.Join(root, "run")
	actualDir := filepath.Join(root, "out")
	if err := os.MkdirAll(runDir, 0700); err != nil {
		t.Fatal(err)
	}

	source := filepath.Join(runDir, "data.out")
	dest := filepath.Join(actualDir, "actual")
	if err := os.WriteFile(source, []byte("hello world\n"), 0644); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(source)
	if err != nil {
		t.Fatal(err)
	}
	beforeSys := before.Sys().(*syscall.Stat_t)

	if err := collectFileIOOutput(source, dest, 1024); err != nil {
		t.Fatalf("collectFileIOOutput failed: %v", err)
	}
	if _, err := os.Stat(source); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source still exists after rename: %v", err)
	}
	after, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	afterSys := after.Sys().(*syscall.Stat_t)
	if beforeSys.Dev != afterSys.Dev || beforeSys.Ino != afterSys.Ino {
		t.Fatalf("inode changed across collectFileIOOutput: (%d,%d) -> (%d,%d)", beforeSys.Dev, beforeSys.Ino, afterSys.Dev, afterSys.Ino)
	}

	// Rejects FIFO without blocking, symlinks, and hard links without creating dest.
	badDest := filepath.Join(actualDir, "should-not-exist")
	fifo := filepath.Join(runDir, "fifo.out")
	if err := unix.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	linkTarget := filepath.Join(root, "host-secret")
	if err := os.WriteFile(linkTarget, []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	sym := filepath.Join(runDir, "sym.out")
	if err := os.Symlink(linkTarget, sym); err != nil {
		t.Fatal(err)
	}
	hard := filepath.Join(runDir, "hard.out")
	if err := os.Link(linkTarget, hard); err != nil {
		t.Fatal(err)
	}
	for _, unsafePath := range []string{fifo, sym, hard} {
		done := make(chan error, 1)
		go func(p string) {
			done <- collectFileIOOutput(p, badDest, 1024)
		}(unsafePath)
		select {
		case err := <-done:
			if err == nil {
				t.Fatalf("unsafe output %s unexpectedly accepted", unsafePath)
			}
		case <-time.After(time.Second):
			t.Fatalf("unsafe output %s blocked worker", unsafePath)
		}
		if _, err := os.Stat(badDest); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("destination %s created for unsafe source %s", badDest, unsafePath)
		}
	}

	// Oversized regular file moves zero-copy and returns errSize for OLE classification.
	oversizedSrc := filepath.Join(runDir, "big.out")
	oversizedDest := filepath.Join(actualDir, "big-actual")
	if err := os.WriteFile(oversizedSrc, []byte("0123456789abcdef0123"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := collectFileIOOutput(oversizedSrc, oversizedDest, 8); !errors.Is(err, errSize) {
		t.Fatalf("oversized output error = %v, want errSize", err)
	}
	if info, err := os.Stat(oversizedDest); err != nil || info.Size() != 20 {
		t.Fatalf("oversized destination stat = (%v, %v)", info, err)
	}
}

func TestFileIOZeroCopyEndToEndVariants(t *testing.T) {
	t.Run("same input and output filename preserves read-only protection and replaces cleanly", func(t *testing.T) {
		b := newJobBuilder(judge.ProblemTraditional, "python")
		b.job.Tests = []judge.TestCase{{
			CaseID: "io-same", Group: 1, Scoring: judge.ScoringSum,
			Input:  b.addFile(judge.FileInput, []byte("7\n")),
			Answer: b.addFile(judge.FileAnswer, []byte("49\n")),
		}}
		b.job.Config.FileIO = &judge.FileIOConfig{Input: "same.txt", Output: "same.txt"}
		b.source([]byte("import os\nx = int(open('same.txt').read().strip())\nos.unlink('same.txt')\nopen('same.txt', 'w').write(f'{x*x}\\n')\n"))
		got := runRequest(t, b.job2(), b.store)
		if got.Verdict != judge.VerdictAccepted {
			t.Fatalf("verdict=%v case=%+v", got.Verdict, got.CaseResults)
		}
	})

	t.Run("missing output reports wrong answer", func(t *testing.T) {
		b := newJobBuilder(judge.ProblemTraditional, "python")
		b.job.Tests = []judge.TestCase{{
			CaseID: "io-missing", Group: 1, Scoring: judge.ScoringSum,
			Input:  b.addFile(judge.FileInput, []byte("1\n")),
			Answer: b.addFile(judge.FileAnswer, []byte("1\n")),
		}}
		b.job.Config.FileIO = &judge.FileIOConfig{Input: "a.in", Output: "a.out"}
		b.source([]byte("pass\n"))
		got := runRequest(t, b.job2(), b.store)
		if got.Verdict != judge.VerdictWrongAnswer {
			t.Fatalf("verdict=%v want wrong_answer (%+v)", got.Verdict, got.CaseResults)
		}
	})

	t.Run("testlib checker reads world-readable output without needing owner chmod", func(t *testing.T) {
		root := t.TempDir()
		actual := filepath.Join(root, "actual")
		input := filepath.Join(root, "input")
		answer := filepath.Join(root, "answer")
		for p, content := range map[string]string{actual: "42\n", input: "21\n", answer: "42\n"} {
			if err := os.WriteFile(p, []byte(content), 0644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chmod(actual, 0444); err != nil {
			t.Fatal(err)
		}
		checkerScript := filepath.Join(root, "check.sh")
		if err := os.WriteFile(checkerScript, []byte("#!/bin/sh\ntest \"$(cat \"$2\")\" = \"$(cat \"$3\")\"\n"), 0755); err != nil {
			t.Fatal(err)
		}
		req := testRequest(t, newJobBuilder(judge.ProblemTraditional, "python").job2(), newJobBuilder(judge.ProblemTraditional, "python").store)
		eval := checker.Evaluator{Config: checker.Config{Kind: checker.KindTestlib}, Runner: req.Runner}
		out := eval.Check(context.Background(), checker.FileRequest{
			InputPath: input, AnswerPath: answer, ActualPath: actual, WorkDir: root, ExecutablePath: checkerScript,
		})
		if !out.Accepted {
			t.Fatalf("testlib checker with 0444 output failed: %+v", out)
		}
	})
}

func TestCollectFileIOAcrossDevices(t *testing.T) {
	destRoot, err := os.MkdirTemp("/dev/shm", "hsoj-output-")
	if err != nil {
		t.Skip("separate tmpfs unavailable")
	}
	defer os.RemoveAll(destRoot)
	sourceRoot := t.TempDir()
	var a, b unix.Stat_t
	if unix.Stat(sourceRoot, &a) != nil || unix.Stat(destRoot, &b) != nil || a.Dev == b.Dev {
		t.Skip("need separate filesystems")
	}
	for _, size := range []int{0, 4, 30} {
		source := filepath.Join(sourceRoot, "data.out")
		dest := filepath.Join(destRoot, "actual")
		if err := os.WriteFile(source, make([]byte, size), 0600); err != nil {
			t.Fatal(err)
		}
		err := collectFileIOOutput(source, dest, 4)
		if (size <= 4 && err != nil) || (size > 4 && !errors.Is(err, errSize)) {
			t.Fatalf("size=%d err=%v", size, err)
		}
		if info, err := os.Stat(dest); err != nil || info.Size() != int64(min(size, 5)) {
			t.Fatalf("incorrect bounded copy: %v %v", info, err)
		}
	}
}
