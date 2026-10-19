package sandbox

import (
	"bytes"
	"context"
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
