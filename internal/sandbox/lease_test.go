package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFailedInitializationReturnsEveryBoxExactlyOnceAndHonorsCancellation(t *testing.T) {
	root := t.TempDir()
	binary := filepath.Join(root, "isolate-fixture")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\ncase \"$*\" in *--init*) exit 1;; esac\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	runner := NewIsolateRunner(binary, 920)
	for i := 0; i < 2; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
		start := time.Now()
		result := runner.Run(ctx, Command{Program: "/usr/bin/true", Dir: root, Limits: Limits{Wall: time.Second}})
		cancel()
		if !result.SandboxError || time.Since(start) > time.Second {
			t.Fatalf("initialization ignored cancellation: %+v", result)
		}
	}
	if len(runner.boxes) != 16 {
		t.Fatalf("lost a box lease: %d returned", len(runner.boxes))
	}
	seen := map[int]bool{}
	for i := 0; i < 16; i++ {
		box := <-runner.boxes
		if seen[box] {
			t.Fatalf("box %d could be leased by two concurrent runs", box)
		}
		seen[box] = true
	}
}

func TestParallelCapacityKeepsRoomForEveryInteractiveParticipant(t *testing.T) {
	runner := NewIsolateRunner("unused-fixture", 900)
	if runner.MaxParallelCases(1) != 16 || runner.MaxParallelCases(2) != 8 || runner.MaxParallelCases(0) != 0 {
		t.Fatal("parallel cases can exhaust the process-pair box budget")
	}
}
