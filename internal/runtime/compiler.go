package runtime

import (
	"cmp"
	"context"

	"github.com/cyril/HsOJ_judger/internal/sandbox"
	"github.com/cyril/HsOJ_judger/internal/scheduler"
)

// Compilers always share the case pool's slot and memory limits. With no
// dedicated compile CPUs they must also share the case CPU leases.
type scheduledCompiler struct {
	runner    sandbox.Runner
	pool      *scheduler.Pool
	allocator *scheduler.CPUAllocator
}

func (s JudgeService) scheduledCompiler() scheduledCompiler {
	return scheduledCompiler{
		runner:    s.Compiler.Runner,
		pool:      s.Pool,
		allocator: cmp.Or(s.CompileAllocator, s.Allocator),
	}
}

func (r scheduledCompiler) Name() string { return r.runner.Name() }
func (r scheduledCompiler) Run(ctx context.Context, command sandbox.Command) sandbox.Result {
	var result sandbox.Result
	memory := command.Limits.MemoryBytes
	if memory == 0 {
		memory = 512 << 20
	}
	err := r.pool.Do(ctx, 1, memory, func(ctx context.Context) {
		if r.allocator != nil {
			lease, err := r.allocator.Lease(ctx)
			if err != nil {
				result = sandbox.Result{SandboxError: true, Err: err}
				return
			}
			defer lease.Release()
			command.CPU, command.HasCPU = lease.CPU, true
		}
		result = r.runner.Run(ctx, command)
	})
	if err != nil {
		return sandbox.Result{SandboxError: true, Err: err}
	}
	return result
}
