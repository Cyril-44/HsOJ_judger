// Package executor contains pluggable judge executors. The runtime dispatches
// only through this registry, so adding a problem type never requires changing
// the Worker loop or another executor.
package executor

import (
	"context"
	"fmt"

	"github.com/cyril/HsOJ_judger/internal/checker"
	"github.com/cyril/HsOJ_judger/internal/compiler"
	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/object"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
	"github.com/cyril/HsOJ_judger/internal/scheduler"
)

type Request struct {
	Context       context.Context
	Job           judge.Job
	WorkRoot      string
	Loader        object.Registry
	Compiler      compiler.FileService
	Runner        sandbox.Runner
	GroupRunner   sandbox.GroupRunner
	Allocator     *scheduler.CPUAllocator
	MaxConcurrent int
}

type Executor interface {
	Kind() string
	Execute(ctx context.Context, request Request) judge.JobResult
}

type Registry struct {
	executors map[string]Executor
}

func NewRegistry() *Registry {
	return &Registry{executors: make(map[string]Executor)}
}

func DefaultRegistry() *Registry {
	r := NewRegistry()
	r.Register(TraditionalExecutor{})
	r.Register(OutputOnlyExecutor{})
	r.Register(InteractiveExecutor{})
	r.Register(CommunicationExecutor{})
	return r
}

func (r *Registry) Register(executor Executor) error {
	if executor == nil || executor.Kind() == "" {
		return fmt.Errorf("invalid executor")
	}
	if _, exists := r.executors[executor.Kind()]; exists {
		return fmt.Errorf("executor %q is already registered", executor.Kind())
	}
	r.executors[executor.Kind()] = executor
	return nil
}

func (r *Registry) Get(kind string) (Executor, error) {
	executor, ok := r.executors[kind]
	if !ok {
		return nil, fmt.Errorf("executor %q is not registered", kind)
	}
	return executor, nil
}

func (r *Registry) Kinds() []string {
	result := make([]string, 0, len(r.executors))
	for kind := range r.executors {
		result = append(result, kind)
	}
	return result
}

func checkerConfig(job judge.Job, test judge.TestCase) (checker.Config, error) {
	raw := job.Checker
	if len(test.Checker) > 0 {
		raw = test.Checker
	}
	return checker.Parse(raw)
}
