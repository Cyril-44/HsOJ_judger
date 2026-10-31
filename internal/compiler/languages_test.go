package compiler

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/cyril/HsOJ_judger/internal/sandbox"
)

func TestJavaVersionIsValidatedBeforeToolPathExpansion(t *testing.T) {
	base := DefaultLanguages["java"]
	for _, version := range []string{"8", "11", "17", "21", "25"} {
		def, err := base.ForVersion(version)
		if err != nil {
			t.Fatal(err)
		}
		for _, command := range [][]string{def.Compile, def.Package, def.Run} {
			if !strings.HasPrefix(command[0], "/usr/lib/jvm/java-"+version+"-openjdk-amd64/bin/") {
				t.Fatalf("wrong toolchain: %v", command)
			}
		}
	}
	for _, invalid := range []string{"../17", "17/bin/java", "22", "17 -Xmx1g"} {
		if _, err := base.ForVersion(invalid); err == nil {
			t.Fatalf("accepted version %q", invalid)
		}
	}
	if strings.Contains(strings.Join(base.Compile, " "), "java-25-") {
		t.Fatal("version selection mutated shared configuration")
	}
}

type packageRunner struct {
	calls       []sandbox.Command
	failPackage bool
}

func (*packageRunner) Name() string { return "package-fixture" }
func (r *packageRunner) Run(_ context.Context, c sandbox.Command) sandbox.Result {
	r.calls = append(r.calls, c)
	if c.Program == "compile-fixture" {
		if filepath.Base(c.Args[0]) != "Main.java" {
			return sandbox.Result{ExitCode: 1}
		}
		return sandbox.Result{}
	}
	if r.failPackage {
		return sandbox.Result{ExitCode: 1}
	}
	if err := os.WriteFile(c.Args[0], []byte("packaged main and helper classes"), 0644); err != nil {
		return sandbox.Result{Err: err}
	}
	return sandbox.Result{}
}

func TestPackagedLanguageBuildAndCache(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "source")
	if err := os.WriteFile(source, []byte("public class Main {}"), 0600); err != nil {
		t.Fatal(err)
	}
	def := Language{Name: "Java", SourceName: "Main.java", Extension: ".java", Compile: []string{"compile-fixture", "{source}"}, Package: []string{"package-fixture", "{output}"}, Run: []string{"java-fixture", "-cp", "{binary}", "Main"}}
	runner := &packageRunner{}
	service := FileService{Runner: runner, CacheRoot: filepath.Join(root, "cache")}
	req := FileRequest{Language: "java", Definition: def, SourcePath: source, WorkDir: root, CacheKey: strings.Repeat("a", 64)}
	for i := 0; i < 2; i++ {
		result := service.Compile(context.Background(), req)
		if result.Build == nil {
			t.Fatalf("build %d: %+v", i, result)
		}
		build := result.Build
		defer build.Cleanup()
		if build.FromCache != (i == 1) || !reflect.DeepEqual(build.Run, []string{"java-fixture", "-cp", build.Executable, "Main"}) {
			t.Fatalf("build: %+v", build)
		}
	}
	if len(runner.calls) != 2 {
		t.Fatalf("cache did not reuse packaged output: %d steps", len(runner.calls))
	}
	runner.failPackage = true
	req.CacheKey = strings.Repeat("b", 64)
	if result := service.Compile(context.Background(), req); result.Build != nil || result.Failure != FailureCompileError {
		t.Fatalf("package failure: %+v", result)
	}
}
