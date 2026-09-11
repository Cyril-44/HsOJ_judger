package compiler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/cyril/HsOJ_judger/internal/judge"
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
}

func request(source string, sum [32]byte, root string, definition Language) FileRequest {
	return FileRequest{
		Language: "shell", Definition: definition, SourcePath: source,
		SourceSHA: hex.EncodeToString(sum[:]), WorkDir: root,
		Limits: judge.Limits{WallMs: 5000},
	}
}
