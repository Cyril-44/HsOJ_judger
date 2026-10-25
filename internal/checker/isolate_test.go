package checker

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/cyril/HsOJ_judger/internal/sandbox"
)

func TestRealIsolateTestlibPrivateFiles(t *testing.T) {
	if os.Getenv("JUDGE_SECURITY_REAL_ISOLATE") != "1" {
		t.Skip("requires a judge host with isolate; set JUDGE_SECURITY_REAL_ISOLATE=1")
	}
	root := t.TempDir()
	buildDir := filepath.Join(root, "checker")
	if err := os.Mkdir(buildDir, 0700); err != nil {
		t.Fatal(err)
	}
	// This checker must read all three streams and cannot alter case files.
	source := filepath.Join(buildDir, "checker.cpp")
	write(t, source, `#include "testlib.h"
int main(int argc, char** argv) {
  registerTestlibCmd(argc, argv);
  for (int i = 1; i <= 3; ++i) {
    FILE* f = fopen(argv[i], "ab");
    if (f) { fclose(f); quitf(_fail, "case file was writable"); }
    std::string probe = std::string(argv[i]) + ".checker-write";
    f = fopen(probe.c_str(), "wb");
    if (f) { fclose(f); remove(probe.c_str()); quitf(_fail, "case directory was writable"); }
  }
  if ((!inf.seekEof() && inf.readInt() != 42) || (!ans.seekEof() && ans.readInt() != 42))
    quitf(_fail, "invalid fixture");
  if (ouf.readInt() != 42) quitf(_wa, "different answer");
  quitf(_ok, "all private files readable and immutable");
}`)
	include, err := filepath.Abs("../../assets/testlib")
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(buildDir, "checker")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if output, err := exec.CommandContext(ctx, "/usr/bin/g++", "-std=c++17", "-O2", "-I"+include, "-o", binary, source).CombinedOutput(); err != nil {
		t.Fatalf("compile temporary checker: %v: %s", err, output)
	}
	if err := os.Chmod(binary, 0755); err != nil {
		t.Fatal(err)
	}
	runner := sandbox.NewIsolateRunner("/usr/bin/isolate", 960)
	for _, fixture := range []struct {
		name, actual string
		external     bool
		empty        bool
	}{
		{name: "stdout accepted", actual: "42"},
		{name: "stdout wrong answer", actual: "41"},
		{name: "separate submitted file accepted", actual: "42", external: true},
		{name: "separate submitted file wrong answer", actual: "41", external: true},
		{name: "empty input and answer", actual: "42", empty: true},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			privateDir := filepath.Join(t.TempDir(), "private")
			if err := os.Mkdir(privateDir, 0700); err != nil {
				t.Fatal(err)
			}
			input, output, answer := filepath.Join(privateDir, "input"), filepath.Join(privateDir, "actual"), filepath.Join(privateDir, "answer")
			if fixture.external {
				output = filepath.Join(t.TempDir(), "submitted-answer")
			}
			text := "42"
			if fixture.empty {
				text = ""
			}
			// These 0600 files reproduce stdout creation under UMask=0077.
			write(t, input, text)
			write(t, output, fixture.actual)
			write(t, answer, text)
			outcome := (Evaluator{Config: Config{Kind: KindTestlib}, Runner: runner}).Check(ctx, FileRequest{
				InputPath: input, ActualPath: output, AnswerPath: answer,
				WorkDir: root, PrivateDir: privateDir, ExecutablePath: binary,
			})
			if outcome.Fatal || outcome.Accepted != (fixture.actual == "42") {
				t.Fatalf("checker could not grade private files: %+v", outcome)
			}
		})
	}
}
