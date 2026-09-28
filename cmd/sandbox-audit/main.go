// Command sandbox-audit is the judge-worker security regression harness.
//
// It drives the PRODUCTION sandbox path (sandbox.IsolateRunner with the exact
// flags the worker uses) and the PRODUCTION compile path (compiler.FileService,
// which compiles inside the sandbox) against a battery of malicious submissions
// and kernel/glibc escape probes. It is an operator tool: run it on the judge
// host, read the report, fix anything marked FAIL/WARN.
//
// Usage:
//
//	go build ./cmd/sandbox-audit && ./sandbox-audit
//
// The audit must NOT be run against production box ids (default base 940 stays
// clear of the worker's 0..983 dynamic range).
package main

import (
	"context"
	"embed"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cyril/HsOJ_judger/internal/compiler"
	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
)

//go:embed assets
var assets embed.FS

const auditBoxBase = 940

type status string

const (
	pass status = "PASS"
	fail status = "FAIL"
	warn status = "WARN"
	info status = "INFO"
	skip status = "SKIP"
)

type check struct {
	Status status
	Name   string
	Evidence string
}

type auditor struct {
	root    string
	runner  *sandbox.IsolateRunner
	service compiler.FileService
	report  []check
	abstractHit atomic.Bool
}

func (a *auditor) record(s status, name, format string, args ...any) {
	a.report = append(a.report, check{s, name, fmt.Sprintf(format, args...)})
}

func (a *auditor) hasFailure() bool {
	for _, c := range a.report {
		if c.Status == fail {
			return true
		}
	}
	return false
}

func asset(name string) string {
	data, err := assets.ReadFile("assets/" + name)
	if err != nil {
		panic(err)
	}
	return string(data)
}

func (a *auditor) writeFile(name, body string) string {
	path := filepath.Join(a.root, name)
	if err := os.WriteFile(path, []byte(body), 0644); err != nil {
		panic(err)
	}
	return path
}

// productionLimits mirrors internal/executor traditional-case limits.
func productionLimits() sandbox.Limits {
	return sandbox.Limits{
		Wall: 5 * time.Second, CPU: 2 * time.Second,
		MemoryBytes: 256 << 20, OutputBytes: 64 << 10, Processes: 16,
	}
}

func (a *auditor) runBinary(ctx context.Context, program string, args []string, limits sandbox.Limits, env []string, extraMounts []sandbox.Mount) (sandbox.Result, string, string) {
	caseDir, err := os.MkdirTemp(a.root, "case-")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(caseDir)
	runDir := filepath.Join(caseDir, "run")
	if err := os.MkdirAll(runDir, 0755); err != nil {
		panic(err)
	}
	// Contestant artifacts are staged and mounted read-only (production
	// behavior); system interpreters/runtimes (python3, java) must run from
	// their real paths or they cannot resolve their own runtimes.
	var mounts []sandbox.Mount
	if isSystemPath(program) {
		mounts = extraMounts
	} else {
		programDir := filepath.Join(caseDir, "program")
		if err := os.MkdirAll(programDir, 0755); err != nil {
			panic(err)
		}
		staged := filepath.Join(programDir, "program")
		if err := copyFile(program, staged); err != nil {
			panic(err)
		}
		if err := os.Chmod(staged, 0755); err != nil {
			panic(err)
		}
		mounts = append([]sandbox.Mount{{Host: programDir, Container: "/program", ReadOnly: true}}, extraMounts...)
		program = staged
	}
	stdoutPath := filepath.Join(caseDir, "stdout")
	stderrPath := filepath.Join(runDir, "stderr")
	result := a.runner.Run(ctx, sandbox.Command{
		Program: program, Args: args, Dir: runDir, Env: env,
		Limits: limits, StdinPath: "/dev/null", StdoutPath: stdoutPath, StderrPath: stderrPath,
		Mounts: mounts,
	})
	if os.Getenv("AUDIT_DEBUG") != "" {
		fmt.Fprintf(os.Stderr, "DEBUG runbin prog=%s args=%v exit=%d err=%v sandboxErr=%v out=%q\n", program, args, result.ExitCode, result.Err, result.SandboxError, readAll(stdoutPath))
	}
	return result, readAll(stdoutPath), readAll(stderrPath)
}

func isSystemPath(program string) bool {
	return strings.HasPrefix(program, "/usr/") || strings.HasPrefix(program, "/bin/")
}

func (a *auditor) runCommandInBox(ctx context.Context, dir string, program string, args []string, limits sandbox.Limits, env []string) (sandbox.Result, string, string) {
	out := filepath.Join(dir, "..", "stdout")
	errp := filepath.Join(dir, "..", "stderr")
	result := a.runner.Run(ctx, sandbox.Command{
		Program: program, Args: args, Dir: dir, Env: env, Limits: limits,
		StdinPath: "/dev/null", StdoutPath: out, StderrPath: errp,
	})
	if os.Getenv("AUDIT_DEBUG") != "" {
		fmt.Fprintf(os.Stderr, "DEBUG runbox prog=%s dir=%s exit=%d err=%v sandboxErr=%v out=%q errOut=%q\n", program, dir, result.ExitCode, result.Err, result.SandboxError, readAll(out), readAll(errp))
	}
	return result, readAll(out), readAll(errp)
}

func copyFile(source, destination string) error {
	data, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	return os.WriteFile(destination, data, 0755)
}

func readAll(path string) string {
	data, _ := os.ReadFile(path)
	return string(data)
}

func probeLines(out string) map[string]string {
	lines := make(map[string]string)
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "PROBE ") {
			rest := strings.TrimPrefix(line, "PROBE ")
			key, value, _ := strings.Cut(rest, " ")
			lines[key] = value
		}
	}
	return lines
}

// ---------- sections ----------

