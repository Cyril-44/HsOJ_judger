package checker

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"unicode"

	"github.com/cyril/HsOJ_judger/internal/job"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
)

type Request struct {
	Job      job.Job
	Test     job.TestCase
	Actual   []byte
	Expected []byte
}

type Outcome struct {
	Accepted bool
	Message  string
	Score    int
}

type Checker interface {
	Check(ctx context.Context, request Request) Outcome
}

type Exact struct{}

func (Exact) Check(_ context.Context, r Request) Outcome {
	if bytes.Equal(r.Actual, r.Expected) {
		return Outcome{Accepted: true, Score: 100}
	}
	return Outcome{Message: "output differs", Score: 0}
}

type Token struct{}

func (Token) Check(_ context.Context, r Request) Outcome {
	a, e := strings.FieldsFunc(string(r.Actual), unicode.IsSpace), strings.FieldsFunc(string(r.Expected), unicode.IsSpace)
	if len(a) != len(e) {
		return Outcome{Message: fmt.Sprintf("expected %d tokens, got %d", len(e), len(a))}
	}
	for i := range a {
		if a[i] != e[i] {
			return Outcome{Message: fmt.Sprintf("token %d differs", i+1)}
		}
	}
	return Outcome{Accepted: true, Score: 100}
}

type SpecialJudge struct {
	Runner sandbox.Runner
}

func (s SpecialJudge) Check(ctx context.Context, r Request) Outcome {
	if s.Runner == nil || r.Job.Checker.Command == "" {
		return Outcome{Message: "special judge is not configured"}
	}
	cmd := sandbox.ShellCommand(r.Job.Checker.Command, "", sandbox.Limits{Wall: r.Job.Limits.WallDuration()})
	cmd.Stdin = append(append([]byte{}, r.Expected...), r.Actual...)
	res := s.Runner.Run(ctx, cmd)
	if res.Err != nil || res.ExitCode != 0 {
		return Outcome{Message: string(res.Stderr)}
	}
	return Outcome{Accepted: true, Score: 100}
}

func For(j job.Job, runner sandbox.Runner) Checker {
	switch j.Checker.Kind {
	case "token":
		return Token{}
	case "special_judge":
		return SpecialJudge{Runner: runner}
	default:
		if j.ProblemType == job.SpecialJudge {
			return SpecialJudge{Runner: runner}
		}
		return Exact{}
	}
}
