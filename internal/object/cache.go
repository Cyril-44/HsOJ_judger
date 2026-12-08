package object

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/cyril/HsOJ_judger/internal/judge"
)

const (
	// DefaultCacheMaxBytes keeps a small active-problem working set in local
	// storage/tmpfs so Batch Tests reuse testdata without bloating disk usage.
	DefaultCacheMaxBytes = int64(128 << 20)
	DefaultCacheMaxItems = 128
)

// Cache is a tiny, bounded, content-addressed read-only object cache.
// Cached files are mode 0444 inside isolated 0711 subdirectories under a 0700
// worker-private root, and active leases are pinned until released.
type Cache struct {
	root     string
	maxBytes int64
	maxItems int

	mu         sync.Mutex
	totalBytes int64
	seq        uint64
	lru        *list.List
	items      map[string]*cacheItem
	inflight   map[string]*inflightLoad
}

type cacheItem struct {
	key     string
	dir     string
	path    string
	bytes   int64
	refs    int
	retired bool
	elem    *list.Element
}

type inflightLoad struct {
	done           chan struct{}
	err            error
	callerCanceled bool
}

func NewCache(root string, maxBytes int64, maxItems int) (*Cache, error) {
	if err := validateDestination(root); err != nil {
		return nil, err
	}
	if maxBytes <= 0 {
		maxBytes = DefaultCacheMaxBytes
	}
	if maxItems <= 0 {
		maxItems = DefaultCacheMaxItems
	}
	if err := os.RemoveAll(root); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	if err := os.Chmod(root, 0700); err != nil {
		return nil, err
	}
	return &Cache{
		root:     root,
		maxBytes: maxBytes,
		maxItems: maxItems,
		lru:      list.New(),
		items:    make(map[string]*cacheItem),
		inflight: make(map[string]*inflightLoad),
	}, nil
}