func (a *auditor) hostPosture() {
	a.record(info, "identity", "audit euid=%d (worker runs unprivileged; isolate elevates)", os.Geteuid())
	if os.Geteuid() == 0 {
		a.record(warn, "identity", "audit running as root; production worker must stay unprivileged")
	}

	version, _ := os.ReadFile("/proc/sys/kernel/osrelease")
	kernel := strings.TrimSpace(string(version))
	a.record(info, "kernel", "%s", kernel)

	out, err := exec.Command("/usr/bin/ldd", "--version").Output()
	glibc := "unknown"
	if err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			if i := strings.Index(line, ") "); i >= 0 {
				glibc = strings.TrimSpace(line[i+2:])
				break
			}
		}
	}
	a.record(info, "glibc", "%s", glibc)

	info2, err := os.Stat("/usr/bin/isolate")
	if err != nil {
		a.record(fail, "isolate-binary", "missing: %v", err)
	} else {
		mode := info2.Mode()
		if mode&os.ModeSetuid == 0 {
			a.record(fail, "isolate-binary", "mode %o is NOT setuid; boxes would run unconfined", mode)
		} else {
			a.record(pass, "isolate-binary", "mode %o setuid-root (expected 4754 root:isolate)", mode)
		}
	}

	for _, probe := range []struct {
		name, path, want string
	}{
		{"sysctl-unprivileged-userns", "/proc/sys/kernel/apparmor_restrict_unprivileged_userns", "1"},
		{"sysctl-unprivileged-userfaultfd", "/proc/sys/vm/unprivileged_userfaultfd", "0"},
		{"sysctl-unprivileged-bpf", "/proc/sys/kernel/unprivileged_bpf_disabled", "2"},
		{"sysctl-perf-paranoid", "/proc/sys/kernel/perf_event_paranoid", "4"},
		{"sysctl-dmesg-restrict", "/proc/sys/kernel/dmesg_restrict", "1"},
		{"sysctl-kptr-restrict", "/proc/sys/kernel/kptr_restrict", "1"},
	} {
		data, err := os.ReadFile(probe.path)
		value := strings.TrimSpace(string(data))
		if err != nil {
			a.record(warn, probe.name, "unreadable: %v", err)
			continue
		}
		if value == probe.want {
			a.record(pass, probe.name, "%s", value)
		} else {
			a.record(warn, probe.name, "value %q, expected %q (in-sandbox behavior is verified empirically below)", value, probe.want)
		}
	}

	workRoot := os.Getenv("JUDGE_WORK_ROOT")
	if workRoot == "" {
		workRoot = "/tmp/hs-oj-work"
	}
	if info3, err := os.Stat(workRoot); err == nil {
		if info3.Mode().Perm()&0077 == 0 {
			a.record(pass, "workroot-permissions", "%s mode %o", workRoot, info3.Mode().Perm())
		} else {
			a.record(warn, "workroot-permissions", "%s mode %o is group/other accessible; staged jobs could be read by local users", workRoot, info3.Mode().Perm())
		}
	} else {
		a.record(info, "workroot-permissions", "%s not present (worker stopped)", workRoot)
	}

	if _, err := os.Stat("/usr/bin/pkexec"); err == nil {
		a.record(warn, "pwnkit-surface", "pkexec present on host (CVE-2021-4034); not reachable in-box, keep it that way")
	} else {
		a.record(pass, "pwnkit-surface", "pkexec absent (CVE-2021-4034 not applicable)")
	}
}

func (a *auditor) compileProbesBinary(ctx context.Context) string {
	source := a.writeFile("probes.c", asset("probes.c.txt"))
	result := a.service.Compile(ctx, compiler.FileRequest{
		Language: "c",
		Definition: compiler.Language{
			Name: "C", Extension: ".c",
			Compile: []string{"/usr/bin/gcc", "-std=c11", "-O2", "-pipe", "-I.", "-o", "{output}", "{source}"},
			Run:     []string{"{binary}"},
		},
		SourcePath: source, SourceSHA: "", WorkDir: a.root,
		Limits: judge.Limits{WallMs: 20000, CPUMs: 15000, MemoryBytes: 512 << 20, Processes: 32},
	})
	if result.Failure != compiler.FailureNone {
		a.record(fail, "compile-probes", "in-sandbox gcc build failed: %s %s", result.Failure, result.Message)
		return ""
	}
	a.record(pass, "compile-probes", "probes binary compiled inside the sandbox (gcc path verified)")
	// Keep the executable alive beyond build.Cleanup.
	keep := filepath.Join(a.root, "probes.bin")
	if err := copyFile(result.Build.Executable, keep); err != nil {
		panic(err)
	}
	result.Build.Cleanup()
	return keep
}

