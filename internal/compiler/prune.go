package compiler

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

var cacheMu sync.Mutex

type cacheEntry struct {
	path  string
	size  int64
	stamp int64
}

func PruneCache(root string, maxBytes int64, maxItems int) error {
	cacheMu.Lock()
	defer cacheMu.Unlock()
	return pruneCache(root, maxBytes, maxItems)
}

func pruneCache(root string, maxBytes int64, maxItems int) error {
	if root == "" {
		return nil
	}
	if maxBytes <= 0 {
		maxBytes = int64(256 << 20)
	}
	if maxItems <= 0 {
		maxItems = 4096
	}
	if err := removeCacheTempFiles(root); err != nil {
		return err
	}
	entries := make([]cacheEntry, 0)
	var total int64
	_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || !entry.IsDir() || path == root {
			return nil
		}
		if filepath.Dir(path) != root {
			if filepath.Dir(filepath.Dir(path)) == root {
				return filepath.SkipDir
			}
			return nil
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			return nil
		}
		size := directorySize(path)
		entries = append(entries, cacheEntry{path: path, size: size, stamp: info.ModTime().UnixNano()})
		total += size
		return filepath.SkipDir
	})
	sort.Slice(entries, func(i, j int) bool { return entries[i].stamp < entries[j].stamp })
	for _, entry := range entries {
		if total <= maxBytes && len(entries) <= maxItems {
			break
		}
		if err := os.RemoveAll(entry.path); err == nil {
			total -= entry.size
			entries = entries[1:]
		}
	}
	return nil
}

func removeCacheTempFiles(root string) error {
	return filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".executable-") || strings.HasPrefix(name, ".checksum-") {
			info, err := entry.Info()
			if err != nil || time.Since(info.ModTime()) < time.Hour {
				return nil
			}
			_ = os.Remove(path)
		}
		return nil
	})
}

func directorySize(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		if info, infoErr := entry.Info(); infoErr == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}
