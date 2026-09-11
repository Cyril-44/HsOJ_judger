// Package object materializes protocol objects into a per-run private
// directory. Object bytes never become command arguments and never appear in logs.
package object

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/cyril/HsOJ_judger/internal/judge"
)

var (
	ErrChecksum = errors.New("object checksum mismatch")
	ErrSize     = errors.New("object size mismatch")
	ErrPath     = errors.New("unsafe object path")
)

type Loader interface {
	Kind() string
	Load(ctx context.Context, transfer judge.TransferSpec, ref judge.ObjectRef, destination string) error
}

// Registry chooses a transfer adapter without leaking path or HTTP details into executors.
type Registry struct {
	Loaders map[string]Loader
}

func NewRegistry(items ...Loader) Registry {
	r := Registry{Loaders: make(map[string]Loader, len(items))}
	for _, item := range items {
		if item != nil {
			r.Loaders[item.Kind()] = item
		}
	}
	return r
}

func (r Registry) Load(ctx context.Context, transfer judge.TransferSpec, ref judge.ObjectRef, destination string) error {
	loader, ok := r.Loaders[transfer.Kind]
	if !ok {
		return fmt.Errorf("object transfer adapter %q is not configured", transfer.Kind)
	}
	expected := judge.ObjectTempFile
	switch transfer.Kind {
	case judge.TransferHTTPDownload:
		expected = judge.ObjectHTTP
	case judge.TransferRemoteAdapter:
		expected = judge.ObjectRemote
	}
	if ref.TransferKind != expected {
		return fmt.Errorf("object transfer_kind %q does not match adapter %q", ref.TransferKind, transfer.Kind)
	}
	return loader.Load(ctx, transfer, ref, destination)
}

type TempDirectoryLoader struct{}

func (TempDirectoryLoader) Kind() string { return judge.TransferTempDirectory }

func (TempDirectoryLoader) Load(ctx context.Context, transfer judge.TransferSpec, ref judge.ObjectRef, destination string) error {
	// ResolveTempObject performs both the protocol's root restriction and a
	// symlink-free component walk before the file is opened.
	submissionID, revisionNo, rootErr := tempRootIdentity(transfer.RootPath)
	if rootErr != nil {
		return fmt.Errorf("%w: %v", ErrPath, rootErr)
	}
	_, err := (judge.Job{
		SubmissionID: submissionID,
		RevisionNo:   revisionNo,
		Transfer:     transfer,
	}).ResolveTempObject(ref)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrPath, err)
	}
	f, stat, err := openSecureUnderRoot(transfer.RootPath, ref.Path)
	if err != nil {
		return err
	}
	defer f.Close()
	if !stat.Mode().IsRegular() {
		return fmt.Errorf("%w: object is not a regular file", ErrPath)
	}
	if stat.Size() != ref.SizeBytes {
		return fmt.Errorf("%w: got %d want %d", ErrSize, stat.Size(), ref.SizeBytes)
	}
	beforeDigest, err := fileDigest(f, ref.SizeBytes)
	if err != nil {
		return err
	}
	if beforeDigest != ref.SHA256 {
		return ErrChecksum
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := materialize(ctx, f, ref, destination); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	afterDigest, err := fileDigest(f, ref.SizeBytes)
	if err != nil {
		return err
	}
	statAfter, err := f.Stat()
	if err != nil {
		return err
	}
	if !statAfter.Mode().IsRegular() || statAfter.Size() != ref.SizeBytes || afterDigest != ref.SHA256 {
		return ErrSize
	}
	return nil
}

type HTTPDownloader struct {
	Client       *http.Client
	AllowedHosts map[string]bool
	MaxBytes     int64
}

func (HTTPDownloader) Kind() string { return judge.TransferHTTPDownload }

func (h HTTPDownloader) Load(ctx context.Context, transfer judge.TransferSpec, ref judge.ObjectRef, destination string) error {
	if !judge.ValidRelativePath(ref.Path) {
		return fmt.Errorf("%w: unsafe HTTP object path", ErrPath)
	}
	base, err := url.Parse(transfer.BaseURL)
	if err != nil || base.Scheme != "https" || base.Host == "" {
		return fmt.Errorf("invalid HTTPS object base URL")
	}
	if len(h.AllowedHosts) == 0 {
		return errors.New("no HTTPS object hosts are allowed")
	}
	if !allowedObjectHost(base, h.AllowedHosts) {
		return fmt.Errorf("object host %q is not allowed", base.Hostname())
	}
	target := base.JoinPath(ref.Path)
	client := h.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	} else {
		copy := *client
		client = &copy
	}
	allowedHosts := h.AllowedHosts
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many object redirects")
		}
		if !allowedObjectHost(req.URL, allowedHosts) {
			return fmt.Errorf("object redirect host %q is not allowed", req.URL.Host)
		}
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("object download returned HTTP %s", resp.Status)
	}
	limit := ref.SizeBytes + 1
	maxBytes := h.MaxBytes
	if maxBytes <= 0 {
		maxBytes = judge.MaxObjectBytes
	}
	if limit <= 0 || limit > maxBytes+1 {
		limit = maxBytes + 1
	}
	resp.Body = io.NopCloser(io.LimitReader(resp.Body, limit))
	if err := materialize(ctx, resp.Body, ref, destination); err != nil {
		return err
	}
	if ref.SizeBytes > 0 && fileSize(destination) > ref.SizeBytes {
		return fmt.Errorf("%w: response exceeded expected size", ErrSize)
	}
	return nil
}