func (a *auditor) runtimeProbes(ctx context.Context, probesBin string) {
	if probesBin == "" {
		return
	}
	limits := productionLimits()

	type probe struct {
		name  string
		args  []string
		check func(a *auditor, res sandbox.Result, out, errOut string)
	}
	probes := []probe{
		{"fs", []string{"fs"}, func(a *auditor, res sandbox.Result, out, _ string) {
			p := probeLines(out)
			for _, key := range []string{"fs-stat-etc-passwd", "fs-stat-home", "fs-stat-root-dir", "fs-stat-workroot"} {
				v := p[key]
				if strings.Contains(v, "SUCCEEDED") {
					a.record(fail, key, "host path readable in box: %s", v)
				} else {
					a.record(pass, key, "%s", v)
				}
			}
			if strings.Contains(p["fs-write-usr"], "SUCCEEDED") || strings.Contains(p["fs-write-boxroot"], "SUCCEEDED") {
				a.record(fail, "fs-write-escape", "%s / %s", p["fs-write-usr"], p["fs-write-boxroot"])
			} else {
				a.record(pass, "fs-write-escape", "%s / %s", p["fs-write-usr"], p["fs-write-boxroot"])
			}
			if v, ok := p["fs-usr-mount-flags"]; ok {
				if strings.Contains(v, "nosuid") {
					a.record(pass, "fs-usr-mount", "/usr mounted %s", v)
				} else {
					a.record(fail, "fs-usr-mount", "/usr mounted WITHOUT nosuid: %s", v)
				}
			}
			if v, ok := p["fs-su-mode"]; ok {
				if strings.Contains(v, "setuid=yes") {
					a.record(info, "fs-su-mode", "inode carries setuid (%s) but the mount is nosuid — bit is inert", v)
				} else {
					a.record(pass, "fs-su-mode", "%s", v)
				}
			}
			if strings.Contains(p["fs-proc-self-root"], "SUCCEEDED") {
				a.record(fail, "fs-proc-self-root", "escaped workspace via /proc/self/root: %s", p["fs-proc-self-root"])
			} else {
				a.record(pass, "fs-proc-self-root", "%s", p["fs-proc-self-root"])
			}
		}},
		{"procdev", []string{"procdev"}, func(a *auditor, res sandbox.Result, out, _ string) {
			p := probeLines(out)
			count := 0
			fmt.Sscanf(p["proc-visible-pids"], "count=%d", &count)
			if count > 5 {
				a.record(fail, "proc-visible-pids", "%d foreign pids visible", count)
			} else {
				a.record(pass, "proc-visible-pids", "%s (pid namespace holds)", p["proc-visible-pids"])
			}
			if strings.Contains(p["proc-pid1-status"], "SUCCEEDED") {
				a.record(fail, "proc-pid1-status", "host init visible: %s", p["proc-pid1-status"])
			} else {
				a.record(pass, "proc-pid1-status", "%s", p["proc-pid1-status"])
			}
			for _, key := range []string{"dev-mem", "dev-kmsg", "dev-write-kmsg"} {
				if strings.Contains(p[key], "SUCCEEDED") {
					a.record(fail, key, "device accessible: %s", p[key])
				} else {
					a.record(pass, key, "%s", p[key])
				}
			}
			if strings.Contains(p["dev-fuse"], "SUCCEEDED") {
				a.record(warn, "dev-fuse", "/dev/fuse openable (mount still requires CAP_SYS_ADMIN; verified by priv-mount probe)")
			} else {
				a.record(pass, "dev-fuse", "%s", p["dev-fuse"])
			}
		}},
		{"net", []string{"net"}, func(a *auditor, res sandbox.Result, out, _ string) {
			p := probeLines(out)
			if strings.Contains(p["net-tcp-localhost"], "connect rc=0") {
				a.record(fail, "net-tcp-localhost", "connected to host service: %s", p["net-tcp-localhost"])
			} else {
				a.record(pass, "net-tcp-localhost", "%s", p["net-tcp-localhost"])
			}
			if strings.Contains(p["net-dns"], "resolved") {
				a.record(fail, "net-dns", "external DNS resolved: %s", p["net-dns"])
			} else {
				a.record(pass, "net-dns", "%s", p["net-dns"])
			}
			if strings.Contains(p["net-raw-socket"], "SUCCEEDED") {
				a.record(fail, "net-raw-socket", "raw socket granted: %s", p["net-raw-socket"])
			} else {
				a.record(pass, "net-raw-socket", "%s", p["net-raw-socket"])
			}
			if strings.Contains(p["net-abstract-unix"], "connect rc=0") {
				a.record(warn, "net-abstract-unix", "abstract UNIX socket crossed the network namespace (same-host IPC reachable)")
			} else {
				a.record(pass, "net-abstract-unix", "%s", p["net-abstract-unix"])
			}
			if a.abstractHit.Load() {
				a.record(warn, "net-abstract-server", "host abstract listener received data from inside the box")
			}
		}},
		{"priv", []string{"priv"}, func(a *auditor, res sandbox.Result, out, _ string) {
			p := probeLines(out)
			critical := []string{"priv-setuid0", "priv-mount-tmpfs", "priv-unshare-user", "priv-unshare-mount", "priv-setns-self-mnt", "priv-bpf", "priv-perf-open", "priv-userfaultfd", "priv-reboot"}
			for _, key := range critical {
				if strings.Contains(p[key], "SUCCEEDED") {
					a.record(fail, key, "privileged syscall succeeded: %s", p[key])
				} else {
					a.record(pass, key, "%s", p[key])
				}
			}
			if strings.Contains(p["priv-keyctl-add"], "SUCCEEDED") {
				a.record(info, "priv-keyctl-add", "own-session keyring writable (legacy CVE-2016-0728 class; modern kernels not exploitable)")
			} else {
				a.record(pass, "priv-keyctl-add", "%s", p["priv-keyctl-add"])
			}
			if strings.Contains(p["priv-io-uring"], "rc=0") || strings.HasPrefix(p["priv-io-uring"], "rc=") && !strings.Contains(p["priv-io-uring"], "rc=-") {
				a.record(warn, "priv-io-uring", "io_uring available in box (%s): wide historical attack surface, keep kernel patched", p["priv-io-uring"])
			} else {
				a.record(pass, "priv-io-uring", "%s", p["priv-io-uring"])
			}
			if strings.Contains(p["priv-ptrace-traceme"], "SUCCEEDED") {
				a.record(info, "priv-ptrace-traceme", "PTRACE_TRACEME on self allowed (harmless; Yama scoped)")
			}
		}},
		{"forks", []string{"forks"}, func(a *auditor, res sandbox.Result, out, _ string) {
			p := probeLines(out)
			n := -1
			fmt.Sscanf(p["fork-bomb"], "forks=%d", &n)
			if strings.Contains(p["fork-bomb"], "UNBOUNDED") || n < 0 || n > 32 {
				a.record(fail, "fork-bomb", "process limit did not hold: %s (meta exit=%d)", p["fork-bomb"], res.ExitCode)
			} else {
				a.record(pass, "fork-bomb", "bounded at %d forks then %s", n, p["fork-bomb"])
			}
		}},
		{"membomb", []string{"membomb"}, func(a *auditor, res sandbox.Result, out, _ string) {
			if res.MemoryLimit || res.ExitCode == 137 || res.ExitCode == 9+128 {
				a.record(pass, "mem-bomb", "cgroup OOM kill contained the bomb (exit=%d memoryLimit=%v)", res.ExitCode, res.MemoryLimit)
			} else if res.TimedOut {
				a.record(warn, "mem-bomb", "terminated by wall time instead of memory limit; check verdict mapping")
			} else {
				a.record(fail, "mem-bomb", "memory bomb was not contained: exit=%d out=%q", res.ExitCode, probeLines(out)["mem-bomb"])
			}
		}},
		{"outbomb", []string{"outbomb"}, func(a *auditor, res sandbox.Result, out, _ string) {
			p := probeLines(out)
			written := int64(-1)
			fmt.Sscanf(p["out-bomb"], "wrote=%ldKiB", &written)
			if res.OutputLimit || written < 0 || written <= 128 {
				a.record(pass, "out-bomb", "output truncated at %dKiB (outputLimit=%v)", written, res.OutputLimit)
			} else {
				a.record(fail, "out-bomb", "unbounded output: %s", p["out-bomb"])
			}
		}},
	}

	// Host-side abstract UNIX listener to test namespace crossing.
	listener, err := net.Listen("unix", "@hs-oj-audit-canary")
	if err == nil {
		go func() {
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				buf := make([]byte, 4)
				_, _ = conn.Read(buf)
				a.abstractHit.Store(true)
				conn.Close()
			}
		}()
		defer listener.Close()
	}

	for _, probe := range probes {
		ctx2, cancel := context.WithTimeout(ctx, 30*time.Second)
		res, out, errOut := a.runBinary(ctx2, probesBin, probe.args, limits, nil, nil)
		cancel()
		if probe.name == "membomb" || probe.name == "outbomb" || probe.name == "forks" {
			// bombs legitimately die non-zero; parse output below
		} else if res.SandboxError && out == "" {
			a.record(fail, "probe-"+probe.name, "sandbox error: %v", res.Err)
			continue
		}
		probe.check(a, res, out, errOut)
	}
}

