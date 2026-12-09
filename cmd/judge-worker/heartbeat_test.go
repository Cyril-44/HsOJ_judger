package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	judgeruntime "github.com/cyril/HsOJ_judger/internal/runtime"
)

func TestWorkerHeartbeatUsesEffectiveSettingsAndStableWireFields(t *testing.T) {
	started := time.Date(2026, 12, 7, 9, 8, 7, 0, time.FixedZone("offset", 2*60*60))
	record := newWorkerHeartbeat("worker-a", []int{2, 4}, 2, "isolate", judgeruntime.JudgeService{MaxMemoryBytes: 0}, started)
	if record.ID == "" || record.Hostname == "" || record.LogicalCPUCount != 2 && record.LogicalCPUCount < 1 {
		t.Fatalf("missing process or host identity: %+v", record)
	}
	if record.Concurrency != 2 || record.JobMemoryLimitBytes != judgeruntime.DefaultMaxMemoryBytes || record.Sandbox != "isolate" {
		t.Fatalf("unexpected effective settings: %+v", record)
	}
	if record.StartedAt != "2026-12-07T07:08:07Z" {
		t.Fatalf("startedAt=%q", record.StartedAt)
	}
	body, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"id", "hostname", "consumer", "cpus", "concurrency", "logicalCpuCount", "jobMemoryLimitBytes", "sandbox", "startedAt"} {
		if _, ok := fields[key]; !ok {
			t.Errorf("heartbeat is missing %q", key)
		}
	}
	for _, key := range []string{"ID", "Hostname", "Consumer", "CPUs", "Concurrency", "LogicalCPUCount", "JobMemoryLimitBytes", "Sandbox", "StartedAt"} {
		if _, ok := fields[key]; ok {
			t.Errorf("heartbeat contains non-camelCase field %q", key)
		}
	}
}

func TestWorkerIdentityIsStableAndHonorsConfiguredUUID(t *testing.T) {
	t.Setenv("JUDGE_WORKER_ID", "")
	first := workerIdentity()
	if first == "" || workerIdentity() != first {
		t.Fatalf("derived worker identity is not stable: %q", first)
	}
	t.Setenv("JUDGE_WORKER_ID", "11111111-2222-4333-8444-555555555555")
	if got := workerIdentity(); got != "11111111-2222-4333-8444-555555555555" {
		t.Fatalf("configured identity=%q", got)
	}
	t.Setenv("JUDGE_WORKER_ID", "not-a-uuid")
	if got := workerIdentity(); got != "" {
		t.Fatalf("invalid configured identity accepted: %q", got)
	}
}

func TestCgroupV2MemoryLimitUsesTightestFiniteAncestor(t *testing.T) {
	root := t.TempDir()
	write := func(path, value string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	proc := filepath.Join(root, "proc-cgroup")
	cgroup := filepath.Join(root, "cgroup")
	write(proc, "0::/system.slice/judge.service/worker.scope\n")
	write(filepath.Join(cgroup, "memory.max"), "max\n")
	write(filepath.Join(cgroup, "system.slice", "memory.max"), "805306368\n")
	write(filepath.Join(cgroup, "system.slice", "judge.service", "memory.max"), "max\n")
	write(filepath.Join(cgroup, "system.slice", "judge.service", "worker.scope", "memory.max"), "malformed\n")
	if got := cgroupV2MemoryLimit(proc, cgroup); got != 805306368 {
		t.Fatalf("effective cgroup memory limit=%d, want 805306368", got)
	}
	write(filepath.Join(cgroup, "system.slice", "memory.max"), "max\n")
	if got := cgroupV2MemoryLimit(proc, cgroup); got != 0 {
		t.Fatalf("unlimited/malformed cgroup limit=%d, want omitted (0)", got)
	}
}