func materialize(ctx context.Context, source io.Reader, ref judge.ObjectRef, destination string) error {
	if err := validateDestination(destination); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0700); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(destination), ".object-*")
	if err != nil {
		return err
	}
	tempName := temp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = temp.Close()
			_ = os.Remove(tempName)
		}
	}()
	if err := temp.Chmod(0600); err != nil {
		return err
	}
	hash := sha256.New()
	readLimit := ref.SizeBytes + 1
	if readLimit <= 0 {
		readLimit = judge.MaxObjectBytes + 1
	}
	written, err := io.Copy(io.MultiWriter(temp, hash), io.LimitReader(source, readLimit))
	if err != nil {
		return err
	}
	if written != ref.SizeBytes {
		return fmt.Errorf("%w: got %d want %d", ErrSize, written, ref.SizeBytes)
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != ref.SHA256 {
		return ErrChecksum
	}
	if err := temp.Sync(); err != nil {
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	// Re-read the staged object after the transfer. This catches truncated or
	// concurrently modified sources and guarantees the sandbox sees verified bytes.
	verify, err := os.Open(tempName)
	if err != nil {
		return err
	}
	hash2 := sha256.New()
	size2, err := io.Copy(hash2, verify)
	closeErr := verify.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if size2 != ref.SizeBytes || hex.EncodeToString(hash2.Sum(nil)) != ref.SHA256 {
		return ErrChecksum
	}
	if err := os.Rename(tempName, destination); err != nil {
		return err
	}
	committed = true
	return os.Chmod(destination, 0644)
}

func openSecureUnderRoot(root, relative string) (*os.File, os.FileInfo, error) {
	parts := strings.Split(relative, "/")
	fd, err := syscall.Open(filepath.Clean(root), syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	for i, part := range parts {
		flags := syscall.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC
		if i < len(parts)-1 {
			flags |= syscall.O_DIRECTORY
		}
		next, openErr := syscall.Openat(fd, part, flags, 0)
		_ = syscall.Close(fd)
		if openErr != nil {
			return nil, nil, openErr
		}
		fd = next
	}
	f := os.NewFile(uintptr(fd), filepath.Join(root, relative))
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%w: object is a symlink", ErrPath)
	}
	return f, info, nil
}

func validateDestination(destination string) error {
	if destination == "" || !filepath.IsAbs(destination) || filepath.Clean(destination) != destination {
		return fmt.Errorf("destination must be an absolute cleaned path")
	}
	if strings.Contains(destination, "\x00") {
		return errors.New("destination contains NUL")
	}
	return nil
}

func tempRootIdentity(root string) (string, int64, error) {
	cleaned := filepath.Clean(root)
	parent := filepath.Dir(filepath.Dir(cleaned))
	if parent != "/tmp/problem" {
		return "", 0, errors.New("temp root is not /tmp/problem/<submission>/<revision>")
	}
	revision, err := strconv.ParseInt(filepath.Base(cleaned), 10, 64)
	if err != nil || revision < 0 {
		return "", 0, errors.New("invalid temp root revision")
	}
	return filepath.Base(filepath.Dir(cleaned)), revision, nil
}

func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return -1
	}
	return info.Size()
}

func allowedObjectHost(target *url.URL, allowed map[string]bool) bool {
	if target == nil || target.Scheme != "https" || target.Host == "" || target.User != nil {
		return false
	}
	host := strings.ToLower(target.Hostname())
	if host == "" {
		return false
	}
	port := target.Port()
	if port == "" || port == "443" {
		return allowed[host]
	}
	return allowed[host+":"+port]
}

func fileDigest(file *os.File, expectedSize int64) (string, error) {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	readLimit := expectedSize + 1
	if readLimit <= 0 {
		readLimit = judge.MaxObjectBytes + 1
	}
	sum := sha256.New()
	if _, err := io.Copy(sum, io.LimitReader(file, readLimit)); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}
