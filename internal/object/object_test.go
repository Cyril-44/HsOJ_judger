package object

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cyril/HsOJ_judger/internal/judge"
)

const zeroSHA = "0000000000000000000000000000000000000000000000000000000000000000"

// fakeLoader hands fixed bytes to materialize, which is where the digest and
// size enforcement under test lives.
type fakeLoader struct {
	data []byte
}

func (fakeLoader) Kind() string { return judge.StorageMinio }

func (f fakeLoader) Load(_ context.Context, _ judge.StorageSpec, entry judge.FileEntry, destination string) error {
	return materialize(context.Background(), strings.NewReader(string(f.data)), entry, destination)
}

func entryFor(data []byte) judge.FileEntry {
	sum := sha256.Sum256(data)
	return judge.FileEntry{ID: "00000000-0000-4000-8000-000000000000", Kind: judge.FileInput,
		ObjectKey: "testdata/x", SHA256: hex.EncodeToString(sum[:]), Bytes: int64(len(data))}
}

func storage() judge.StorageSpec {
	return judge.StorageSpec{Kind: judge.StorageMinio, Endpoint: "objects.test:9000", Bucket: "hs-oj"}
}

func TestLoadVerifiesChecksum(t *testing.T) {
	data := []byte("hello")
	entry := entryFor(data)
	registry := NewRegistry(fakeLoader{data})
	destination := filepath.Join(t.TempDir(), "staged")
	if err := registry.Load(context.Background(), storage(), entry, destination); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(destination)
	if err != nil || string(got) != "hello" {
		t.Fatalf("staged=%q err=%v", got, err)
	}
	entry.SHA256 = zeroSHA
	if err := registry.Load(context.Background(), storage(), entry, destination+"2"); !errors.Is(err, ErrChecksum) {
		t.Fatalf("checksum mismatch not reported: %v", err)
	}
}

func TestLoadRejectsSizeMismatch(t *testing.T) {
	data := []byte("hello")
	entry := entryFor(data)
	entry.Bytes = 99
	registry := NewRegistry(fakeLoader{data})
	if err := registry.Load(context.Background(), storage(), entry, filepath.Join(t.TempDir(), "staged")); !errors.Is(err, ErrSize) {
		t.Fatalf("size mismatch not reported: %v", err)
	}
}

func TestLoadRejectsUnsafeDestination(t *testing.T) {
	data := []byte("hello")
	registry := NewRegistry(fakeLoader{data})
	entry := entryFor(data)
	if err := registry.Load(context.Background(), storage(), entry, "relative/path"); err == nil {
		t.Fatal("relative destination was accepted")
	}
}

func TestRegistryRejectsUnknownAdapter(t *testing.T) {
	registry := NewRegistry(fakeLoader{})
	storage := storage()
	storage.Kind = "carrier-pigeon"
	if err := registry.Load(context.Background(), storage, entryFor([]byte("x")), filepath.Join(t.TempDir(), "x")); err == nil {
		t.Fatal("unknown adapter was accepted")
	}
}

func TestArtifactStoreStreams64MiBToPrivateS3(t *testing.T) {
	const objectSize = int64(64 << 20)
	var received int64
	var metadata http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Query().Has("uploads"):
			metadata = r.Header.Clone()
			w.Header().Set("Content-Type", "application/xml")
			key := strings.TrimPrefix(r.URL.Path, "/hsoj-judge-artifacts/")
			_, _ = fmt.Fprintf(w, `<InitiateMultipartUploadResult><Bucket>hsoj-judge-artifacts</Bucket><Key>%s</Key><UploadId>u1</UploadId></InitiateMultipartUploadResult>`, key)
		case r.Method == http.MethodPut && r.URL.Query().Has("partNumber"):
			n, err := io.Copy(io.Discard, r.Body)
			if err != nil {
				t.Errorf("read multipart part: %v", err)
			}
			received += n
			w.Header().Set("ETag", `"etag"`)
		case r.Method == http.MethodPost && r.URL.Query().Has("uploadId"):
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/xml")
			key := strings.TrimPrefix(r.URL.Path, "/hsoj-judge-artifacts/")
			_, _ = fmt.Fprintf(w, `<CompleteMultipartUploadResult><Location>%s/hsoj-judge-artifacts/%s</Location><Bucket>hsoj-judge-artifacts</Bucket><Key>%s</Key><ETag>"etag"</ETag></CompleteMultipartUploadResult>`, serverURL(r), key, key)
		default:
			t.Errorf("unexpected S3 request %s %s", r.Method, r.URL.String())
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	path := filepath.Join(t.TempDir(), "artifact")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.CopyN(f, zeroReader{}, objectSize); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	store := &MinioArtifactStore{AccessKey: "worker", SecretKey: "secret", Endpoint: strings.TrimPrefix(server.URL, "http://"),
		Bucket: "hsoj-judge-artifacts", PutTimeout: 30 * time.Second}
	job := judge.Job{JobID: "job-1", RunID: "run-1", Attempt: 2}
	ref, err := store.Store(context.Background(), job, "", "compileOutput", path)
	if err != nil {
		t.Fatal(err)
	}
	if ref.Bytes != objectSize || len(ref.SHA256) != 64 || received < objectSize || received > objectSize+(1<<20) {
		t.Fatalf("artifact ref=%+v received=%d", ref, received)
	}
	for name, want := range map[string]string{"hsoj-job-id": "job-1", "hsoj-run-id": "run-1", "hsoj-attempt": "2", "hsoj-case-id": "", "hsoj-kind": "compileOutput", "hsoj-sha256": ref.SHA256} {
		if got := metadata.Get("X-Amz-Meta-" + name); !strings.EqualFold(got, want) {
			t.Errorf("metadata %s=%q want %q", name, got, want)
		}
	}
}

