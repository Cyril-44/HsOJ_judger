package object

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync"

	"github.com/cyril/HsOJ_judger/internal/judge"
	"golang.org/x/sys/unix"
)

const (
	// Reuse immutable test assets on disk. Temporary leases have their own cap.
	DefaultCacheMaxBytes       = int64(4 << 30)
	DefaultCacheMaxItems       = 8192
	maxTemporaryBytes    int64 = 1 << 30
)

// Cache is a bounded, content-addressed read-only object cache.
// Cached files are mode 0444 inside isolated 0711 subdirectories under a 0700
// worker-private root, and active leases are pinned until released.
type Cache struct {
	root     string
	maxBytes int64
	maxItems int

	mu             sync.Mutex
	totalBytes     int64 // includes pending, cached and retired-but-pinned objects
	temporaryBytes int64
	pendingBytes   int64
	pendingItems   int
	freeReserve    int64
	seq            uint64
	lru            *list.List
	items          map[string]*cacheItem
	inflight       map[string]*inflightLoad
}

type cacheItem struct {
	key       string
	dir       string
	path      string
	bytes     int64
	refs      int
	retired   bool
	temporary bool
	elem      *list.Element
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
	var st unix.Statfs_t
	if err := unix.Statfs(root, &st); err != nil {
		return nil, err
	}
	total := filesystemBytes(st.Blocks, int64(st.Bsize))
	maxBytes = clampCacheBytes(maxBytes, total)
	return &Cache{
		root:        root,
		maxBytes:    maxBytes,
		freeReserve: min(1<<30, total/8),
		maxItems:    maxItems,
		lru:         list.New(),
		items:       make(map[string]*cacheItem),
		inflight:    make(map[string]*inflightLoad),
	}, nil
}

func filesystemBytes(blocks uint64, size int64) int64 {
	if size <= 0 {
		return 0
	}
	if blocks > uint64(math.MaxInt64/size) {
		return math.MaxInt64
	}
	return int64(blocks) * size
}

func (c *Cache) MaxBytes() int64 { return c.maxBytes }
func (c *Cache) MaxItems() int   { return c.maxItems }

func clampCacheBytes(requested, fsTotal int64) int64 {
	if requested <= 0 {
		requested = DefaultCacheMaxBytes
	}
	if fsTotal <= 0 {
		return requested
	}
	minReserve := min(int64(1<<30), fsTotal/2)
	const maxReserve = int64(1536 << 20) // Reserve at most 1.5 GiB for boxes, compile cache, and active jobs.
	reserve := fsTotal / 3
	if reserve < minReserve {
		reserve = minReserve
	}
	if reserve > maxReserve {
		reserve = maxReserve
	}
	budget := fsTotal - reserve
	if budget < 1 {
		return requested
	}
	if requested > budget {
		return budget
	}
	return requested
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
	key := fmt.Sprintf("%s\x00%s\x00%s\x00%t\x00%s\x00%d",
		storage.Kind, storage.Endpoint, storage.Bucket, storage.UseSSL, entry.SHA256, entry.Bytes)

	for {
		if err := ctx.Err(); err != nil {
			return "", nil, err
		}
		c.mu.Lock()
		if item := c.items[key]; item != nil {
			info, err := os.Lstat(item.path)
			if err == nil && info.Mode().IsRegular() && info.Size() == entry.Bytes && info.Mode().Perm() == 0444 {
				item.refs++
				if item.elem != nil {
					c.lru.MoveToFront(item.elem)
				}
				c.mu.Unlock()
				return item.path, c.releaseFunc(item), nil
			}
			dir := c.retireLocked(item)
			c.mu.Unlock()
			if dir != "" {
				_ = os.RemoveAll(dir)
			}
			continue
		}
		if call := c.inflight[key]; call != nil {
			c.mu.Unlock()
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
		// Charge before downloading. Leases can span input and answer acquisition,
		// so waiting indefinitely for an earlier pin can deadlock a whole batch.
		var evicted []string
		if entry.Bytes <= c.maxBytes {
			evicted = c.evictForLocked(entry.Bytes)
		}
		temporary := entry.Bytes > c.maxBytes-c.totalBytes || c.pendingItems+c.lru.Len() >= c.maxItems
		if temporary && entry.Bytes > maxTemporaryBytes-c.temporaryBytes {
			c.mu.Unlock()
			removeDirs(evicted)
			return "", nil, errors.New("temporary object budget exhausted")
		}
		if temporary {
			c.temporaryBytes += entry.Bytes
		} else {
			c.totalBytes += entry.Bytes
			c.pendingItems++
		}
		c.pendingBytes += entry.Bytes
		c.seq++
		item := &cacheItem{key: key, dir: filepath.Join(c.root, fmt.Sprintf("obj-%d", c.seq)), bytes: entry.Bytes, temporary: temporary, refs: 1}
		item.path = filepath.Join(item.dir, "data")
		call := &inflightLoad{done: make(chan struct{})}
		c.inflight[key] = call
		c.mu.Unlock()

		removeDirs(evicted)
		err := c.load(ctx, loader, storage, entry, item)
		if err != nil {
			_ = os.RemoveAll(item.dir)
		}
		c.mu.Lock()
		delete(c.inflight, key)
		c.pendingBytes -= entry.Bytes
		if !temporary {
			c.pendingItems--
		}
		if err != nil {
			c.unchargeLocked(item)
			call.err = err
			call.callerCanceled = ctx.Err() != nil
		} else {
			if !temporary {
				item.elem = c.lru.PushFront(item)
			}
			c.items[key] = item
		}
		close(call.done)
		c.mu.Unlock()
		if err != nil {
			return "", nil, err
		}
		return item.path, c.releaseFunc(item), nil
	}
}

// Files are private until published in items. Account for concurrent writers
// and leave real filesystem headroom even when other programs fill the disk.
func (c *Cache) load(ctx context.Context, loader Registry, storage judge.StorageSpec, entry judge.FileEntry, item *cacheItem) error {
	var st unix.Statfs_t
	if err := unix.Statfs(c.root, &st); err != nil {
		return err
	}
	c.mu.Lock()
	pending := c.pendingBytes
	c.mu.Unlock()
	if filesystemBytes(st.Bavail, int64(st.Bsize))-c.freeReserve < pending {
		return errors.New("insufficient object storage space")
	}
	if err := os.Mkdir(item.dir, 0700); err != nil {
		return err
	}
	if err := loader.Load(ctx, storage, entry, item.path); err != nil {
		return err
	}
	if err := os.Chmod(item.path, 0444); err != nil {
		return err
	}
	return os.Chmod(item.dir, 0711)
}

func (c *Cache) unchargeLocked(item *cacheItem) {
	if item.temporary {
		c.temporaryBytes -= item.bytes
	} else {
		c.totalBytes -= item.bytes
	}
}

func (c *Cache) releaseFunc(item *cacheItem) func() {
	return sync.OnceFunc(func() {
		var removeDir string
		c.mu.Lock()
		item.refs--
		if item.refs == 0 {
			if item.retired {
				c.unchargeLocked(item)
				removeDir = item.dir
			} else if item.temporary {
				removeDir = c.retireLocked(item)
			}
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
	}
	delete(c.items, item.key)
	item.retired = true
	if item.refs <= 0 {
		c.unchargeLocked(item)
		return item.dir
	}
	return ""
}

func (c *Cache) evictForLocked(incoming int64) []string {
	var evicted []string
	for elem := c.lru.Back(); elem != nil && (incoming > c.maxBytes-c.totalBytes || c.lru.Len()+c.pendingItems >= c.maxItems); {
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