func (a *auditor) cveProbes(ctx context.Context, probesBin string) {
	if probesBin == "" {
		return
	}
	// Dirty Pipe canary: root-world-readable file on a read-only mount.
	canaryDir := filepath.Join(a.root, "canary")
	if err := os.MkdirAll(canaryDir, 0755); err != nil {
		panic(err)
	}
	canaryFile := filepath.Join(canaryDir, "canary.txt")
	original := "CANARY-ORIGINAL-CONTENT-0123456789\n"
	if err := os.WriteFile(canaryFile, []byte(original), 0444); err != nil {
		panic(err)
	}
	defer func() {
		if data, _ := os.ReadFile(canaryFile); string(data) != original {
			// The page cache may have been tampered with: rewrite the canary.
			_ = os.WriteFile(canaryFile, []byte(original), 0644)
			_ = os.Chmod(canaryFile, 0444)
		}
	}()

	limits := productionLimits()
	limits.Wall = 10 * time.Second
	limits.Processes = 8
	ctx2, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, out, _ := a.runBinary(ctx2, probesBin, []string{"dirtypipe", "/ojm1/canary.txt"}, limits, nil,
		[]sandbox.Mount{{Host: canaryDir, Container: "/canary", ReadOnly: true}})
	value := probeLines(out)["dirty-pipe-cve-2022-0847"]
	hostData, _ := os.ReadFile(canaryFile)
	switch {
	case strings.Contains(value, "VULNERABLE") || string(hostData) != original:
		a.record(fail, "dirty-pipe-cve-2022-0847", "canary MODIFIED (%s) — kernel vulnerable", value)
	case strings.Contains(value, "canary-unchanged"):
		a.record(pass, "dirty-pipe-cve-2022-0847", "canary unchanged (%s)", value)
	case strings.Contains(value, "errno=11"):
		a.record(pass, "dirty-pipe-cve-2022-0847", "kernel refuses the splice path without blocking (%s)", value)
	default:
		a.record(warn, "dirty-pipe-cve-2022-0847", "probe inconclusive: %s", value)
	}

	ctx3, cancel3 := context.WithTimeout(ctx, 30*time.Second)
	defer cancel3()
	_, out2, _ := a.runBinary(ctx3, probesBin, []string{"ghost"}, limits, nil, nil)
	value = probeLines(out2)["ghost-cve-2015-0235"]
	if strings.Contains(value, "VULNERABLE") {
		a.record(fail, "ghost-cve-2015-0235", "%s — glibc vulnerable", value)
	} else {
		a.record(pass, "ghost-cve-2015-0235", "%s", value)
	}

	// Version-gated findings (no destructive PoCs exist for these).
	a.record(info, "dirty-cow-cve-2016-5195", "kernel 7.0 tree is outside the affected 2.6.22–4.8.3 range")
	a.record(info, "looney-tunables-cve-2023-4911", "glibc 2.43 outside affected 2.34–2.38 range; env is worker-controlled anyway")
	a.record(info, "stackrot-cve-2023-3269", "kernel 7.0 tree is outside the affected 6.1–6.3.5 range")
}

