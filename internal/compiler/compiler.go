package compiler

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cyril/HsOJ_judger/internal/job"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
)

type Language struct {
	Name        string
	Extension   string
	Compile     []string
	Run         []string
	Interpreted bool
}

var DefaultLanguages = map[string]Language{
	"go":     {Name: "Go", Extension: ".go", Compile: []string{"go", "build", "-trimpath", "-o", "{output}", "{source}"}, Run: []string{"{binary}"}},
	"cpp":    {Name: "C++", Extension: ".cpp", Compile: []string{"g++", "-std=c++17", "-O2", "-pipe", "-o", "{output}", "{source}"}, Run: []string{"{binary}"}},
	"c":      {Name: "C", Extension: ".c", Compile: []string{"gcc", "-std=c11", "-O2", "-pipe", "-o", "{output}", "{source}"}, Run: []string{"{binary}"}},
	"python": {Name: "Python", Extension: ".py", Run: []string{"python3", "{source}"}, Interpreted: true},
}

type Build struct {
	Dir        string
	Executable string
	Run        []string
	Cleanup    func() error
}

type Service struct {
	Runner    sandbox.Runner
	WorkDir   string
	Languages map[string]Language
}

func (s Service) Compile(ctx context.Context, j job.Job) (Build, string, error) {
	lang, ok := s.Languages[j.Language]
	if !ok {
		lang, ok = DefaultLanguages[j.Language]
	}
	if !ok {
		return Build{}, "", fmt.Errorf("unsupported language %q", j.Language)
	}
	root := s.WorkDir
	if root == "" {
		root = ".judge-work"
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return Build{}, "", err
	}
	if err := os.MkdirAll(root, 0750); err != nil {
		return Build{}, "", err
	}
	dir, err := os.MkdirTemp(root, "job-")
	if err != nil {
		return Build{}, "", err
	}
	cleanup := func() error { return os.RemoveAll(dir) }
	source := filepath.Join(dir, "main"+lang.Extension)
	if err := os.WriteFile(source, []byte(j.Source), 0600); err != nil {
		_ = cleanup()
		return Build{}, "", err
	}
	if lang.Interpreted {
		return Build{Dir: dir, Executable: "python3", Run: []string{"python3", source}, Cleanup: cleanup}, "", nil
	}
	output := filepath.Join(dir, "program")
	args := substitute(lang.Compile, map[string]string{"source": source, "output": output})
	if len(args) == 0 {
		_ = cleanup()
		return Build{}, "", fmt.Errorf("language %q has no compile command", j.Language)
	}
	runner := s.Runner
	if runner == nil {
		runner = sandbox.LocalRunner{}
	}
	res := runner.Run(ctx, sandbox.Command{Program: args[0], Args: args[1:], Dir: dir, Limits: sandbox.Limits{Wall: j.Limits.WallDuration()}})
	if res.Err != nil || res.ExitCode != 0 {
		_ = cleanup()
		msg := strings.TrimSpace(string(res.Stderr))
		if msg == "" {
			if res.Err != nil {
				msg = res.Err.Error()
			} else {
				msg = "compiler exited with non-zero status"
			}
		}
		return Build{}, msg, fmt.Errorf("compile failed")
	}
	return Build{Dir: dir, Executable: output, Run: substitute(lang.Run, map[string]string{"source": source, "binary": output}), Cleanup: cleanup}, "", nil
}

func substitute(in []string, values map[string]string) []string {
	out := make([]string, len(in))
	for i, arg := range in {
		for k, v := range values {
			arg = strings.ReplaceAll(arg, "{"+k+"}", v)
		}
		out[i] = arg
	}
	return out
}

func DefaultWorkDir() string { return ".judge-work-" + time.Now().UTC().Format("20060102") }
