package executor

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/cyril/HsOJ_judger/internal/compiler"
	"github.com/cyril/HsOJ_judger/internal/judge"
)

func TestStagePackagedProgramPreservesRuntimeAndArguments(t *testing.T) {
	root := t.TempDir()
	jar := filepath.Join(root, "classes.jar")
	if err := os.WriteFile(jar, []byte("jar fixture"), 0755); err != nil {
		t.Fatal(err)
	}
	build := &compiler.FileBuild{Executable: jar, Run: []string{"/usr/bin/java", "-cp", jar, "Main"}}
	program, args, err := stageProgram(build, root)
	if err != nil || program != "/usr/bin/java" || !reflect.DeepEqual(args, []string{"-cp", filepath.Join(root, "program/program"), "Main"}) {
		t.Fatalf("runtime lost during staging: %s %v %v", program, args, err)
	}
}

func TestRuntimeThreadsPreserveResourceBudgetsAndPerCaseHeap(t *testing.T) {
	input := []string{"-Xmx{heap_mb}m"}
	limits := judge.Limits{CPUMs: 100, WallMs: 1000, MemoryBytes: 128 << 20, OutputBytes: 1024, Processes: 1}
	for language, processes := range map[string]int{"java": 32, "go": 16, "cpp": 1} {
		args, _, got := contestantRuntime(language, limits, input)
		if got.Processes != processes || got.MemoryBytes != limits.Memory() || got.CPU != limits.CPU() || got.Wall != limits.Wall() || args[0] != "-Xmx64m" {
			t.Fatalf("%s: %v %+v", language, args, got)
		}
	}
	if input[0] != "-Xmx{heap_mb}m" {
		t.Fatal("runtime mutated shared arguments")
	}
}
