package executor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/cyril/HsOJ_judger/internal/compiler"
	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/object"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
	"github.com/cyril/HsOJ_judger/internal/scheduler"
)

// fakeStore backs the "minio" adapter with an in-memory map for tests; it
// verifies digests exactly like the real loader.
type fakeStore struct {
	mu          sync.Mutex
	objects     map[string][]byte
	uploads     map[string]artifactUpload
	loads       atomic.Int64
	nextID      int
	artifactErr error
}

type artifactUpload struct{ caseID, kind string }

func (f *fakeStore) Store(_ context.Context, _ judge.Job, caseID, kind, path string) (*judge.ArtifactRef, error) {
	if f.artifactErr != nil {
		return nil, f.artifactErr
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(file)
	closeErr := file.Close()
	if readErr != nil {
		return nil, readErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	entry := f.put(data)
	f.mu.Lock()
	f.uploads[entry.ID] = artifactUpload{caseID: caseID, kind: kind}
	f.mu.Unlock()
	return &judge.ArtifactRef{ID: entry.ID, Bytes: entry.Bytes, SHA256: entry.SHA256}, nil
}

func (f *fakeStore) artifact(ref *judge.ArtifactRef) []byte {
	if ref == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]byte(nil), f.objects[ref.ID]...)
}

func (f *fakeStore) upload(ref *judge.ArtifactRef) artifactUpload {
	if ref == nil {
		return artifactUpload{}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.uploads[ref.ID]
}

func previewText(preview *judge.CaseArtifactPreview) string {
	if preview == nil {
		return ""
	}
	return preview.Preview
}

func newFakeStore() *fakeStore {
	return &fakeStore{objects: map[string][]byte{}, uploads: map[string]artifactUpload{}}
}

func (f *fakeStore) Kind() string { return judge.StorageMinio }

// put returns a unique-id entry even for identical contents, matching the
// API's one-uuid-per-upload behaviour.
func (f *fakeStore) put(content []byte) judge.FileEntry {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	id := uuidOf(fmt.Sprintf("%d\x00", f.nextID), content)
	f.objects[id] = append([]byte(nil), content...)
	sum := sha256.Sum256(content)
	return judge.FileEntry{
		ID: id, Kind: "unset", ObjectKey: id,
		SHA256: hex.EncodeToString(sum[:]), Bytes: int64(len(content)),
	}
}

func (f *fakeStore) corrupt(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if data, ok := f.objects[id]; ok {
		data[0] ^= 0xff
	}
}

func (f *fakeStore) Load(_ context.Context, _ judge.StorageSpec, entry judge.FileEntry, destination string) error {
	f.loads.Add(1)
	f.mu.Lock()
	data, ok := f.objects[entry.ID]
	f.mu.Unlock()
	if !ok {
		return object.ErrPath
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != entry.SHA256 {
		return object.ErrChecksum
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0700); err != nil {
		return err
	}
	return os.WriteFile(destination, data, 0644)
}

func uuidOf(nonce string, content []byte) string {
	sum := sha256.Sum256(append([]byte("uuid"+nonce), content...))
	hexed := hex.EncodeToString(sum[:16])
	// format as a canonical uuid so protocol validation accepts it
	return hexed[0:8] + "-" + hexed[8:12] + "-" + hexed[12:16] + "-" + hexed[16:20] + "-" + hexed[20:32]
}

// jobBuilder assembles a v3 job with its file table from a fake store.
type jobBuilder struct {
	store        *fakeStore
	submissionID string
	job          judge.Job
}

func newJobBuilder(problemType, language string) *jobBuilder {
	return &jobBuilder{
		store: newFakeStore(),
		job: judge.Job{
			JobID: "job", SubmissionID: "submission", RunID: "run", Attempt: 1,
			ProblemID: "problem", ProblemType: problemType, Language: language,
			Storage: judge.StorageSpec{Kind: judge.StorageMinio, Endpoint: "objects.test:9000", Bucket: "hs-oj"},
		},
	}
}

// addFile appends an entry with the given kind and returns its id.
func (b *jobBuilder) addFile(kind string, content []byte) string {
	entry := b.store.put(content)
	entry.Kind = kind
	b.job.Files = append(b.job.Files, entry)
	return entry.ID
}

func (b *jobBuilder) source(content []byte) { b.addSource(judge.RoleMain, content) }

func (b *jobBuilder) addSource(role string, content []byte) {
	id := b.addFile(judge.FileSource, content)
	if b.job.ProblemType == judge.ProblemOutputOnly {
		b.submissionID = id
		return
	}
	b.job.Sources = append(b.job.Sources, judge.SourceSpec{Role: role, FileID: id})
}

func (b *jobBuilder) testCase(caseID, input, answer string) {
	test := judge.TestCase{CaseID: caseID, Submission: b.submissionID}
	if input != "" {
		test.Input = b.addFile(judge.FileInput, []byte(input))
	}
	if answer != "" {
		test.Answer = b.addFile(judge.FileAnswer, []byte(answer))
	}
	b.job.Tests = append(b.job.Tests, test)
}

func (b *jobBuilder) job2() judge.Job { return b.job }

func runRequest(t *testing.T, job judge.Job, store *fakeStore) judge.JobResult {
	t.Helper()
	return DefaultRegistry().executors[job.ProblemType].Execute(context.Background(), testRequest(t, job, store))
}
func testRequest(t *testing.T, job judge.Job, store *fakeStore) Request {
	t.Helper()
	local := sandbox.LocalRunner{AllowInsecure: true}
	request := Request{
		Context: context.Background(), Job: job, WorkRoot: t.TempDir(),
		Artifacts: store,
		Loader:    object.NewRegistry(store), Files: NewFileStore(job, object.NewRegistry(store), t.TempDir()),
		Compiler: compiler.FileService{
			Runner: local, Languages: map[string]compiler.Language{
				"python": {Name: "Python", Extension: ".py", Run: []string{"python3", "{source}"}, Interpreted: true},
				"cpp":    {Name: "C++", Extension: ".cpp", Compile: []string{"/usr/bin/g++", "-std=c++17", "-O2", "-pipe", "-o", "{output}", "{source}"}, Run: []string{"{binary}"}},
			},
		},
		Runner: local, GroupRunner: local, Allocator: scheduler.NewCPUAllocator([]int{0}),
		TestlibDir: testlibDirForTest(), TestlibSHA: testlibSHAForTest(),
	}
	// the FileStore root must live inside the request work tree for isolation
	request.Files = NewFileStore(job, object.NewRegistry(store), request.WorkRoot)
	return request
}

func testlibDirForTest() string {
	if dir, err := filepath.Abs("../../assets/testlib"); err == nil {
		return dir
	}
	return "assets/testlib"
}

func testlibSHAForTest() string {
	data, err := os.ReadFile(filepath.Join(testlibDirForTest(), "testlib.h"))
	if err != nil {
		return "unknown"
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
