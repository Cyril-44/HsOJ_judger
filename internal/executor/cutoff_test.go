package executor

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"

	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/scheduler"
)

func TestCutoffRechecksCasesWaitingForAnExecutionSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		// Three consumers can claim tasks, but only two can reserve a sandbox.
		pool := scheduler.NewPool(ctx, 3, 2, 8<<30)
		defer pool.Close()
		job := judge.Job{JobID: "job", RunID: "run", Attempt: 1}
		release := make([]chan struct{}, 5)
		for i := range release {
			release[i] = make(chan struct{})
			job.Tests = append(job.Tests, judge.TestCase{CaseID: fmt.Sprint(i), Group: 1, Scoring: judge.ScoringMin})
		}
		runStarted := make(chan int, len(release))
		done := make(chan []judge.CaseResult, 1)
		request := Request{Job: job, Pool: pool, MaxConcurrent: 3}
		failedIndex := -1
		go func() {
			done <- runCases(ctx, request, func(ctx context.Context, index int) judge.CaseResult {
				runStarted <- index
				select {
				case <-release[index]:
				case <-ctx.Done():
					return caseResult(job, index, job.Tests[index], judge.VerdictSystemError, 0)
				}
				score := 100
				if index == failedIndex {
					score = 0
				}
				return caseResult(job, index, job.Tests[index], judge.VerdictAccepted, score)
			})
		}()
		first, second := <-runStarted, <-runStarted
		synctest.Wait()
		failedIndex = first
		close(release[first])
		synctest.Wait()
		select {
		case unexpected := <-runStarted:
			t.Errorf("case %d executed after cutoff while waiting for its slot", unexpected)
			cancel()
		default:
		}
		// An overlapping submission uses the same pool and group ordinal.
		other := request
		other.Job.JobID = "other-job"
		other.Job.Tests = job.Tests[:1]
		if result := runCases(ctx, other, func(_ context.Context, index int) judge.CaseResult {
			return caseResult(other.Job, index, other.Job.Tests[index], judge.VerdictAccepted, 100)
		})[0]; result.Verdict != judge.VerdictAccepted {
			t.Errorf("another submission inherited the cutoff: %+v", result)
		}
		close(release[second])
		results := <-done
		for i, result := range results {
			want := judge.VerdictSkipped
			if i == first || i == second {
				want = judge.VerdictAccepted
			}
			if result.CaseNo != i+1 || result.CaseID != job.Tests[i].CaseID || result.Verdict != want {
				t.Errorf("case %d: %+v; want %v", i, result, want)
			}
		}
		if got := overallVerdict(results); got != judge.VerdictAccepted {
			t.Fatalf("skipped result overrode AC: %v", got)
		}
		if results[first].Score != 0 || results[second].Score != 100 {
			t.Fatalf("running results were overwritten: %+v", results)
		}

		// The same group ordinals in another attempt start with no cutoff.
		job.Attempt++
		request.Job = job
		for _, result := range runCases(ctx, request, func(_ context.Context, index int) judge.CaseResult {
			return caseResult(job, index, job.Tests[index], judge.VerdictAccepted, 100)
		}) {
			if result.Verdict != judge.VerdictAccepted {
				t.Fatalf("retry inherited a cutoff: %+v", result)
			}
		}
	})
}

func TestCutoffFollowsOnlyProvenFailuresThroughDependencies(t *testing.T) {
	tests := []judge.TestCase{
		{Group: 1, Scoring: judge.ScoringMin},
		{Group: 2, DependsOn: []int{1, 3}},
		{Group: 3, DependsOn: []int{2}},
		{Group: 4, DependsOn: []int{3}},
		{Group: 5, Scoring: judge.ScoringSum},
		{Group: 6, DependsOn: []int{5}},
		{Group: 7, Scoring: judge.ScoringSum, DependsOn: []int{7}},
	}
	s := newCaseCutoff(tests)
	s.finish(1, judge.CaseResult{Verdict: judge.VerdictSystemError})
	s.finish(1, judge.CaseResult{Verdict: judge.VerdictAccepted, Score: 100})
	for i := 1; i <= 7; i++ {
		if reason := s.skipReason(i); reason != "" {
			t.Fatalf("group %d cut off before a scored failure: %s", i, reason)
		}
	}
	s.finish(1, judge.CaseResult{Verdict: judge.VerdictAccepted, Score: 50})
	if reason := s.skipReason(1); reason != "" {
		t.Fatalf("positive partial credit cut off its Min group: %s", reason)
	}
	for _, i := range []int{2, 3, 4} {
		if reason := s.skipReason(i); reason != "subtask dependency failed" {
			t.Fatalf("group %d was not cut off by a transitive dependency: %q", i, reason)
		}
	}
	s.finish(5, judge.CaseResult{Verdict: judge.VerdictWrongAnswer})
	if reason := s.skipReason(5); reason != "" {
		t.Fatalf("a zero cut off another case in a Sum group: %s", reason)
	}
	if reason := s.skipReason(6); reason != "subtask dependency failed" {
		t.Fatalf("failure in a Sum group did not block its dependent: %q", reason)
	}
	s.finish(7, judge.CaseResult{Verdict: judge.VerdictAccepted, Score: 75})
	if reason := s.skipReason(7); reason != "subtask dependency failed" {
		t.Fatalf("a failed self dependency did not cut off its group: %q", reason)
	}
	s.finish(1, judge.CaseResult{Verdict: judge.VerdictAccepted, Score: 0})
	if reason := s.skipReason(1); reason != "minimum subtask score is already zero" {
		t.Fatalf("AC 0%% failed to cut off a Min group: %q", reason)
	}
}

func TestCancelledCasesRemainSystemErrors(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	job := judge.Job{Tests: []judge.TestCase{
		{CaseID: "first", Group: 1, Scoring: judge.ScoringMin},
		{CaseID: "tail", Group: 1, Scoring: judge.ScoringMin},
	}}
	results := runCases(ctx, Request{Job: job, MaxConcurrent: 1}, func(_ context.Context, index int) judge.CaseResult {
		if index != 0 {
			t.Error("cancelled case executed")
		}
		cancel()
		return caseResult(job, index, job.Tests[index], judge.VerdictSystemError, 0)
	})
	for _, result := range results {
		if result.Verdict != judge.VerdictSystemError {
			t.Fatalf("cancelled case was counted as a cutoff: %+v", result)
		}
	}
}
