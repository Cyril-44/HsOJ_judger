package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"golang.org/x/sys/unix"
)

func TestTestlibResolvesTrustedDeploymentVersionLink(t *testing.T) {
	root := t.TempDir()
	version := filepath.Join(root, "release")
	if err := os.Mkdir(version, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(version, "testlib.h"), []byte("fixture testlib"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "current")
	if err := os.Symlink(version, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JUDGE_TESTLIB_DIR", link)
	dir, hash, err := prepareTestlib()
	if err != nil || dir != version || len(hash) != 64 {
		t.Fatalf("trusted version link was not resolved: dir=%q hash=%q err=%v", dir, hash, err)
	}
}

func TestLoadEnv(t *testing.T) {
	const loaded = "HSOJ_TEST_DOTENV_LOADED"
	const existing = "HSOJ_TEST_DOTENV_EXISTING"
	const empty = "HSOJ_TEST_DOTENV_EMPTY"
	t.Setenv(loaded, "")
	if err := os.Unsetenv(loaded); err != nil {
		t.Fatal(err)
	}
	t.Setenv(existing, "from-process")
	t.Setenv(empty, "")
	path := filepath.Join(t.TempDir(), ".env")
	data := "# configuration\n" + loaded + "='value with spaces # literal'\n" +
		existing + "=from-file\n" + empty + "=from-file\n"
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if err := loadEnv(path); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		loaded: "value with spaces # literal", existing: "from-process", empty: "",
	} {
		if got := os.Getenv(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}

func TestLoadEnvMissing(t *testing.T) {
	if err := loadEnv(filepath.Join(t.TempDir(), ".env")); err != nil {
		t.Fatal(err)
	}
}

func TestLoadEnvInvalid(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("HSOJ_TEST_DOTENV_INVALID='unterminated\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := loadEnv(path); err == nil {
		t.Fatal("expected an error for invalid dotenv syntax")
	}
}

func TestLoadEnvUnreadable(t *testing.T) {
	if err := loadEnv(t.TempDir()); err == nil {
		t.Fatal("expected an error when the dotenv path is a directory")
	}
}

func TestLoadEnvRejectsPublicOrSymlinkedSecrets(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, ".env")
	if err := os.WriteFile(path, []byte("FAKE_SECURITY_TEST_SECRET=value\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := loadEnv(path); err == nil {
		t.Fatal("world-readable dotenv accepted")
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "linked.env")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if err := loadEnv(link); err == nil {
		t.Fatal("symlinked dotenv accepted")
	}
}

func TestExplicitCPUSelectionAndParallelism(t *testing.T) {
	for _, raw := range []string{"x", "1,,2", "-1", "4-2", "1024", "1-1024", "1-2-3"} {
		if _, err := parseCPUs(raw); err == nil {
			t.Errorf("invalid CPU list accepted: %q", raw)
		}
	}
	cpus, err := parseCPUs("2,4-6,5")
	if err != nil || len(cpus) != 4 || cpus[0] != 2 || cpus[1] != 4 || cpus[3] != 6 {
		t.Fatalf("CPU ranges: %v %v", cpus, err)
	}
	for _, raw := range []string{"0", "-1", "5", "bad", ""} {
		if _, err := parseParallelism(raw, len(cpus)); err == nil {
			t.Errorf("invalid parallelism accepted: %q", raw)
		}
	}
	for _, raw := range []string{"1", "4"} {
		if _, err := parseParallelism(raw, len(cpus)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSeparateCaseCPUsPreserveWorkerAffinity(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	var original unix.CPUSet
	if err := unix.SchedGetaffinity(0, &original); err != nil {
		t.Fatal(err)
	}
	var cpus []int
	for i := 0; i < 1024; i++ {
		if original.IsSet(i) {
			cpus = append(cpus, i)
		}
	}
	if err := validateCPUs(cpus[:1], cpus[:1]); err == nil {
		t.Fatal("overlapping CPU sets accepted")
	}
	if len(cpus) < 2 {
		t.Skip("requires two allowed CPUs")
	}
	var background unix.CPUSet
	background.Set(cpus[0])
	if err := unix.SchedSetaffinity(0, &background); err != nil {
		t.Fatal(err)
	}
	defer unix.SchedSetaffinity(0, &original)
	if err := validateCPUs(cpus[1:2], nil); err == nil {
		t.Fatal("shared mode ignored worker affinity")
	}
	if err := validateCPUs(cpus[1:2], cpus[:1]); err != nil {
		t.Fatal(err)
	}
	var after unix.CPUSet
	if err := unix.SchedGetaffinity(0, &after); err != nil || after != background {
		t.Fatalf("worker affinity changed: %v, %v", after, err)
	}
}

func TestResourceLimits(t *testing.T) {
	t.Setenv("JUDGE_MAX_MEMORY_BYTES", "6442450944")
	t.Setenv("JUDGE_TOTAL_MEMORY_BUDGET_BYTES", "8589934592")
	t.Setenv("JUDGE_OBJECT_CACHE_MAX_BYTES", "4294967296")
	r, err := readResourceLimits()
	if err != nil || r.objectBytes != 4<<30 || r.totalMemory != 8<<30 || r.memoryBytes != 6<<30 {
		t.Fatalf("limits=%+v err=%v", r, err)
	}
	for _, bad := range []string{"", "0", "-5", "invalid", "4294967296", "9223372036854775808"} {
		t.Setenv("JUDGE_TOTAL_MEMORY_BUDGET_BYTES", bad)
		if _, err := readResourceLimits(); err == nil {
			t.Fatalf("accepted invalid memory budget %q", bad)
		}
	}
}