func TestArtifactStoreUploadsZeroByteCompileDiagnostic(t *testing.T) {
	var gotBody []byte
	var gotHeader http.Header
	var gotLength int64
	var gotTransfer []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Query().Has("location") {
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/">us-east-1</LocationConstraint>`)
			return
		}
		if r.Method != http.MethodPut {
			t.Errorf("unexpected S3 request %s %s", r.Method, r.URL.String())
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		gotHeader = r.Header.Clone()
		gotLength, gotTransfer = r.ContentLength, r.TransferEncoding
		var err error
		gotBody, err = io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read zero-size upload: %v", err)
		}
		w.Header().Set("ETag", `"empty"`)
	}))
	defer server.Close()

	path := filepath.Join(t.TempDir(), "empty-output")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	store := &MinioArtifactStore{AccessKey: "worker", SecretKey: "secret", Endpoint: strings.TrimPrefix(server.URL, "http://"), Bucket: "hsoj-judge-artifacts"}
	ref, err := store.Store(context.Background(), judge.Job{JobID: "job-1", RunID: "run-1", Attempt: 1}, "", "compileOutput", path)
	if err != nil {
		t.Fatal(err)
	}
	if ref.Bytes != 0 || ref.SHA256 != hex.EncodeToString(sha256.New().Sum(nil)) ||
		!strings.HasPrefix(string(gotBody), "0;chunk-signature=") || !strings.HasSuffix(string(gotBody), "\r\n\r\n") ||
		gotLength != -1 || len(gotTransfer) != 1 || gotTransfer[0] != "chunked" {
		t.Fatalf("invalid zero-byte signed upload ref=%+v body=%q content_length=%d transfer=%v headers=%v", ref, gotBody, gotLength, gotTransfer, gotHeader)
	}
	if gotHeader.Get("X-Amz-Meta-Hsoj-Kind") != "compileOutput" || gotHeader.Get("X-Amz-Meta-Hsoj-Sha256") != ref.SHA256 {
		t.Fatalf("zero-byte upload metadata missing: %v", gotHeader)
	}
}

func TestArtifactStoreRequiresKindSpecificCaseIdentity(t *testing.T) {
	store := &MinioArtifactStore{}
	job := judge.Job{JobID: "job-1", RunID: "run-1", Attempt: 1}
	for _, input := range []struct{ caseID, kind string }{
		{"", "output"}, {"case-1", "output"}, {"", "feed"}, {"", "stageAOutput"}, {"", "stderr"}, {"", "checkerOutput"}, {"case-1", "compileOutput"}, {"case-1", "unknown"},
	} {
		if _, err := store.Store(context.Background(), job, input.caseID, input.kind, "/does/not/matter"); err == nil {
			t.Errorf("accepted caseID=%q kind=%q", input.caseID, input.kind)
		}
	}
	if !safeArtifactIdentity(job, "", "compileOutput") || validArtifactKind("output") || validArtifactKind("feed") || validArtifactKind("checkerOutput") {
		t.Fatal("artifact store must accept only compile diagnostics")
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

func serverURL(r *http.Request) string { return "http://" + r.Host }
