package object

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cyril/HsOJ_judger/internal/judge"
)

type countingLoader struct {
	mu      sync.Mutex
	objects map[string][]byte
	loads   atomic.Int64
	gate    <-chan struct{}
}

func (c *countingLoader) Kind() string { return judge.StorageMinio }

func (c *countingLoader) put(id string, data []byte) judge.FileEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.objects == nil {
		c.objects = make(map[string][]byte)
	}
	c.objects[id] = append([]byte(nil), data...)
	sum := sha256.Sum256(data)
	return judge.FileEntry{
		ID:        id,
		Kind:      judge.FileInput,
		ObjectKey: id,
		SHA256:    hex.EncodeToString(sum[:]),
		Bytes:     int64(len(data)),
	}
}

func (c *countingLoader) Load(ctx context.Context, _ judge.StorageSpec, entry judge.FileEntry, destination string) error {
	c.loads.Add(1)
	if c.gate != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.gate:
		}
	}
	c.mu.Lock()
	data, ok := c.objects[entry.ID]
	c.mu.Unlock()
	if !ok {
		return ErrPath
	}
	return materialize(ctx, bytes.NewReader(data), entry, destination)
}

func TestCacheReusesReadOnlyBlobsAndSingleflightsConcurrentLoads(t *testing.T) {
	gate := make(chan struct{})
	loader := &countingLoader{gate: gate}
	entry := loader.put("00000000-0000-4000-8000-000000000001", []byte("batch test input payload\n"))
	reg := NewRegistry(loader)
	cache, err := NewCache(filepath.Join(t.TempDir(), "object-cache"), 1024, 8)
	if err != nil {
		t.Fatal(err)
	}

	const callers = 8
	var wg sync.WaitGroup
	paths := make([]string, callers)
	releases := make([]func(), callers)
	errs := make([]error, callers)
	for i := range callers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			paths[i], releases[i], errs[i] = cache.Acquire(context.Background(), reg, storage(), entry)
		}(i)
	}
	close(gate)
	wg.Wait()

	for i := range callers {
		if errs[i] != nil {
			t.Fatalf("caller %d error: %v", i, errs[i])
		}
		if paths[i] != paths[0] {
			t.Fatalf("caller %d path %q != %q", i, paths[i], paths[0])
		}
		info, err := os.Stat(paths[i])
		if err != nil || info.Mode().Perm() != 0444 {
			t.Fatalf("cached file mode = %v, err = %v; want 0444", info.Mode().Perm(), err)
		}
		releases[i]()
	}
	if got := loader.loads.Load(); got != 1 {
		t.Fatalf("concurrent loads = %d, want 1", got)
	}

	// Subsequent job hits cache without another transfer.
	loader.gate = nil
	p2, rel2, err := cache.Acquire(context.Background(), reg, storage(), entry)
	if err != nil {
		t.Fatal(err)
	}
	defer rel2()
	if p2 != paths[0] || loader.loads.Load() != 1 {
		t.Fatalf("cache miss on repeat acquire: path=%q loads=%d", p2, loader.loads.Load())
	}
}

func TestCacheEvictsUnpinnedLRUAndProtectsPinnedAndOversizedBlobs(t *testing.T) {
	loader := &countingLoader{}
	e1 := loader.put("00000000-0000-4000-8000-000000000011", bytes.Repeat([]byte("a"), 40))
	e2 := loader.put("00000000-0000-4000-8000-000000000012", bytes.Repeat([]byte("b"), 40))
	e3 := loader.put("00000000-0000-4000-8000-000000000013", bytes.Repeat([]byte("c"), 40))
	huge := loader.put("00000000-0000-4000-8000-000000000014", bytes.Repeat([]byte("h"), 200))
	reg := NewRegistry(loader)

	cache, err := NewCache(filepath.Join(t.TempDir(), "object-cache"), 90, 4)
	if err != nil {
		t.Fatal(err)
	}

	// Pin e1, cache+release e2, then acquire e3 -> e2 (unpinned) must be evicted while pinned e1 survives.
	p1, rel1, err := cache.Acquire(context.Background(), reg, storage(), e1)
	if err != nil {
		t.Fatal(err)
	}
	p2, rel2, err := cache.Acquire(context.Background(), reg, storage(), e2)
	if err != nil {
		t.Fatal(err)
	}
	rel2()

	p3, rel3, err := cache.Acquire(context.Background(), reg, storage(), e3)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p1); err != nil {
		t.Fatalf("pinned entry e1 disappeared while active: %v", err)
	}
	if _, err := os.Stat(p2); !os.IsNotExist(err) {
		t.Fatalf("unpinned LRU entry e2 was not evicted: err=%v", err)
	}

	// Oversized blob (> maxBytes) falls back to ephemeral read-only file and cleans up on release.
	pHuge, relHuge, err := cache.Acquire(context.Background(), reg, storage(), huge)
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(pHuge); err != nil || len(data) != 200 {
		t.Fatalf("read oversized blob: len=%d err=%v", len(data), err)
	}
	relHuge()
	if _, err := os.Stat(pHuge); !os.IsNotExist(err) {
		t.Fatalf("ephemeral oversized blob was not removed on release: %v", err)
	}

	rel3()
	rel1()
	_ = p3
}

