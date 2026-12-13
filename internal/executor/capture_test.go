package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/cyril/HsOJ_judger/internal/compiler"
	"github.com/cyril/HsOJ_judger/internal/judge"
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

func TestPerCaseOutputDoesNotUseArtifactStorage(t *testing.T) {
	b := newJobBuilder(judge.ProblemTraditional, "python")
	b.source([]byte("print('captured')\n"))
	b.testCase("case-1", "", "")
	b.store.artifactErr = errors.New("storage unavailable")
	result := runRequest(t, b.job2(), b.store)
	if result.Verdict != judge.VerdictWrongAnswer || previewText(result.CaseResults[0].OutputPreview) != "captured\n" || len(b.store.uploads) != 0 {
		t.Fatalf("per-case output was stored or lost: %+v", result)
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
			if err != nil || !bytes.Equal(spooled, payload[:1024]) {
				t.Fatal("capture did not enforce the preview cap")
			}
			capture.cleanup()
		}
		if !enabled && capture.path != "" {
			t.Fatal("disabled capture allocated a recording")
		}
	}
}

func TestCasePreviewBoundsAndSanitizesOutput(t *testing.T) {
	dir := t.TempDir()
	large := filepath.Join(dir, "large")
	payload := append(bytes.Repeat([]byte("x"), 1023), 0xff, 'z')
	if err := os.WriteFile(large, payload, 0600); err != nil {
		t.Fatal(err)
	}
	preview := previewFile(large, int64(len(payload)))
	if len(preview.Preview) > 1024 || !preview.Truncated || preview.Bytes != int64(len(payload)) || !utf8.ValidString(preview.Preview) {
		t.Fatalf("invalid bounded preview: %+v", preview)
	}
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, nil, 0600); err != nil {
		t.Fatal(err)
	}
	preview = previewFile(empty, 0)
	if preview == nil || preview.Preview != "" || preview.Bytes != 0 || preview.Truncated {
		t.Fatalf("empty output preview lost: %+v", preview)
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
		if result.Verdict != judge.VerdictAccepted || previewText(c.StderrPreview) != "user diagnostic\n" {
			t.Fatalf("result=%+v", result)
		}
		if enabled && (previewText(c.OutputPreview) != "42\n" || previewText(c.FeedPreview) != "42\n") {
			t.Fatal("recording missing")
		}
		if !enabled && (c.OutputPreview != nil || c.FeedPreview != nil) {
			t.Fatal("disabled recording returned a transcript")
		}
		if c.OutputFile != nil || c.FeedFile != nil || len(b.store.uploads) != 0 {
			t.Fatal("per-case transcript was persisted")
		}
	}
}