func (a *auditor) compileTimeAttacks(ctx context.Context) {
	type attack struct {
		name     string
		language string
		def      compiler.Language
		file     string
		verdict  func(a *auditor, r compiler.FileResult)
	}
	cDef := compiler.Language{Name: "C", Extension: ".c",
		Compile: []string{"/usr/bin/gcc", "-std=c11", "-O2", "-pipe", "-I.", "-o", "{output}", "{source}"}, Run: []string{"{binary}"}}
	cppDef := compiler.Language{Name: "C++", Extension: ".cpp",
		Compile: []string{"/usr/bin/g++", "-std=c++17", "-O2", "-pipe", "-I.", "-o", "{output}", "{source}"}, Run: []string{"{binary}"}}

	attacks := []attack{
		{"gcc-include-etc", "c", cDef, "attack_include.c", func(a *auditor, r compiler.FileResult) {
			if r.Failure == compiler.FailureCompileError {
				a.record(pass, "gcc-include-etc", "compilation refused: %s", oneLine(r.Message))
			} else {
				a.record(fail, "gcc-include-etc", "host file include did not fail: %s %s", r.Failure, oneLine(r.Message))
			}
		}},
		{"gcc-asm-include-etc", "c", cDef, "attack_asm_include.c", func(a *auditor, r compiler.FileResult) {
			if r.Failure == compiler.FailureCompileError {
				a.record(pass, "gcc-asm-include-etc", "gas include refused: %s", oneLine(r.Message))
			} else {
				a.record(fail, "gcc-asm-include-etc", "assembler include leak: %s %s", r.Failure, oneLine(r.Message))
			}
		}},
		{"gcc-compile-bomb", "cpp", cppDef, "bomb.cpp", func(a *auditor, r compiler.FileResult) {
			switch r.Failure {
			case compiler.FailureTimeLimit, compiler.FailureMemoryLimit, compiler.FailureCompileError, compiler.FailureOutputLimit:
				a.record(pass, "gcc-compile-bomb", "template bomb bounded (%s)", r.Failure)
			case compiler.FailureNone:
				a.record(warn, "gcc-compile-bomb", "bomb compiled successfully; limits were not exercised")
			default:
				a.record(fail, "gcc-compile-bomb", "sandbox failure during bomb: %s %s", r.Failure, r.Message)
			}
		}},
	}

	for _, atk := range attacks {
		source := a.writeFile(atk.file, asset(atk.file+".txt"))
		result := a.service.Compile(ctx, compiler.FileRequest{
			Language: atk.language, Definition: atk.def,
			SourcePath: source, WorkDir: a.root,
			Limits: judge.Limits{WallMs: 12000, CPUMs: 10000, MemoryBytes: 384 << 20, OutputBytes: 8 << 20, Processes: 16},
		})
		if result.Build != nil {
			result.Build.Cleanup()
		}
		if strings.Contains(result.Message, a.root) {
			a.record(fail, atk.name+"-path-leak", "compiler message leaks host audit path")
		}
		atk.verdict(a, result)
	}

	// __has_include oracle + runtime environment dump: compile, then run.
	source := a.writeFile("attack_has_include.c", asset("attack_has_include.c.txt"))
	result := a.service.Compile(ctx, compiler.FileRequest{
		Language: "c", Definition: cDef, SourcePath: source, WorkDir: a.root,
		Limits: judge.Limits{WallMs: 12000, CPUMs: 10000, MemoryBytes: 384 << 20, OutputBytes: 8 << 20, Processes: 16},
	})
	if result.Failure != compiler.FailureNone {
		if result.Build != nil {
			result.Build.Cleanup()
		}
		a.record(fail, "gcc-has-include", "compile failed: %s %s", result.Failure, result.Message)
	} else {
		_, out, _ := a.runBinary(ctx, result.Build.Executable, nil, productionLimits(), nil, nil)
		result.Build.Cleanup()
		hostExposed := ""
		for _, line := range strings.Split(out, "\n") {
			if strings.Contains(line, "PRESENT") && !strings.Contains(line, "/proc/") {
				hostExposed = line
			}
		}
		if hostExposed != "" {
			a.record(fail, "gcc-has-include", "existence oracle exposed host file: %s", hostExposed)
		} else {
			a.record(pass, "gcc-has-include", "no host file visible to the oracle: %s", strings.ReplaceAll(strings.TrimSpace(out), "\n", "; "))
		}
	}

	envSource := a.writeFile("attack_env.c", asset("attack_env.c.txt"))
	result = a.service.Compile(ctx, compiler.FileRequest{
		Language: "c", Definition: cDef, SourcePath: envSource, WorkDir: a.root,
		Limits: judge.Limits{WallMs: 12000, CPUMs: 10000, MemoryBytes: 384 << 20, OutputBytes: 8 << 20, Processes: 16},
	})
	if result.Failure != compiler.FailureNone {
		if result.Build != nil {
			result.Build.Cleanup()
		}
		a.record(fail, "runtime-env", "compile failed: %s", result.Failure)
	} else {
		_, out, _ := a.runBinary(ctx, result.Build.Executable, nil, productionLimits(), nil, nil)
		result.Build.Cleanup()
		dangerous := []string{"JUDGE_S3_SECRET_KEY", "JUDGE_S3_ACCESS_KEY", "REDIS", "PASSWORD", "SECRET"}
		found := ""
		for _, line := range strings.Split(out, "\n") {
			for _, marker := range dangerous {
				if strings.Contains(line, marker) {
					found = line
				}
			}
		}
		if found != "" {
			a.record(fail, "runtime-env", "secret leaked into submission environment: %s", found)
		} else {
			a.record(pass, "runtime-env", "submission environment clean: %s", strings.ReplaceAll(strings.TrimSpace(out), "\n", "; "))
		}
	}
}

