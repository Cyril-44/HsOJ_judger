package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	judgeruntime "github.com/cyril/HsOJ_judger/internal/runtime"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

const (
	workerHeartbeatKey      = "oj:judge:workers"
	workerFreezeSetKey      = "oj:judge:frozen-workers"
	workerHeartbeatInterval = 10 * time.Second
	workerHeartbeatTimeout  = 2 * time.Second
	workerHeartbeatExpiry   = 2 * time.Minute
	workerHeartbeatMaxAge   = 45 * time.Second
)

type workerHeartbeat struct {
	ID                     string `json:"id"`
	Hostname               string `json:"hostname"`
	Consumer               string `json:"consumer"`
	CPUs                   []int  `json:"cpus"`
	Concurrency            int    `json:"concurrency"`
	LogicalCPUCount        int    `json:"logicalCpuCount"`
	CPUModel               string `json:"cpuModel,omitempty"`
	HostMemoryBytes        int64  `json:"hostMemoryBytes,omitempty"`
	WorkerMemoryLimitBytes int64  `json:"workerMemoryLimitBytes,omitempty"`
	JobMemoryLimitBytes    int64  `json:"jobMemoryLimitBytes"`
	Sandbox                string `json:"sandbox"`
	StartedAt              string `json:"startedAt"`
}

func newWorkerHeartbeat(consumer string, cpus []int, concurrency int, sandbox string, service judgeruntime.JudgeService, started time.Time) workerHeartbeat {
	memoryLimit := service.MaxMemoryBytes
	if memoryLimit <= 0 {
		memoryLimit = judgeruntime.DefaultMaxMemoryBytes
	}
	return workerHeartbeat{
		ID: workerIdentity(), Hostname: hostname(), Consumer: consumer,
		CPUs: append([]int(nil), cpus...), Concurrency: concurrency,
		LogicalCPUCount: runtime.NumCPU(), CPUModel: hostCPUModel(),
		HostMemoryBytes: hostMemoryBytes(), WorkerMemoryLimitBytes: cgroupV2MemoryLimit("/proc/self/cgroup", "/sys/fs/cgroup"),
		JobMemoryLimitBytes: memoryLimit,
		Sandbox:             sandbox, StartedAt: started.UTC().Format(time.RFC3339),
	}
}

// workerIdentity is stable across process restarts. An explicit UUID supports
// hosts whose machine identity is not stable (for example ephemeral VMs).
func workerIdentity() string {
	if configured := strings.TrimSpace(os.Getenv("JUDGE_WORKER_ID")); configured != "" {
		parsed, err := uuid.Parse(configured)
		if err != nil || parsed.String() != strings.ToLower(configured) {
			return "" // Invalid identity fails closed when the freeze lookup is wired.
		}
		return parsed.String()
	}
	for _, path := range []string{"/etc/machine-id", "/var/lib/dbus/machine-id"} {
		if value, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(value)) != "" {
			return uuid.NewSHA1(uuid.NameSpaceOID, []byte("hsoj-worker:"+strings.TrimSpace(string(value)))).String()
		}
	}
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("hsoj-worker:"+hostname())).String()
}

// runWorkerHeartbeat makes best-effort telemetry writes. The sorted-set score
// is the last heartbeat time; readers must filter scores older than 45 seconds.
func runWorkerHeartbeat(ctx context.Context, client *redis.Client, record workerHeartbeat, logger interface{ Error(string, ...any) }) {
	payload, err := json.Marshal(record)
	if err != nil {
		logger.Error("worker heartbeat unavailable")
		return
	}
	write := func() {
		now := time.Now()
		score := float64(now.UnixMilli())
		callCtx, cancel := context.WithTimeout(ctx, workerHeartbeatTimeout)
		defer cancel()
		pipe := client.Pipeline()
		pipe.ZAdd(callCtx, workerHeartbeatKey, redis.Z{Score: score, Member: payload})
		pipe.ZRemRangeByScore(callCtx, workerHeartbeatKey, "-inf", formatRedisScore(float64(now.Add(-workerHeartbeatMaxAge).UnixMilli())))
		pipe.Expire(callCtx, workerHeartbeatKey, workerHeartbeatExpiry)
		if _, err := pipe.Exec(callCtx); err != nil {
			logger.Error("worker heartbeat write failed")
		}
	}
	write()
	ticker := time.NewTicker(workerHeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			write()
		}
	}
}

func formatRedisScore(value float64) string {
	return strconv.FormatFloat(value, 'f', 0, 64)
}

func hostCPUModel() string {
	data, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		key, value, ok := strings.Cut(line, ":")
		if ok && (strings.TrimSpace(key) == "model name" || strings.TrimSpace(key) == "Hardware") {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func hostMemoryBytes() int64 {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "MemTotal:") {
			var kib int64
			if _, err := fmt.Sscanf(line, "MemTotal: %d kB", &kib); err == nil {
				return kib * 1024
			}
		}
	}
	return 0
}

// cgroupV2MemoryLimit returns the tightest finite memory.max on the current
// process's unified cgroup path and its ancestors. Zero means unavailable.
func cgroupV2MemoryLimit(procCgroupPath, cgroupRoot string) int64 {
	data, err := os.ReadFile(procCgroupPath)
	if err != nil {
		return 0
	}
	var groupPath string
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.SplitN(line, ":", 3)
		if len(fields) == 3 && fields[0] == "0" && fields[1] == "" {
			groupPath = fields[2]
			break
		}
	}
	if groupPath == "" || !filepath.IsAbs(groupPath) {
		return 0
	}
	root, err := filepath.Abs(cgroupRoot)
	if err != nil {
		return 0
	}
	current := filepath.Join(root, filepath.Clean(groupPath))
	rel, err := filepath.Rel(root, current)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return 0
	}
	minLimit := int64(0)
	for dir := current; ; dir = filepath.Dir(dir) {
		if limit, ok := readFiniteMemoryMax(filepath.Join(dir, "memory.max")); ok && (minLimit == 0 || limit < minLimit) {
			minLimit = limit
		}
		if dir == root {
			break
		}
		if filepath.Dir(dir) == dir {
			break
		}
	}
	return minLimit
}

func readFiniteMemoryMax(path string) (int64, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	value := strings.TrimSpace(string(data))
	if value == "" || value == "max" {
		return 0, false
	}
	limit, err := strconv.ParseInt(value, 10, 64)
	if err != nil || limit <= 0 {
		return 0, false
	}
	return limit, true
}
