package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/cyril/HsOJ_judger/internal/compiler"
	"github.com/cyril/HsOJ_judger/internal/judge"
	"io"
	"os"
	"testing"
)

func TestCompileDiagnosticsStayValidAndBoundedAfterJSONEncoding(t *testing.T) {
	b := newJobBuilder(judge.ProblemTraditional, "cpp")
	b.source([]byte("invalid source"))
	b.testCase("case-1", "", "")
	result := compileTerminal(context.Background(), Request{Job: b.job2()}, compiler.FileResult{
		Failure: compiler.FailureCompileError, Message: strings.Repeat("\xffx", 10000),
	}, time.Now())
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var decoded judge.JobResult
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	diagnostic := decoded.CaseResults[0].Message
	if len(diagnostic) > 4096 || len(decoded.Message) > 4096 || !utf8.ValidString(diagnostic) || diagnostic == "compilation failed" {
		t.Fatal("compiler diagnostic missing or exceeds wire limits")
	}
	if err := decoded.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestCompileTerminalStreamsAndCleansDiagnosticFile(t *testing.T) {
	b := newJobBuilder(judge.ProblemTraditional, "cpp")
	b.source([]byte("not valid c++"))
	b.testCase("case-1", "", "")
	request := testRequest(t, b.job2(), b.store)
	unit, err := assembleUnit(context.Background(), request.Files, request.Job, judge.RoleMain, ".cpp")
	if err != nil {
		t.Fatal(err)
	}
	definition, _ := languageDefinition(request, "cpp")
	build, outcome := compileAssembled(context.Background(), request, "cpp", definition, unit, "objects")
	if build != nil || outcome.DiagnosticPath == "" {
		t.Fatalf("expected retained compile diagnostics: %+v", outcome)
	}
	path := outcome.DiagnosticPath
	result := compileTerminal(context.Background(), request, outcome, time.Now())
	if result.Verdict != judge.VerdictCompileError || result.CompileFile == nil || result.Message != "" || result.CaseResults[0].Message != "" {
		t.Fatalf("compile result was not artifact-backed: %+v", result)
	}
	if len(b.store.artifact(result.CompileFile)) == 0 {
		t.Fatal("compile artifact was empty")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("diagnostic workspace was not cleaned: %v", err)
	}
}

func TestArtifactUploadFailureBecomesSystemError(t *testing.T) {
	b := newJobBuilder(judge.ProblemTraditional, "python")
	b.source([]byte("print('captured')\n"))
	b.testCase("case-1", "", "")
	b.store.artifactErr = errors.New("storage unavailable")
	result := runRequest(t, b.job2(), b.store)
	if result.Verdict != judge.VerdictSystemError || result.CaseResults[0].Verdict != judge.VerdictSystemError || result.CaseResults[0].Message != "store artifact failed" || result.CaseResults[0].OutputFile != nil {
		t.Fatalf("artifact failure was not surfaced deterministically: %+v", result)
	}
}

func TestCompleteCapturePreservesForwardedStream(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		capture, err := newStreamCaptureAt(w, enabled, t.TempDir()+"/capture")
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan []byte, 1)
		go func() { data, _ := io.ReadAll(r); _ = r.Close(); done <- data }()
		payload := bytes.Repeat([]byte("0123456789"), 20000)
		if _, err := capture.writer().Write(payload); err != nil {
			t.Fatal(err)
		}
		_ = capture.writer().Close()
		if !bytes.Equal(<-done, payload) {
			t.Fatal("forwarding changed")
		}
		if enabled {
			spooled, err := os.ReadFile(capture.path)
			if err != nil || !bytes.Equal(spooled, payload) {
				t.Fatal("capture omitted or inlined stream bytes")
			}
			capture.cleanup()
		}
		if !enabled && capture.path != "" {
			t.Fatal("disabled capture allocated a recording")
		}
	}
}
func TestInteractiveRecordingCanBeDisabledWithoutChangingResult(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		b := newJobBuilder(judge.ProblemInteractive, "python")
		b.source([]byte("import sys\nprint(sys.stdin.readline().strip(), flush=True)\nprint('user diagnostic',file=sys.stderr)\n"))
		b.testCase("case-1", "", "42\n")
		b.job.Tests[0].RecordInteraction = &enabled
		source := `#include "testlib.h"
#include <iostream>
int main(int argc,char** argv){registerInteraction(argc,argv);int expected=ans.readInt();std::cout << expected << std::endl;if(ouf.readInt()!=expected)quitf(_wa,"wrong");quitf(_ok,"ok");}`
		b.job.Config.Interactor = &judge.FileRef{FileID: b.addFile(judge.FileInteractor, []byte(source))}
		result := runRequest(t, b.job2(), b.store)
		c := result.CaseResults[0]
		if result.Verdict != judge.VerdictAccepted || string(b.store.artifact(c.StderrFile)) != "user diagnostic\n" {
			t.Fatalf("result=%+v", result)
		}
		if enabled && (string(b.store.artifact(c.OutputFile)) != "42\n" || string(b.store.artifact(c.FeedFile)) != "42\n") {
			t.Fatal("recording missing")
		}
		if enabled && (b.store.upload(c.OutputFile).kind != "output" || b.store.upload(c.FeedFile).kind != "feed") {
			t.Fatal("transcript artifacts used unexpected kinds")
		}
		if !enabled && (c.OutputFile != nil || c.FeedFile != nil) {
			t.Fatal("recording was not disabled")
		}
	}
}
