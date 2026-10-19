package executor

import (
	"context"
	"sync"

	"github.com/cyril/HsOJ_judger/internal/judge"
)

// caseGroup collects the tests of one protocol-v3 subtask. The tests array
// arrives in dependency-topological order, so first-appearance order is the
// execution order and dependencies always produce results first.
type caseGroup struct {
	ordinal int
	min     bool
	deps    []int
	indices []int
}

func planGroups(tests []judge.TestCase) []*caseGroup {
	byOrdinal := make(map[int]*caseGroup)
	var order []*caseGroup
	for i := range tests {
		test := &tests[i]
		group, ok := byOrdinal[test.Group]
		if !ok {
			group = &caseGroup{
				ordinal: test.Group,
				min:     test.Scoring == judge.ScoringMin,
				deps:    append([]int(nil), test.DependsOn...),
			}
			byOrdinal[test.Group] = group
			order = append(order, group)
		}
		group.indices = append(group.indices, i)
	}
	return order
}

// dependenciesMet mirrors the API's SCC gating: a group runs only when every
// dependency group is fully accepted. Failed and skipped groups are never
// marked passed, so cycles and downstream groups cascade to skipped.
func (g *caseGroup) dependenciesMet(passed map[int]bool) bool {
	for _, dep := range g.deps {
		if !passed[dep] {
			return false
		}
	}
	return true
}

// caseLimits resolves the effective limits for one test: the group-level
// override when the job carries one, otherwise the job-level limits.
func caseLimits(job judge.Job, test judge.TestCase) judge.Limits {
	if test.Limits != nil {
		return *test.Limits
	}
	return job.Limits
}

// runGroupedCases executes every test with protocol-v3 group semantics:
// groups run in array (topological) order; a group whose dependencies are not
// fully accepted is reported as skipped in full; inside a "min" group the
// remaining not-yet-started cases are skipped as soon as one case earns 0
// (the group is lost either way); a system error stops the whole job and
// everything not yet run reports system_error. Cases within one group share
// the bounded worker pool.
func runGroupedCases(ctx context.Context, request Request, runCase func(context.Context, int) judge.CaseResult) []judge.CaseResult {
	job := request.Job
	results := make([]judge.CaseResult, len(job.Tests))
	passed := make(map[int]bool)
	fatal := false
	var artifacts sync.Mutex
	remaining := 1 << 20
	original := runCase
	runCase = func(ctx context.Context, index int) judge.CaseResult {
		result := original(ctx, index)
		artifacts.Lock()
		defer artifacts.Unlock()
		truncated := false
		for _, text := range []*string{&result.Output, &result.Feed, &result.Stderr, &result.CheckerMessage, &result.Message} {
			if len(*text) > remaining {
				*text = trimPartialRune((*text)[:remaining])
				truncated = true
			}
			remaining -= len(*text)
		}
		if truncated {
			result.Message = noteArtifactTruncation(result.Message, "job text budget")
		}
		return result
	}
	for _, group := range planGroups(job.Tests) {
		if fatal {
			for _, i := range group.indices {
				results[i] = caseResult(job, i, job.Tests[i], judge.VerdictSystemError, 0)
				results[i].Message = "not run after system error"
			}
			continue
		}
		if !group.dependenciesMet(passed) {
			for _, i := range group.indices {
				results[i] = caseResult(job, i, job.Tests[i], judge.VerdictSkipped, 0)
				results[i].Message = "skipped: dependency group not fully accepted"
			}
			continue
		}
		runGroupCases(ctx, request, group, results, runCase)
		accepted := true
		for _, i := range group.indices {
			if results[i].Verdict != judge.VerdictAccepted {
				accepted = false
			}
			if results[i].Verdict == judge.VerdictSystemError {
				fatal = true
			}
		}
		if accepted {
			passed[group.ordinal] = true
		}
	}
	return results
}

// runGroupCases drives one group's cases through the bounded pool. Min groups
// stop scheduling as soon as a case earns 0; a system error cancels in-flight
// work and terminal-marks every unwritten case of the group.
func runGroupCases(ctx context.Context, request Request, group *caseGroup, results []judge.CaseResult, runCase func(context.Context, int) judge.CaseResult) {
	job := request.Job
	indices := group.indices
	workers := request.MaxConcurrent
	if workers <= 0 {
		workers = 1
	}
	if workers > len(indices) {
		workers = len(indices)
	}
	ready := make(chan int)
	type delivery struct {
		index  int
		result judge.CaseResult
	}
	deliveries := make(chan delivery)
	groupCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var workerGroup sync.WaitGroup
	for worker := 0; worker < workers; worker++ {
		workerGroup.Add(1)
		go func() {
			defer workerGroup.Done()
			for index := range ready {
				deliveries <- delivery{index: index, result: runCase(groupCtx, index)}
			}
		}()
	}
	go func() {
		workerGroup.Wait()
		close(deliveries)
	}()

	active, done, cursor := 0, 0, 0
	terminal := func(verdict judge.Verdict, message string) {
		for ; cursor < len(indices); cursor++ {
			i := indices[cursor]
			results[i] = caseResult(job, i, job.Tests[i], verdict, 0)
			results[i].Message = message
			done++
		}
	}
schedule:
	for done < len(indices) {
		for cursor < len(indices) && active < workers {
			ready <- indices[cursor]
			cursor++
			active++
		}
		if active == 0 {
			break schedule
		}
		item := <-deliveries
		active--
		done++
		results[item.index] = item.result
		if item.result.Verdict == judge.VerdictSystemError {
			cancel()
			terminal(judge.VerdictSystemError, "not run after system error")
			continue
		}
		if group.min && (item.result.Verdict != judge.VerdictAccepted || item.result.Score <= 0) {
			terminal(judge.VerdictSkipped, "skipped: min group already lost")
		}
	}
	cancel()
	close(ready)
	for range deliveries {
	}
}