func TestClampCacheBytesRespectsFilesystemHeadroom(t *testing.T) {
	cases := []struct {
		name      string
		requested int64
		fsTotal   int64
		want      int64
	}{
		{name: "6 GiB tmpfs allows full 4 GiB cache", requested: DefaultCacheMaxBytes, fsTotal: 6 << 30, want: 4 << 30},
		{name: "2 GiB legacy tmpfs clamps safely to 1 GiB", requested: DefaultCacheMaxBytes, fsTotal: 2 << 30, want: 1 << 30},
		{name: "512 MiB tiny tmpfs leaves half free", requested: DefaultCacheMaxBytes, fsTotal: 512 << 20, want: 256 << 20},
		{name: "small explicit request stays untouched", requested: 90, fsTotal: 6 << 30, want: 90},
	}
	for _, tc := range cases {
		if got := clampCacheBytes(tc.requested, tc.fsTotal); got != tc.want {
			t.Errorf("%s: clampCacheBytes(%d, %d) = %d, want %d", tc.name, tc.requested, tc.fsTotal, got, tc.want)
		}
	}
}

func TestCacheChargesBeforeDownloadAndReleasesPendingReservations(t *testing.T) {
	gate := make(chan struct{})
	loader := &countingLoader{gate: gate}
	entry := loader.put("00000000-0000-4000-8000-000000000021", bytes.Repeat([]byte("a"), 64))
	reg := NewRegistry(loader)
	cache, err := NewCache(filepath.Join(t.TempDir(), "objects"), 80, 1)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, _, err := cache.Acquire(ctx, reg, storage(), entry); done <- err }()
	for loader.loads.Load() == 0 {
		if ctx.Err() != nil {
			t.Fatal(ctx.Err())
		}
		time.Sleep(time.Millisecond)
	}
	cache.mu.Lock()
	if cache.pendingBytes != 64 || cache.totalBytes != 64 || cache.pendingItems != 1 {
		t.Error("download was not reserved")
	}
	cache.mu.Unlock()
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if cache.pendingBytes != 0 || cache.totalBytes != 0 || cache.pendingItems != 0 || len(cache.inflight) != 0 {
		t.Fatal("cancel leaked reservation")
	}
	close(gate)
	cache.freeReserve = math.MaxInt64
	if _, _, err := cache.Acquire(context.Background(), reg, storage(), entry); err == nil || cache.totalBytes != 0 || loader.loads.Load() != 1 {
		t.Fatal("disk headroom check failed")
	}
}

func TestTemporaryCacheEntryIsSharedAndBounded(t *testing.T) {
	loader := &countingLoader{}
	entry := loader.put("00000000-0000-4000-8000-000000000022", bytes.Repeat([]byte("a"), 128))
	reg := NewRegistry(loader)
	c, err := NewCache(filepath.Join(t.TempDir(), "objects"), 64, 1)
	if err != nil {
		t.Fatal(err)
	}
	first, release, err := c.Acquire(context.Background(), reg, storage(), entry)
	if err != nil {
		t.Fatal(err)
	}
	second, release2, err := c.Acquire(context.Background(), reg, storage(), entry)
	if err != nil || second != first || loader.loads.Load() != 1 || c.temporaryBytes != 128 {
		t.Fatal("ephemeral file wasn't shared", err)
	}
	release()
	if _, err := os.Stat(first); err != nil {
		t.Fatal(err)
	}
	entry.Bytes = maxTemporaryBytes
	if _, _, err := c.Acquire(context.Background(), reg, storage(), entry); err == nil || loader.loads.Load() != 1 {
		t.Fatal("temporary capacity exceeded")
	}
	release2()
	if _, err := os.Stat(first); !os.IsNotExist(err) || c.temporaryBytes != 0 {
		t.Fatal("temporary data leaked")
	}
}
