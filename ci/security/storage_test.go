package security

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/object"
)

func TestObjectStorageCannotRedirectCredentialsOrSelectAnotherTarget(t *testing.T) {
	fixture := &objectFixture{}
	entry := fixture.entry(judge.FileInput, "verified input\n")
	var foreignHits atomic.Int32
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		foreignHits.Add(1)
		w.Write([]byte("foreign server"))
	}))
	defer foreign.Close()
	var pinnedHits atomic.Int32
	redirect := atomic.Bool{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pinnedHits.Add(1)
		if redirect.Load() {
			http.Redirect(w, r, foreign.URL+r.URL.Path, http.StatusTemporaryRedirect)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(entry.Bytes))
		w.Header().Set("ETag", `"fixture-etag"`)
		w.Header().Set("Last-Modified", "Mon, 01 Jan 2024 00:00:00 GMT")
		if r.Method != http.MethodHead {
			w.Write(fixture.data[entry.ID])
		}
	}))
	defer server.Close()
	pinned := judge.StorageSpec{Kind: judge.StorageMinio, Endpoint: strings.TrimPrefix(server.URL, "http://"), Bucket: "fixture"}
	loader := &object.MinioLoader{AccessKey: "fake-test-access", SecretKey: "fake-test-secret", Storage: pinned}
	for _, mutate := range []func(*judge.StorageSpec){
		func(s *judge.StorageSpec) { s.Endpoint = strings.TrimPrefix(foreign.URL, "http://") },
		func(s *judge.StorageSpec) { s.Bucket = "other-bucket" },
		func(s *judge.StorageSpec) { s.UseSSL = true },
	} {
		bad := pinned
		mutate(&bad)
		if err := loader.Load(context.Background(), bad, entry, filepath.Join(t.TempDir(), "object")); err == nil {
			t.Fatal("unpinned target accepted")
		}
	}
	if pinnedHits.Load() != 0 || foreignHits.Load() != 0 {
		t.Fatal("rejected target still received a request")
	}
	if err := loader.Load(context.Background(), pinned, entry, filepath.Join(t.TempDir(), "object")); err != nil {
		t.Fatalf("valid pinned transfer: %v", err)
	}
	redirect.Store(true)
	if err := loader.Load(context.Background(), pinned, entry, filepath.Join(t.TempDir(), "object")); err == nil {
		t.Fatal("redirect accepted")
	}
	if foreignHits.Load() != 0 {
		t.Fatal("storage credentials followed a redirect")
	}
}
