package compiler

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPruneCacheBoundsItems(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 3; i++ {
		dir := filepath.Join(root, string(rune('a'+i)))
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "executable"), []byte("12345"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := PruneCache(root, int64(8<<30), 2); err != nil {
		t.Fatal(err)
	}
	items, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("remaining items=%d", len(items))
	}
}
