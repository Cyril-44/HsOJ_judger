package compiler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/safefile"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
)

func TestCompileCacheIsKeyedBySourceHash(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "source")
	if err := os.WriteFile(source, []byte("#!/bin/sh\nexit 0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("#!/bin/sh\nexit 0\n"))
	service := FileService{
		Runner: sandbox.LocalRunner{AllowInsecure: true}, CacheRoot: filepath.Join(root, "cache"),
		Languages: map[string]Language{
			"shell": {Name: "Shell", Extension: ".sh", Compile: []string{"install", "-m", "0755", "{source}", "{output}"}, Run: []string{"{binary}"}},
		},
	}
	definition := service.Languages["shell"]
	firstResult := service.Compile(context.Background(), request(source, sum, root, definition))
	first := firstResult.Build
	if first == nil || firstResult.Failure != FailureNone {
		t.Fatalf("first=%+v result=%+v", first, firstResult)
	}
	secondRoot := t.TempDir()
	secondResult := service.Compile(context.Background(), request(source, sum, secondRoot, definition))
	second := secondResult.Build
	if second == nil || secondResult.Failure != FailureNone {
		t.Fatalf("second=%+v result=%+v", second, secondResult)
	}
	defer first.Cleanup()
	defer second.Cleanup()
	if !second.FromCache || first.FromCache {
		t.Fatalf("cache flags first=%v second=%v", first.FromCache, second.FromCache)
	}
	if first.Executable == second.Executable {
		t.Fatal("compiled artifact was not isolated per job")
	}
}

func TestCompileFailureIsContestantCompileError(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "source")
	if err := os.WriteFile(source, []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("invalid"))
	definition := Language{Name: "Fails", Extension: ".txt", Compile: []string{"/bin/false"}, Run: []string{"{binary}"}}
	service := FileService{Runner: sandbox.LocalRunner{AllowInsecure: true}}
	result := service.Compile(context.Background(), FileRequest{
		Language: "fails", Definition: definition, SourcePath: source,
		SourceSHA: hex.EncodeToString(sum[:]), WorkDir: root,
		Limits: judge.Limits{WallMs: 2000},
	})
	if result.Failure != FailureCompileError || result.Build != nil {
		t.Fatalf("result=%+v", result)
	}
	if result.DiagnosticPath != "" {
		t.Fatalf("empty compiler output selected diagnostic path %q", result.DiagnosticPath)
	}
}

func TestCompileFailureSelectsRawStderrAndRetainsPrivateWorkspace(t *testing.T) {
	for _, tc := range []struct {
		name, command, expected string
	}{
		{name: "stderr preferred", command: "echo stdout; printf '\\033[31mcompiler error\\033[0m\\n' >&2; exit 1", expected: "\x1b[31mcompiler error\x1b[0m\n"},
		{name: "stdout fallback", command: "echo 'compiler error on stdout'; exit 1", expected: "compiler error on stdout\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			source := filepath.Join(root, "source")
			if err := os.WriteFile(source, []byte("invalid"), 0600); err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256([]byte("invalid"))
			definition := Language{Name: "Fails", Extension: ".txt",
				Compile: []string{"/bin/sh", "-c", tc.command}, Run: []string{"{binary}"}}
			service := FileService{Runner: sandbox.LocalRunner{AllowInsecure: true}}
			result := service.Compile(context.Background(), FileRequest{
				Language: "fails", Definition: definition, SourcePath: source,
				SourceSHA: hex.EncodeToString(sum[:]), WorkDir: root,
				Limits: judge.Limits{WallMs: 2000},
			})
			if result.Failure != FailureCompileError || result.DiagnosticPath == "" {
				t.Fatalf("result=%+v", result)
			}
			data, err := safefile.ReadLimit(result.DiagnosticPath, judge.MaxObjectBytes)
			if err != nil || string(data) != tc.expected {
				t.Fatalf("diagnostic=%q err=%v, want %q", data, err, tc.expected)
			}
			workspace := filepath.Dir(result.DiagnosticPath)
			if _, err := os.Stat(workspace); err != nil {
				t.Fatalf("workspace should remain until caller cleans it: %v", err)
			}
			if err := result.Cleanup(); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(workspace); !os.IsNotExist(err) {
				t.Fatalf("diagnostic workspace was not removed: stat err=%v", err)
			}
		})
	}
}

func request(source string, sum [32]byte, root string, definition Language) FileRequest {
	return FileRequest{
		Language: "shell", Definition: definition, SourcePath: source,
		SourceSHA: hex.EncodeToString(sum[:]), WorkDir: root,
		Limits: judge.Limits{WallMs: 5000},
	}
}
