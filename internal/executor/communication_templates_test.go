package executor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
)

func communicationTemplate(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("../../examples/communication", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestCommunicationTemplates(t *testing.T) {
	for _, mode := range []string{judge.CommunicationDualSource, judge.CommunicationSingleSource, judge.CommunicationSharedSource} {
		t.Run(mode, func(t *testing.T) {
			b := newJobBuilder(judge.ProblemCommunication, "cpp")
			b.job.SubmissionID = uuidOf("communication-template", []byte(mode))
			b.job.LanguageVersion = "17"
			b.job.Config.Interactor = &judge.FileRef{FileID: b.addFile(judge.FileInteractor, communicationTemplate(t, "interactor_"+mode+".cpp"))}
			b.job.Config.Communication = &judge.CommunicationConfig{Mode: mode}
			b.job.Config.Judge = &judge.JudgeOptions{ScoreMax: 1}
			switch mode {
			case judge.CommunicationDualSource:
				b.addSource(judge.RoleMain, communicationTemplate(t, "dual_source/main.cpp"))
				b.addSource(judge.RolePartner, communicationTemplate(t, "dual_source/partner.cpp"))
			case judge.CommunicationSingleSource:
				b.source(communicationTemplate(t, "single_source/solution.cpp"))
			case judge.CommunicationSharedSource:
				b.source(communicationTemplate(t, "shared_source/solution.cpp"))
			}
			names := []string{"01", "02", "03"}
			for _, name := range names {
				b.testCase(name, string(communicationTemplate(t, "testdata/"+name+".in")), string(communicationTemplate(t, "testdata/"+name+".ans")))
			}
			job := b.job2()
			if err := job.Validate(); err != nil {
				t.Fatal(err)
			}
			result := runRequest(t, job, b.store)
			if result.Verdict != judge.VerdictAccepted || len(result.CaseResults) != len(names) {
				t.Fatalf("template failed: %+v", result)
			}
			for i, name := range names {
				c := result.CaseResults[i]
				if c.Verdict != judge.VerdictAccepted || c.Score != 100 ||
					string(b.store.artifact(c.OutputFile)) != string(communicationTemplate(t, "expected/"+name+".b.out")) {
					t.Fatalf("testcase %s: %+v", name, c)
				}
				if mode == judge.CommunicationSingleSource {
					if c.StageATimeMS != nil || c.StageBTimeMS != nil || c.StageAOutputFile != nil {
						t.Fatalf("single mode ran multiple processes: %+v", c)
					}
				} else if string(b.store.artifact(c.StageAOutputFile)) != string(communicationTemplate(t, "expected/"+name+".a.out")) || c.StageATimeMS == nil || c.StageBTimeMS == nil || c.TimeMS != *c.StageATimeMS+*c.StageBTimeMS {
					t.Fatalf("A/B data missing: %+v", c)
				}
			}
		})
	}
}

func TestCommunicationTemplatesWrongReplies(t *testing.T) {
	for _, phase := range []string{"A", "B"} {
		t.Run(phase, func(t *testing.T) {
			b := newJobBuilder(judge.ProblemCommunication, "python")
			b.source([]byte("phase, value = input().split()\nvalue = int(value)\nprint(0 if phase == '" + phase + "' else (2 * value if phase == 'A' else value + 1), flush=True)\n"))
			b.testCase("01", string(communicationTemplate(t, "testdata/01.in")), string(communicationTemplate(t, "testdata/01.ans")))
			b.job.Config.Interactor = &judge.FileRef{FileID: b.addFile(judge.FileInteractor, communicationTemplate(t, "interactor_shared_source.cpp"))}
			b.job.Config.Communication = &judge.CommunicationConfig{Mode: judge.CommunicationSharedSource}
			request := testRequest(t, b.job2(), b.store)
			runner := &observedRunner{LocalRunner: sandbox.LocalRunner{AllowInsecure: true}}
			request.GroupRunner = runner
			result := (CommunicationExecutor{}).Execute(context.Background(), request)
			if result.Verdict != judge.VerdictWrongAnswer || len(result.CaseResults) != 1 {
				t.Fatalf("wrong reply was not rejected: %+v", result)
			}
			c := result.CaseResults[0]
			if !strings.Contains(c.CheckerMessage, "Phase "+phase+": expected") {
				t.Fatalf("missing phase diagnosis: %+v", c)
			}
			if phase == "A" && (string(b.store.artifact(c.StageAOutputFile)) != "0\n" || string(b.store.artifact(c.OutputFile)) != "") {
				t.Fatalf("A failure did not retain output and stop B: %+v", c)
			}
			if phase == "B" && (string(b.store.artifact(c.StageAOutputFile)) != "42\n" || string(b.store.artifact(c.OutputFile)) != "0\n") {
				t.Fatalf("B failure did not retain both outputs: %+v", c)
			}
		})
	}
}
