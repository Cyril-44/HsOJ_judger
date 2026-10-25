package sandbox

import (
	"bytes"
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestFIFOGroupRunnerStreams(t *testing.T) {
	runner := FIFOGroupRunner{Runner: LocalRunner{AllowInsecure: true}}
	var output bytes.Buffer
	results := runner.RunGroup(context.Background(), []ProcessSpec{{
		Name:   "cat",
		Stdin:  strings.NewReader("hello"),
		Stdout: &output,
		Command: Command{
			Program: "/bin/cat", Dir: t.TempDir(),
			Limits: Limits{Wall: 2 * time.Second, OutputBytes: 4096},
		},
	}})
	if results[0].Result.SandboxError || results[0].Result.ExitCode != 0 {
		t.Fatalf("result=%+v", results[0])
	}
	if output.String() != "hello" {
		t.Fatalf("output=%q", output.String())
	}
}

// Pipes do not enforce RLIMIT_FSIZE. The host bridge must cap captures itself.
func TestFIFOGroupRunnerBoundsPipeOutput(t *testing.T) {
	runner := FIFOGroupRunner{Runner: LocalRunner{AllowInsecure: true}}
	var capture bytes.Buffer
	results := runner.RunGroup(context.Background(), []ProcessSpec{{Name: "output", Stdout: &capture, Command: Command{Program: "/usr/bin/python3", Args: []string{"-c", "import os; os.write(1,b'x'*(4*1024*1024))"}, Dir: t.TempDir(), Limits: Limits{Wall: 2 * time.Second, OutputBytes: 4096}}}})
	if capture.Len() > 4097 || !results[0].Result.OutputLimit {
		t.Fatalf("pipe bypassed output limit: %d bytes, result=%+v", capture.Len(), results[0].Result)
	}
}

// B must not start before A exits, and waiting for A must not consume B's wall budget.
func TestProcessDependencyStartsItsOwnDeadline(t *testing.T) {
	root := t.TempDir()
	marker := root + "/finished-a"
	runner := LocalRunner{AllowInsecure: true}
	results := runner.RunGroup(context.Background(), []ProcessSpec{
		{Name: "A", Command: Command{Program: "/usr/bin/python3", Args: []string{"-c", "import time; time.sleep(0.4); open(" + strconv.Quote(marker) + ",'w').write('done')"}, Dir: root, Limits: Limits{Wall: time.Second}}},
		{Name: "B", StartAfter: "A", Command: Command{Program: "/usr/bin/python3", Args: []string{"-c", "import os,time; assert os.path.exists(" + strconv.Quote(marker) + "); time.sleep(0.03)"}, Dir: root, Limits: Limits{Wall: 300 * time.Millisecond}}},
	})
	for _, result := range results {
		if result.Result.SandboxError || result.Result.TimedOut || result.Result.ExitCode != 0 {
			t.Fatalf("ordered process failed: %+v", result)
		}
	}
}

func TestProcessDependencyFailureDoesNotStartB(t *testing.T) {
	root := t.TempDir()
	marker := root + "/b-started"
	results := (LocalRunner{AllowInsecure: true}).RunGroup(context.Background(), []ProcessSpec{
		{Name: "A", Command: Command{Program: "/usr/bin/python3", Args: []string{"-c", "raise SystemExit(1)"}, Dir: root, Limits: Limits{Wall: time.Second}}},
		{Name: "B", StartAfter: "A", Command: Command{Program: "/usr/bin/python3", Args: []string{"-c", "open(" + strconv.Quote(marker) + ",'w').write('unexpected')"}, Dir: root, Limits: Limits{Wall: time.Second}}},
	})
	if results[0].Result.ExitCode != 1 || !results[1].Result.SandboxError {
		t.Fatalf("results=%+v", results)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("B started after A failed: %v", err)
	}
}
