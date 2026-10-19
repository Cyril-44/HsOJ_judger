package security

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cyril/HsOJ_judger/internal/compiler"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
)

type fixtureCompiler struct{}

func (fixtureCompiler) Name() string { return "fixture-compiler" }
func (fixtureCompiler) Run(ctx context.Context, c sandbox.Command) sandbox.Result {
	err := os.WriteFile(filepath.Join(c.Dir, "executable"), []byte(strings.Repeat("x", 4096)), 0700)
	return sandbox.Result{Err: err, SandboxError: err != nil}
}

func TestCompilerCacheRemainsBoundedWhileTheWorkerIsRunning(t *testing.T) {
	root := t.TempDir()
	cache := filepath.Join(root, "cache")
	definition := compiler.Language{Name: "Fixture", Extension: ".c", Compile: []string{"/usr/bin/fixture-compiler", "{source}", "{output}"}, Run: []string{"{binary}"}}
	service := compiler.FileService{Runner: fixtureCompiler{}, CacheRoot: cache, CacheMaxBytes: 10000, CacheMaxItems: 2}
	for i := 0; i < 5; i++ {
		data := []byte(fmt.Sprintf("source %d", i))
		source := filepath.Join(root, "source")
		if err := os.WriteFile(source, data, 0600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(data)
		out := service.Compile(context.Background(), compiler.FileRequest{Definition: definition, Language: "fixture", SourcePath: source, SourceSHA: hex.EncodeToString(sum[:]), WorkDir: root})
		if out.Failure != compiler.FailureNone {
			t.Fatalf("compile failed: %+v", out)
		}
		out.Build.Cleanup()
		entries, err := os.ReadDir(cache)
		if err != nil {
			t.Fatal(err)
		}
		var total int64
		filepath.WalkDir(cache, func(path string, e os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !e.IsDir() {
				info, err := e.Info()
				if err != nil {
					return err
				}
				total += info.Size()
			}
			return nil
		})
		if len(entries) > 2 || total > 10000 {
			t.Fatalf("cache grew past runtime limit: %d entries / %d bytes", len(entries), total)
		}
	}
}
