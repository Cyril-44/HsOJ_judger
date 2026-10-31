package executor

import (
	"strconv"
	"strings"

	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
)

// Language runtimes need a bounded number of native threads even for a
// sequential program. CPU and physical memory remain charged to the whole
// sandbox; none of these settings relax namespace or syscall isolation.
func contestantRuntime(language string, limits judge.Limits, args []string) ([]string, []string, sandbox.Limits) {
	processes := limits.ProcessCount()
	env := []string{"LANG=C.UTF-8"}
	switch language {
	case "java":
		processes = max(processes, 32)
	case "go":
		processes = max(processes, 16)
		env = append(env, "GOMAXPROCS=1", "GOMEMLIMIT="+strconv.FormatInt(limits.Memory()*3/4, 10))
	}
	args = append([]string(nil), args...)
	for i := range args {
		args[i] = strings.ReplaceAll(args[i], "{heap_mb}", strconv.FormatInt(max(int64(8), limits.Memory()/(2<<20)), 10))
	}
	return args, env, sandbox.Limits{
		Wall: limits.Wall(), CPU: limits.CPU(), MemoryBytes: limits.Memory(),
		OutputBytes: limits.Output(), Processes: processes,
	}
}
