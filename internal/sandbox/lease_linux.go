package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/cyril/HsOJ_judger/internal/safefile"
	"golang.org/x/sys/unix"
)

// Box identities are global to isolate, so process-local channels alone cannot
// stop another worker from cleaning an active box. Locks survive crashes and
// are shared by all workers of the same OS identity, regardless of work root.
func lockBox(ctx context.Context, box int) (*os.File, error) {
	root := filepath.Join("/tmp", fmt.Sprintf("hsoj-isolate-locks-%d", os.Getuid()))
	if err := os.Mkdir(root, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return nil, errors.New("unsafe isolate lock directory")
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || int(stat.Uid) != os.Getuid() {
		return nil, errors.New("isolate lock directory belongs to another identity")
	}
	f, err := safefile.OpenFile(filepath.Join(root, fmt.Sprintf("%d.lock", box)), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			_ = f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func unlockBox(f *os.File) {
	if f != nil {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		_ = f.Close()
	}
}
