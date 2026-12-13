package executor

import (
	"context"
	"errors"
	"sync"

	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/scheduler"
)

// caseGroup collects the tests of one subtask. The tests array
// preserves case numbering and groups determine the fair enqueue order.
type caseGroup struct {
	min     bool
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
				min: test.Scoring == judge.ScoringMin,
			}
			byOrdinal[test.Group] = group
			order = append(order, group)
		}
		group.indices = append(group.indices, i)
	}
	return order
}

// caseLimits resolves the effective limits for one test: the group-level
// override when the job carries one, otherwise the job-level limits.
func caseLimits(job judge.Job, test judge.TestCase) judge.Limits {
	if test.Limits != nil {
		return *test.Limits
	}
	return job.Limits
}

// A and B in communication problems run in sequence. Only the interactor
// overlaps the contestant. A special checker runs after the contestant.
func caseMemory(job judge.Job, test judge.TestCase) int64 {
	memory := caseLimits(job, test).Memory()
	if job.ProblemType == judge.ProblemInteractive || job.ProblemType == judge.ProblemCommunication {
		return memory + interactorLimits(job, test).MemoryBytes
	}
	if !job.RunOnly && job.Config.Checker != nil && job.Config.Checker.Kind == judge.CheckerTestlib {
		return max(memory, 256<<20)
	}
	return memory
}

// caseOrder interleaves subtasks so a large first group cannot hide all others.
// Result indices and case numbers always retain the API's original order.
func caseOrder(tests []judge.TestCase) []int {
	groups := planGroups(tests)
	order := make([]int, 0, len(tests))
	for round := 0; len(groups) > 0; round++ {
		remaining := groups[:0]
		for _, group := range groups {
			order = append(order, group.indices[round])
			if round+1 < len(group.indices) {
				remaining = append(remaining, group)
			}
		}
		groups = remaining
	}
	return order
}

// runCases flattens every subtask into case tasks. The shared pool also serves
// other submissions. The per-run cutoff only skips cases that have not started.
func runCases(ctx context.Context, request Request, runCase func(context.Context, int) judge.CaseResult) []judge.CaseResult {
	return runPreparedCases[struct{}](ctx, request, nil, func(ctx context.Context, index int, _ struct{}) judge.CaseResult {
		return runCase(ctx, index)
	})
}

// runPreparedCases decouples object/cache preparation from scheduler.Pool slots
// so cold MinIO transfers never occupy CPU/sandbox execution slots.
func runPreparedCases[P any](
	ctx context.Context,
	request Request,
	prepare func(context.Context, int) (P, func(), *judge.CaseResult),
	runCase func(context.Context, int, P) judge.CaseResult,
) []judge.CaseResult {
	job := request.Job
	cutoff := newCaseCutoff(job.Tests)
	results := make([]judge.CaseResult, len(job.Tests))
	workers := request.MaxConcurrent
	if workers <= 0 {
		workers = 1
	}
	if workers > len(job.Tests) {
		workers = len(job.Tests)
	}
	ready := make(chan int)
	started := make(chan int)
	type delivery struct {
		index  int
		result judge.CaseResult
	}
	deliveries := make(chan delivery, workers)
	var wg sync.WaitGroup
	participants := 1
	if job.ProblemType == judge.ProblemInteractive || job.ProblemType == judge.ProblemCommunication {
		participants = 2
	}
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for index := range ready {
				test := job.Tests[index]
				result := caseResult(job, index, test, judge.VerdictSystemError, 0)
				result.Message = "case execution cancelled"
				skip := func(ctx context.Context) bool {
					if ctx.Err() != nil {
						return true
					}
					reason := cutoff.skipReason(test.Group)
					if reason == "" {
						return false
					}
					result = caseResult(job, index, test, judge.VerdictSkipped, 0)
					result.Message = reason
					return true
				}
				if skip(ctx) {
					deliveries <- delivery{index, result}
					continue
				}
				var prepared P
				cleanup := func() {}
				if prepare != nil {
					var prepFail *judge.CaseResult
					prepared, cleanup, prepFail = prepare(ctx, index)
					if prepFail != nil {
						if ctx.Err() != nil {
							deliveries <- delivery{index, result}
							continue
						}
						started <- index
						cutoff.finish(test.Group, *prepFail)
						deliveries <- delivery{index, *prepFail}
						continue
					}
					if skip(ctx) {
						cleanup()
						deliveries <- delivery{index, result}
						continue
					}
				}
				execute := func(ctx context.Context) {
					if skip(ctx) {
						return
					}
					started <- index
					result = runCase(ctx, index, prepared)
					if ctx.Err() == nil {
						cutoff.finish(test.Group, result)
					}
				}
				if request.Pool != nil {
					if err := request.Pool.Do(ctx, participants, caseMemory(job, test), execute); err != nil {
						result.Message = "case execution failed"
						if errors.Is(err, scheduler.ErrMemoryBudget) {
							result.Message = err.Error()
						}
					}
				} else {
					func() {
						defer func() {
							if recover() != nil {
								result = caseResult(job, index, job.Tests[index], judge.VerdictSystemError, 0)
								result.Message = "case execution failed"
							}
						}()
						execute(ctx)
					}()
				}
				cleanup()
				deliveries <- delivery{index, result}
			}
		}()
	}
	order := caseOrder(job.Tests)
	cursor, completed := 0, 0
	cancelled := ctx.Done()
	for completed < len(results) {
		var send chan int
		next := 0
		if cursor < len(order) {
			send = ready
			next = order[cursor]
		}
		select {
		case send <- next:
			cursor++
		case index := <-started:
			request.report(judge.ProgressCaseStarted, index, nil)
		case item := <-deliveries:
			results[item.index] = item.result
			completed++
			request.report(judge.ProgressCaseFinished, item.index, &results[item.index])
		case <-cancelled:
			cancelled = nil
			for ; cursor < len(order); cursor++ {
				index := order[cursor]
				results[index] = caseResult(job, index, job.Tests[index], judge.VerdictSystemError, 0)
				results[index].Message = "case execution cancelled"
				request.report(judge.ProgressCaseFinished, index, &results[index])
				completed++
			}
		}
	}
	close(ready)
	wg.Wait()
	return results
}