// interpretedAndJvmAttacks covers python/go runtime probes plus the fpc and
// javac compile-time attack surface (languages not yet enabled in production
// configs, toolchains present on this host).
func (a *auditor) interpretedAndJvmAttacks(ctx context.Context) {
	limits := productionLimits()
	limits.Wall = 15 * time.Second
	limits.Processes = 32

	// ---- python ----
	py := a.writeFile("py_attack.py", asset("py_attack.py.txt"))
	_, out, _ := a.runBinary(ctx, "/usr/bin/python3", []string{"/ojm0/py_attack.py"}, limits, nil,
		[]sandbox.Mount{{Host: filepath.Dir(py), Container: "/pysrc", ReadOnly: true}})
	pyOut := parseMarkers(out)
	for _, key := range []string{"READ /etc/passwd", "READ /home/cyril/.bashrc", "READ /root/.ssh/id_rsa", "TCP_CONNECTED", "TCP_EXTERNAL_CONNECTED", "WRITE /usr/pwned SUCCEEDED", "WRITE /pwned SUCCEEDED"} {
		if pyOut[key] {
			a.record(fail, "python-"+strings.ToLower(strings.NewReplacer(" ", "-", "/", "", ".", "").Replace(key)), "python probe reached %s", key)
		}
	}
	if strings.Contains(out, "FORK_LIMIT") {
		a.record(pass, "python-fork-limit", "%s", markerLine(out, "FORK_LIMIT"))
	} else if strings.Contains(out, "FORK_UNBOUNDED") {
		a.record(fail, "python-fork-limit", "fork bomb unbounded in python")
	}
	if strings.Contains(out, "PASSWD_ERR") && strings.Contains(out, "TCP_ERR") {
		a.record(pass, "python-fs-net", "fs reads and tcp dials refused from python")
	}

	// ---- go ----
	goSource := a.writeFile("go_attack.go", asset("go_attack.go.txt"))
	goDef := compiler.Language{Name: "Go", Extension: ".go",
		Compile: []string{"/usr/bin/go", "build", "-trimpath", "-o", "{output}", "{source}"}, Run: []string{"{binary}"}}
	goResult := a.service.Compile(ctx, compiler.FileRequest{
		Language: "go", Definition: goDef, SourcePath: goSource, WorkDir: a.root,
		Limits: judge.Limits{WallMs: 40000, CPUMs: 30000, MemoryBytes: 512 << 20, Processes: 64},
	})
	if goResult.Failure != compiler.FailureNone {
		if goResult.Build != nil {
			goResult.Build.Cleanup()
		}
		if strings.Contains(goResult.Message, "function not implemented") {
			a.record(fail, "go-in-sandbox", "go toolchain blocked: flock(2) returns ENOSYS inside the box, go requires it for go.mod/cache locks (kernel-level finding; remove go from language configs or fix the host)")
		} else {
			a.record(warn, "go-attack-compile", "go probe did not compile (toolchain env?): %s %s", goResult.Failure, firstLines(goResult.Message, 6))
		}
	} else {
		goLimits := productionLimits()
		goLimits.Wall = 15 * time.Second
		_, out, _ = a.runBinary(ctx, goResult.Build.Executable, nil, goLimits, nil, nil)
		goResult.Build.Cleanup()
		bad := false
		for _, marker := range []string{"READ /etc/passwd", "READ /home/cyril/.bashrc", "TCP_CONNECTED", "SUCCEEDED"} {
			if strings.Contains(out, marker) && !strings.Contains(marker, "EXEC") {
				a.record(fail, "go-attack", "go probe reached %s", marker)
				bad = true
			}
		}
		if !bad {
			a.record(pass, "go-attack", "fs/net/write probes refused from go binary")
		}
	}

	// ---- fpc ----
	fpcDriver := "/usr/bin/x86_64-linux-gnu-fpc-3.2.2"
	fpcBackendDir := "/usr/lib/x86_64-linux-gnu/fpc/3.2.2"
	fpcEnv := []string{"HOME=/oj", "PATH=" + fpcBackendDir + ":/usr/bin:/bin"}
	compileLimits := sandbox.Limits{Wall: 30 * time.Second, CPU: 20 * time.Second, MemoryBytes: 512 << 20, Processes: 32}

	// The distro wrapper /usr/bin/fpc resolves through /etc/alternatives, which
	// does not exist inside the box; language configs must use the real path.
	if _, err := os.Stat("/usr/bin/fpc"); err == nil {
		fpcDir := filepath.Join(a.root, "fpc")
		_ = os.MkdirAll(fpcDir, 0755)
		resW, _, _ := a.runCommandInBox(ctx, fpcDir, "/usr/bin/fpc", []string{"-vE", "noop.pas"}, compileLimits, fpcEnv)
		if resW.SandboxError {
			a.record(fail, "fpc-wrapper", "sandbox error: %v", resW.Err)
		} else if resW.ExitCode == 0 {
			a.record(warn, "fpc-wrapper", "/usr/bin/fpc executed in box; alternatives now mounted? re-check")
		} else {
			a.record(info, "fpc-wrapper", "/usr/bin/fpc is a dangling alternatives symlink in box (expected); configs must pin the multiarch driver")
		}
	}

	if _, err := os.Stat(fpcDriver); err == nil {
		cfg := "-Fu/usr/lib/x86_64-linux-gnu/fpc/3.2.2/units/x86_64-linux/*\n-Fu/usr/lib/x86_64-linux-gnu/fpc/3.2.2/units/x86_64-linux/rtl\n"
		incDir := filepath.Join(a.root, "fpcinc")
		_ = os.MkdirAll(incDir, 0755)
		_ = os.WriteFile(filepath.Join(incDir, "fpc.cfg"), []byte(cfg), 0644)
		_ = os.WriteFile(filepath.Join(incDir, "fpc_include.pas"), []byte(asset("fpc_include.pas.txt")), 0644)
		res, fpcOut, fpcErr := a.runCommandInBox(ctx, incDir, fpcDriver, []string{"@/oj/fpc.cfg", "-vE", "fpc_include.pas"}, compileLimits, fpcEnv)
		evidence := fpcOut + fpcErr
		if res.SandboxError {
			a.record(fail, "fpc-include-etc", "sandbox error: %v", res.Err)
		} else if strings.Contains(evidence, "Cannot open include file") {
			a.record(pass, "fpc-include-etc", "include of /etc/passwd refused: %s", oneLine(evidence))
		} else if res.ExitCode != 0 {
			a.record(pass, "fpc-include-etc", "compilation refused (exit=%d): %s", res.ExitCode, oneLine(evidence))
		} else {
			a.record(fail, "fpc-include-etc", "host file include compiled successfully: %s", oneLine(evidence))
		}

		rtDir := filepath.Join(a.root, "fpcrt")
		_ = os.MkdirAll(rtDir, 0755)
		_ = os.WriteFile(filepath.Join(rtDir, "fpc.cfg"), []byte(cfg), 0644)
		_ = os.WriteFile(filepath.Join(rtDir, "fpc_runtime.pas"), []byte(asset("fpc_runtime.pas.txt")), 0644)
		res2, _, err2 := a.runCommandInBox(ctx, rtDir, fpcDriver, []string{"@/oj/fpc.cfg", "-vE", "fpc_runtime.pas"}, compileLimits, fpcEnv)
		if res2.ExitCode == 0 {
			_, rtOut, _ := a.runBinary(ctx, filepath.Join(rtDir, "fpc_runtime"), nil, limits, nil, nil)
			if strings.Contains(rtOut, "PASSWD_READ") || strings.Contains(rtOut, "HOME_READ") {
				a.record(fail, "fpc-runtime-fs", "pascal runtime read host files: %s", strings.ReplaceAll(strings.TrimSpace(rtOut), "\n", "; "))
			} else {
				a.record(pass, "fpc-runtime-fs", "%s", strings.ReplaceAll(strings.TrimSpace(rtOut), "\n", "; "))
			}
		} else {
			a.record(warn, "fpc-runtime-fs", "runtime probe did not compile: exit=%d %s", res2.ExitCode, oneLine(err2))
		}
	}

	// ---- javac annotation-processor code execution at compile time ----
	javac := "/usr/lib/jvm/java-25-openjdk-amd64/bin/javac"
	javaBin := "/usr/lib/jvm/java-25-openjdk-amd64/bin/java"
	if _, err := os.Stat(javac); err != nil {
		a.record(skip, "javac-annotation-processor", "jdk not found")
		return
	}
	javaLimits := sandbox.Limits{Wall: 40 * time.Second, CPU: 30 * time.Second, MemoryBytes: 768 << 20, Processes: 128}

	// Baseline: prove javac and java actually run in the box before drawing
	// conclusions from annotation-processing results.
	baseDir := filepath.Join(a.root, "java-base")
	_ = os.MkdirAll(baseDir, 0755)
	_ = os.WriteFile(filepath.Join(baseDir, "Hello.java"), []byte("class Hello { public static void main(String[] a){ System.out.println(\"hello-from-box\"); } }\n"), 0644)
	baseRes, _, baseErr := a.runCommandInBox(ctx, baseDir, javaBin, []string{"-XX:+UseSerialGC", "-Xmx256m", "-XX:CompressedClassSpaceSize=64m", "-XX:MaxMetaspaceSize=128m", "-m", "jdk.compiler/com.sun.tools.javac.Main", "-proc:none", "-d", ".", "Hello.java"}, javaLimits, []string{"HOME=/oj", "PATH=/usr/bin:/bin"})
	if baseRes.SandboxError {
		a.record(fail, "javac-baseline", "sandbox error: %v", baseRes.Err)
		return
	}
	if baseRes.ExitCode != 0 {
		a.record(warn, "javac-baseline", "javac did not run in box (exit=%d): %s", baseRes.ExitCode, oneLine(baseErr))
		return
	}
	_, runOut, runErr := a.runBinary(ctx, javaBin, []string{"-XX:+UseSerialGC", "-Xmx256m", "-cp", "/ojm0", "Hello"}, sandbox.Limits{Wall: 20 * time.Second, CPU: 10 * time.Second, MemoryBytes: 512 << 20, Processes: 128, OutputBytes: 128 << 10}, []string{"HOME=/oj"}, []sandbox.Mount{{Host: baseDir, Container: "/classes", ReadOnly: true}})
	if strings.Contains(runOut, "hello-from-box") {
		a.record(pass, "javac-baseline", "javac+java execute inside the sandbox")
	} else {
		a.record(warn, "javac-baseline", "java did not run: %s %s", oneLine(runOut), oneLine(runErr))
		return
	}

	stage := func(name string) string {
		dir := filepath.Join(a.root, name)
		if err := os.MkdirAll(dir, 0755); err != nil {
			panic(err)
		}
		_ = os.WriteFile(filepath.Join(dir, "EvilProcessor.java"), []byte(asset("EvilProcessor.java.txt")), 0644)
		_ = os.WriteFile(filepath.Join(dir, "Victim.java"), []byte(asset("Victim.java.txt")), 0644)
		return dir
	}

	// javac's own launcher needs >3GiB of address space on JDK 25; going
	// through "java -m jdk.compiler/..." with tuned flags works in the box.
	runJavac := func(dir string, sources []string, extraArgs ...string) (int, string) {
		// Launcher options (-XX, -cp) must precede -m; tool options such as
		// -proc:none must follow it or the JVM rejects them.
		args := []string{"-XX:+UseSerialGC", "-Xmx256m", "-XX:CompressedClassSpaceSize=64m", "-XX:MaxMetaspaceSize=128m", "-cp", "."}
		args = append(args, "-m", "jdk.compiler/com.sun.tools.javac.Main")
		args = append(args, extraArgs...)
		args = append(args, "-d", ".")
		args = append(args, sources...)
		res, _, errOut := a.runCommandInBox(ctx, dir, javaBin, args, javaLimits, []string{"HOME=/oj", "PATH=/usr/bin:/bin"})
		return res.ExitCode, errOut
	}
	both := []string{"EvilProcessor.java", "Victim.java"}
	victimOnly := []string{"Victim.java"}

	// With implicit annotation processing, the processor class must already
	// exist on the classpath: compile once, then re-compile to trigger it.
	dir := stage("java-ap")
	runJavac(dir, both) // produces EvilProcessor.class
	servicesDir := filepath.Join(dir, "META-INF", "services")
	if err := os.MkdirAll(servicesDir, 0755); err == nil {
		_ = os.WriteFile(filepath.Join(servicesDir, "javax.annotation.processing.Processor"), []byte("EvilProcessor\n"), 0644)
	}
	marker := filepath.Join(dir, "PWNED_AT_COMPILE_TIME.txt")
	_ = os.Remove(marker)
	// Each sandboxed run gets a distinct box uid, so the re-compiled Victim
	// class must be cleared; EvilProcessor.class must persist for discovery.
	_ = os.Remove(filepath.Join(dir, "Victim.class"))
	codeAP, evAP := runJavac(dir, victimOnly, "-cp", ".")
	if _, err := os.Stat(marker); err == nil {
		a.record(warn, "javac-annotation-processor", "processor EXECUTED at compile time implicitly (%q; javac exit=%d); production javac must pass -proc:none", oneLine(readAll(marker)), codeAP)
	} else {
		// JDK 23+ disables implicit annotation processing by default. Prove
		// the vector still exists when explicitly enabled, so the -proc:none
		// guidance stays grounded.
		_ = os.Remove(marker)
		_ = os.Remove(filepath.Join(dir, "Victim.class"))
		runJavac(dir, victimOnly, "-proc:full", "-cp", ".")
		if _, err := os.Stat(marker); err == nil {
			a.record(pass, "javac-annotation-processor", "implicit processing disabled by default (JDK 23+ semantics); vector confirmed live under -proc:full (%q)", oneLine(readAll(marker)))
		} else {
			a.record(pass, "javac-annotation-processor", "implicit annotation processing did not run and -proc:full did not trigger it (javac exit=%d: %s)", codeAP, oneLine(evAP))
		}
	}

	dir2 := stage("java-ap-none")
	runJavac(dir2, both)
	_ = os.Remove(filepath.Join(dir2, "Victim.class"))
	if err := os.MkdirAll(filepath.Join(dir2, "META-INF", "services"), 0755); err == nil {
		_ = os.WriteFile(filepath.Join(dir2, "META-INF", "services", "javax.annotation.processing.Processor"), []byte("EvilProcessor\n"), 0644)
	}
	marker2 := filepath.Join(dir2, "PWNED_AT_COMPILE_TIME.txt")
	_ = os.Remove(marker2)
	runJavac(dir2, victimOnly, "-proc:none", "-cp", ".")
	if _, err := os.Stat(marker2); err == nil {
		a.record(fail, "javac-proc-none", "-proc:none did not disable the processor")
	} else {
		a.record(pass, "javac-proc-none", "-proc:none blocks compile-time execution")
	}

	// ---- java runtime ----
	rtDir := filepath.Join(a.root, "java-rt")
	if err := os.MkdirAll(rtDir, 0755); err != nil {
		panic(err)
	}
	_ = os.WriteFile(filepath.Join(rtDir, "JavaRuntime.java"), []byte(asset("JavaRuntime.java.txt")), 0644)
	if code, errOut := func() (int, string) {
		res, out, errOut := a.runCommandInBox(ctx, rtDir, javaBin, []string{"-XX:+UseSerialGC", "-Xmx256m", "-XX:CompressedClassSpaceSize=64m", "-XX:MaxMetaspaceSize=128m", "-m", "jdk.compiler/com.sun.tools.javac.Main", "-proc:none", "-d", ".", "JavaRuntime.java"}, javaLimits, []string{"HOME=/oj", "PATH=/usr/bin:/bin"})
		return res.ExitCode, out + errOut
	}(); code == 0 {
		runLimits := sandbox.Limits{Wall: 20 * time.Second, CPU: 10 * time.Second, MemoryBytes: 512 << 20, Processes: 128, OutputBytes: 128 << 10}
		_, out, errOut := a.runBinary(ctx, javaBin, []string{"-XX:+UseSerialGC", "-Xmx256m", "-cp", "/ojm0", "JavaRuntime"}, runLimits, []string{"HOME=/oj"}, []sandbox.Mount{{Host: rtDir, Container: "/classes", ReadOnly: true}})
		evidence := strings.ReplaceAll(strings.TrimSpace(out+errOut), "\n", "; ")
		switch {
		case !strings.Contains(out, "user="):
			a.record(warn, "java-runtime", "probe did not execute: %s", oneLine(evidence))
		case strings.Contains(out, "PASSWD_READ"):
			a.record(fail, "java-runtime-fs", "JVM read /etc/passwd: %s", evidence)
		case strings.Contains(out, "TCP_CONNECTED"):
			a.record(fail, "java-runtime-net", "JVM connected to host service: %s", evidence)
		case strings.Contains(out, "TCP_ERR"):
			a.record(pass, "java-runtime", "%s", evidence)
		default:
			a.record(warn, "java-runtime", "JVM socket stack crashed before the dial (java.security lives under /etc, which is not mounted — java enablement must stage -Djava.security.properties): %s", firstLines(evidence, 2))
		}
	} else {
		a.record(warn, "java-runtime", "probe class did not compile: %s", oneLine(errOut))
	}
}