// Acquire returns a verified read-only (0444) file path and an idempotent
// release callback. Active pins prevent eviction while a testcase is running.
func (c *Cache) Acquire(ctx context.Context, loader Registry, storage judge.StorageSpec, entry judge.FileEntry) (string, func(), error) {
	if c == nil {
		return "", nil, errors.New("object cache is nil")
	}
	if entry.Bytes < 0 || len(entry.SHA256) != 64 {
		return "", nil, ErrChecksum
	}
	cacheable := entry.Bytes <= c.maxBytes
	key := fmt.Sprintf("%s\x00%s\x00%s\x00%t\x00%s\x00%d",
		storage.Kind, storage.Endpoint, storage.Bucket, storage.UseSSL, entry.SHA256, entry.Bytes)

	for {
		if err := ctx.Err(); err != nil {
			return "", nil, err
		}
		var staleDir string
		c.mu.Lock()
		if cacheable {
			if item, ok := c.items[key]; ok {
				if info, err := os.Lstat(item.path); err == nil &&
					info.Mode().IsRegular() &&
					info.Size() == entry.Bytes &&
					info.Mode().Perm() == 0444 {
					item.refs++
					c.lru.MoveToFront(item.elem)
					c.mu.Unlock()
					return item.path, c.releaseFunc(item), nil
				}
				staleDir = c.retireLocked(item)
			}
			if call, ok := c.inflight[key]; ok {
				c.mu.Unlock()
				if staleDir != "" {
					_ = os.RemoveAll(staleDir)
				}
				select {
				case <-ctx.Done():
					return "", nil, ctx.Err()
				case <-call.done:
				}
				if call.err != nil && !call.callerCanceled {
					return "", nil, call.err
				}
				continue
			}
		}
		c.seq++
		seq := c.seq
		var call *inflightLoad
		if cacheable {
			call = &inflightLoad{done: make(chan struct{})}
			c.inflight[key] = call
		}
		c.mu.Unlock()
		if staleDir != "" {
			_ = os.RemoveAll(staleDir)
		}

		stageDir := filepath.Join(c.root, fmt.Sprintf(".stage-%d", seq))
		stagePath := filepath.Join(stageDir, "data")
		err := os.MkdirAll(stageDir, 0700)
		if err == nil {
			err = loader.Load(ctx, storage, entry, stagePath)
		}
		if err == nil {
			err = os.Chmod(stagePath, 0444)
		}
		if err == nil {
			err = os.Chmod(stageDir, 0711)
		}
		if err != nil {
			_ = os.RemoveAll(stageDir)
			if call != nil {
				c.mu.Lock()
				delete(c.inflight, key)
				call.err = err
				call.callerCanceled = ctx.Err() != nil
				close(call.done)
				c.mu.Unlock()
			}
			return "", nil, err
		}

		if !cacheable {
			ephemDir := filepath.Join(c.root, fmt.Sprintf("ephem-%d", seq))
			if err := os.Rename(stageDir, ephemDir); err != nil {
				_ = os.RemoveAll(stageDir)
				return "", nil, err
			}
			return filepath.Join(ephemDir, "data"), sync.OnceFunc(func() {
				_ = os.RemoveAll(ephemDir)
			}), nil
		}

		var evicted []string
		c.mu.Lock()
		delete(c.inflight, key)
		evicted = c.evictForLocked(entry.Bytes)
		if c.totalBytes+entry.Bytes <= c.maxBytes && c.lru.Len()+1 <= c.maxItems {
			finalDir := filepath.Join(c.root, fmt.Sprintf("obj-%d-%s", seq, entry.SHA256[:16]))
			if err := os.Rename(stageDir, finalDir); err != nil {
				call.err = err
				close(call.done)
				c.mu.Unlock()
				_ = os.RemoveAll(stageDir)
				removeDirs(evicted)
				return "", nil, err
			}
			item := &cacheItem{
				key:   key,
				dir:   finalDir,
				path:  filepath.Join(finalDir, "data"),
				bytes: entry.Bytes,
				refs:  1,
			}
			item.elem = c.lru.PushFront(item)
			c.items[key] = item
			c.totalBytes += entry.Bytes
			close(call.done)
			c.mu.Unlock()
			removeDirs(evicted)
			return item.path, c.releaseFunc(item), nil
		}
		// Active pins temporarily fill the cache budget; serve an ephemeral read-only copy.
		ephemDir := filepath.Join(c.root, fmt.Sprintf("ephem-%d", seq))
		renameErr := os.Rename(stageDir, ephemDir)
		call.err = renameErr
		close(call.done)
		c.mu.Unlock()
		removeDirs(evicted)
		if renameErr != nil {
			_ = os.RemoveAll(stageDir)
			return "", nil, renameErr
		}
		return filepath.Join(ephemDir, "data"), sync.OnceFunc(func() {
			_ = os.RemoveAll(ephemDir)
		}), nil
	}
}

func (c *Cache) releaseFunc(item *cacheItem) func() {
	return sync.OnceFunc(func() {
		var removeDir string
		c.mu.Lock()
		item.refs--
		if item.refs <= 0 && item.retired {
			removeDir = item.dir
		}
		c.mu.Unlock()
		if removeDir != "" {
			_ = os.RemoveAll(removeDir)
		}
	})
}

func (c *Cache) retireLocked(item *cacheItem) string {
	if item.elem != nil {
		c.lru.Remove(item.elem)
		item.elem = nil
		c.totalBytes -= item.bytes
	}
	delete(c.items, item.key)
	item.retired = true
	if item.refs <= 0 {
		return item.dir
	}
	return ""
}

func (c *Cache) evictForLocked(incoming int64) []string {
	var evicted []string
	for elem := c.lru.Back(); elem != nil && (c.totalBytes+incoming > c.maxBytes || c.lru.Len()+1 > c.maxItems); {
		prev := elem.Prev()
		item := elem.Value.(*cacheItem)
		if item.refs == 0 {
			if dir := c.retireLocked(item); dir != "" {
				evicted = append(evicted, dir)
			}
		}
		elem = prev
	}
	return evicted
}

func removeDirs(dirs []string) {
	for _, dir := range dirs {
		_ = os.RemoveAll(dir)
	}
}
