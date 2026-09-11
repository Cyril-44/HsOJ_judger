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
