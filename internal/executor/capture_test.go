package executor

import (
	"bytes"
	"encoding/json"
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
	result := compileTerminal(b.job2(), compiler.FileResult{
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
	if len(decoded.CompileError) > judge.MaxCheckerBytes || len(decoded.Message) > 4096 || !utf8.ValidString(decoded.CompileError) || decoded.Message == "compilation failed" {
		t.Fatal("compiler diagnostic missing or exceeds wire limits")
	}
	if err := decoded.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestCompleteCapturePreservesForwardedStream(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		capture := newStreamCapture(w, enabled)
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
		text, clipped := capture.text()
		if enabled && (clipped || text != string(payload)) {
			t.Fatal("capture omitted stream bytes")
		}
		if !enabled && (capture.data != nil || text != "" || clipped) {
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
		if result.Verdict != judge.VerdictAccepted || c.Stderr != "user diagnostic" {
			t.Fatalf("result=%+v", result)
		}
		if enabled && (c.Output != "42\n" || c.Feed != "42\n") {
			t.Fatal("recording missing")
		}
		if !enabled && (c.Output != "" || c.Feed != "") {
			t.Fatal("recording was not disabled")
		}
	}
}
