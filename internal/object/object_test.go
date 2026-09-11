package object

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/cyril/HsOJ_judger/internal/judge"
)

func TestTempDirectoryLoaderVerifiesChecksum(t *testing.T) {
	root, ref := fixture(t, []byte("hello"))
	destination := filepath.Join(t.TempDir(), "staged")
	registry := NewRegistry(TempDirectoryLoader{})
	if err := registry.Load(context.Background(), judge.TransferSpec{Kind: judge.TransferTempDirectory, RootPath: root}, ref, destination); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(destination)
	if err != nil || string(data) != "hello" {
		t.Fatalf("staged=%q err=%v", data, err)
	}
	ref.SHA256 = zeroSHA
	err = registry.Load(context.Background(), judge.TransferSpec{Kind: judge.TransferTempDirectory, RootPath: root}, ref, destination)
	if !errors.Is(err, ErrChecksum) {
		t.Fatalf("expected checksum error, got %v", err)
	}
}

func TestHTTPDownloaderAllowlistChecksRedirectSchemeAndPort(t *testing.T) {
	ref := judge.ObjectRef{
		TransferKind: judge.ObjectHTTP, Path: "object.txt",
		SHA256: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", SizeBytes: 0,
	}
	destination := filepath.Join(t.TempDir(), "object")
	transfer := judge.TransferSpec{Kind: judge.TransferHTTPDownload, BaseURL: "https://objects.example:8443/base"}
	downloader := HTTPDownloader{
		AllowedHosts: map[string]bool{"objects.example:8443": true},
		Client: &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusFound, Status: fmt.Sprintf("%d Found", http.StatusFound),
				Header: http.Header{"Location": []string{"http://objects.example/redirect"}},
				Body:   io.NopCloser(bytes.NewReader(nil)),
			}, nil
		})},
	}
	if err := downloader.Load(context.Background(), transfer, ref, destination); err == nil {
		t.Fatal("HTTP redirect was accepted")
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestTempDirectoryLoaderRejectsSymlinkEscape(t *testing.T) {
	root := filepath.Join(os.TempDir(), "problem", "submission", "1")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(filepath.Join(os.TempDir(), "problem", "submission"))
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(root, "source")); err != nil {
		t.Fatal(err)
	}
	_, ref := fixture(t, []byte("irrelevant"))
	ref.Path = "source"
	err := NewRegistry(TempDirectoryLoader{}).Load(context.Background(),
		judge.TransferSpec{Kind: judge.TransferTempDirectory, RootPath: root}, ref, filepath.Join(t.TempDir(), "out"))
	if !errors.Is(err, ErrPath) {
		t.Fatalf("expected path error, got %v", err)
	}
}

func fixture(t *testing.T, data []byte) (string, judge.ObjectRef) {
	t.Helper()
	root := filepath.Join(os.TempDir(), "problem", "submission", "1")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(os.TempDir(), "problem", "submission")) })
	path := filepath.Join(root, "source.txt")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return root, judge.ObjectRef{
		TransferKind: judge.ObjectTempFile, Path: "source.txt", SHA256: hex.EncodeToString(sum[:]),
		SizeBytes: int64(len(data)),
	}
}

const zeroSHA = "0000000000000000000000000000000000000000000000000000000000000000"
