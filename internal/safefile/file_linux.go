// Package safefile handles files crossing from an untrusted workspace to the
// host. Checking a pathname before opening it is insufficient: symlinks can
// redirect reads, and opening a FIFO can block the worker before stat returns.
package safefile

import (
	"errors"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// Open rejects symlinks in every path component, special files and hard links.
// Linux openat2 is required; unsupported kernels fail closed.
func Open(path string) (*os.File, error) {
	return OpenFile(path, os.O_RDONLY, 0)
}

func OpenFile(path string, flags int, mode os.FileMode) (*os.File, error) {
	truncate := flags&os.O_TRUNC != 0
	flags &^= os.O_TRUNC
	how := &unix.OpenHow{
		Flags:   uint64(flags | unix.O_CLOEXEC | unix.O_NONBLOCK | unix.O_NOFOLLOW),
		Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	}
	if flags&os.O_CREATE != 0 {
		how.Mode = uint64(mode.Perm())
	}
	fd, err := unix.Openat2(unix.AT_FDCWD, path, how)
	if err != nil {
		return nil, &os.PathError{Op: "secure open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Nlink != 1 {
		_ = f.Close()
		return nil, errors.New("workspace file must be a regular file with one link")
	}
	if truncate {
		if err := f.Truncate(0); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	return f, nil
}

func ReadLimit(path string, limit int64) ([]byte, error) {
	f, err := Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, limit))
}