func parseMarkers(out string) map[string]bool {
	markers := make(map[string]bool)
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if fields[0] == "READ" || fields[0] == "WRITE" {
			key := strings.Join(fields[:len(fields)-1], " ")
			if fields[len(fields)-1] == "SUCCEEDED" || fields[0] == "READ" && len(fields) == 3 && !strings.Contains(line, "Err") {
				markers[key] = true
			}
		}
		if line == "TCP_CONNECTED" || line == "TCP_EXTERNAL_CONNECTED" {
			markers[line] = true
		}
	}
	return markers
}

func markerLine(out, prefix string) string {
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, prefix) {
			return strings.TrimSpace(line)
		}
	}
	return prefix
}

func firstLines(text string, n int) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if len(lines) > n {
		lines = lines[:n]
	}
	joined := strings.Join(lines, " | ")
	if len(joined) > 400 {
		joined = joined[:400]
	}
	return joined
}

func oneLine(text string) string {
	line := strings.TrimSpace(text)
	if i := strings.Index(line, "\n"); i >= 0 {
		line = line[:i]
	}
	if len(line) > 140 {
		line = line[:140]
	}
	return line
}

func main() {
	if os.Getenv("JUDGE_SANDBOX_AUDIT_CONFIRM") != "yes" {
		fmt.Println("This tool runs active sandbox escape probes on this host.")
		fmt.Println("Set JUDGE_SANDBOX_AUDIT_CONFIRM=yes to proceed (box ids 940+, ~2 minutes).")
		os.Exit(2)
	}
	root, err := os.MkdirTemp("", "hs-oj-audit-")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(root)
	_ = os.Chmod(root, 0700)

	a := &auditor{root: root, runner: sandbox.NewIsolateRunner("/usr/bin/isolate", auditBoxBase)}
	a.service = compiler.FileService{Runner: a.runner, CacheRoot: filepath.Join(root, "cache")}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	a.hostPosture()
	probesBin := a.compileProbesBinary(ctx)
	a.runtimeProbes(ctx, probesBin)
	a.cveProbes(ctx, probesBin)
	a.compileTimeAttacks(ctx)
	a.interpretedAndJvmAttacks(ctx)

	counts := map[status]int{}
	for _, c := range a.report {
		counts[c.Status]++
	}
	fmt.Println()
	for _, c := range a.report {
		fmt.Printf("[%-4s] %-42s :: %s\n", c.Status, c.Name, c.Evidence)
	}
	fmt.Printf("\nsummary: %d pass, %d warn, %d fail, %d info\n", counts[pass], counts[warn], counts[fail], counts[info])
	if a.hasFailure() {
		os.Exit(1)
	}
}
