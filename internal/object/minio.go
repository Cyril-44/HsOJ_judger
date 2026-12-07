package object

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/safefile"
	"github.com/google/uuid"
)

// MinioLoader fetches file-table objects over the S3 API. Credentials are
// injected through the worker environment; jobs carry only the non-secret
// endpoint/bucket pointer.
type MinioLoader struct {
	AccessKey string
	SecretKey string
	Region    string
	// Storage is pinned by the operator, never selected by a queue message.
	Storage judge.StorageSpec
	// Transport timeouts keep a stalled object store from wedging a worker.
	GetTimeout time.Duration

	mu       sync.Mutex
	instance *minio.Client
}

// MinioArtifactStore writes bounded worker output to a dedicated private bucket.
type MinioArtifactStore struct {
	AccessKey  string
	SecretKey  string
	Region     string
	Endpoint   string
	Bucket     string
	UseSSL     bool
	PutTimeout time.Duration
	mu         sync.Mutex
	instance   *minio.Client
}

func (m *MinioArtifactStore) Store(ctx context.Context, job judge.Job, caseID, kind, path string) (*judge.ArtifactRef, error) {
	if !validArtifactKind(kind) || !safeArtifactIdentity(job, caseID, kind) {
		return nil, errors.New("invalid artifact identity or kind")
	}
	f, err := safefile.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil {
		return nil, err
	}
	maxBytes := judge.MaxObjectBytes
	if kind == "compileOutput" {
		maxBytes = judge.MaxCompileOutputBytes
	}
	if !before.Mode().IsRegular() || before.Size() < 0 || before.Size() > maxBytes {
		return nil, errors.New("artifact size is outside the allowed range")
	}
	size := before.Size()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, size+1))
	if err != nil {
		return nil, err
	}
	after, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if n != size || after.Size() != size || !after.ModTime().Equal(before.ModTime()) {
		return nil, errors.New("artifact changed while hashing")
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	client, err := m.client()
	if err != nil {
		return nil, err
	}
	timeout := m.PutTimeout
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	putCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	id := uuid.NewString()
	metadata := map[string]string{"hsoj-job-id": job.JobID, "hsoj-run-id": job.RunID,
		"hsoj-attempt": strconv.Itoa(job.Attempt), "hsoj-kind": kind,
		"hsoj-sha256": hex.EncodeToString(h.Sum(nil))}
	if caseID != "" && kind != "compileOutput" {
		metadata["hsoj-case-id"] = caseID
	}
	_, err = client.PutObject(putCtx, m.Bucket, id, f, size, minio.PutObjectOptions{
		ContentType: "application/octet-stream", UserMetadata: metadata, PartSize: 8 << 20, NumThreads: 2,
	})
	if err != nil {
		return nil, fmt.Errorf("upload artifact: %w", err)
	}
	return &judge.ArtifactRef{ID: id, Bytes: size, SHA256: hex.EncodeToString(h.Sum(nil))}, nil
}

func (m *MinioArtifactStore) client() (*minio.Client, error) {
	if m.Endpoint == "" || m.Bucket == "" || m.AccessKey == "" || m.SecretKey == "" {
		return nil, errors.New("artifact storage is not configured")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.instance != nil {
		return m.instance, nil
	}
	region := m.Region
	if region == "" {
		region = "us-east-1"
	}
	transport, err := minio.DefaultTransport(m.UseSSL)
	if err != nil {
		return nil, err
	}
	transport.Proxy = nil
	scheme := "http"
	if m.UseSSL {
		scheme = "https"
	}
	c, err := minio.New(m.Endpoint, &minio.Options{Creds: credentials.NewStaticV4(m.AccessKey, m.SecretKey, ""), Secure: m.UseSSL, Region: region,
		Transport: pinnedTransport{base: transport, endpoint: m.Endpoint, scheme: scheme}})
	if err != nil {
		return nil, err
	}
	m.instance = c
	return c, nil
}

func validArtifactKind(kind string) bool {
	switch kind {
	case "output", "feed", "stageAOutput", "stderr", "checkerOutput", "compileOutput":
		return true
	}
	return false
}

func safeArtifactIdentity(job judge.Job, caseID, kind string) bool {
	if !artifactIDPattern.MatchString(job.JobID) || !artifactIDPattern.MatchString(job.RunID) || job.Attempt <= 0 {
		return false
	}
	if kind == "compileOutput" {
		return caseID == ""
	}
	return artifactIDPattern.MatchString(caseID)
}

var artifactIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

func (m *MinioLoader) Kind() string { return judge.StorageMinio }

func (m *MinioLoader) client(storage judge.StorageSpec) (*minio.Client, error) {
	if m.Storage.Kind != judge.StorageMinio || m.Storage.Endpoint == "" || m.Storage.Bucket == "" || storage != m.Storage {
		return nil, errors.New("job storage does not match worker storage")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.instance != nil {
		return m.instance, nil
	}
	region := m.Region
	if region == "" {
		region = "us-east-1"
	}
	transport, err := minio.DefaultTransport(storage.UseSSL)
	if err != nil {
		return nil, err
	}
	// Private storage connections must not inherit ambient HTTP proxies.
	transport.Proxy = nil
	scheme := "http"
	if storage.UseSSL {
		scheme = "https"
	}
	client, err := minio.New(storage.Endpoint, &minio.Options{
		Creds:     credentials.NewStaticV4(m.AccessKey, m.SecretKey, ""),
		Secure:    storage.UseSSL,
		Region:    region,
		Transport: pinnedTransport{base: transport, endpoint: storage.Endpoint, scheme: scheme},
	})
	if err != nil {
		return nil, fmt.Errorf("storage client for %s: %w", storage.Endpoint, err)
	}
	m.instance = client
	return client, nil
}

type pinnedTransport struct {
	base             http.RoundTripper
	endpoint, scheme string
}

func (t pinnedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != t.endpoint || req.URL.Scheme != t.scheme || req.URL.User != nil {
		return nil, errors.New("storage request left configured endpoint")
	}
	return t.base.RoundTrip(req)
}

func (m *MinioLoader) Load(ctx context.Context, storage judge.StorageSpec, entry judge.FileEntry, destination string) error {
	client, err := m.client(storage)
	if err != nil {
		return err
	}
	timeout := m.GetTimeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	getCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	object, err := client.GetObject(getCtx, storage.Bucket, entry.ObjectKey, minio.GetObjectOptions{})
	if err != nil {
		return fmt.Errorf("object %s request failed: %w", shortObject(entry), err)
	}
	defer object.Close()
	if err := materialize(getCtx, object, entry, destination); err != nil {
		return fmt.Errorf("object %s: %w", shortObject(entry), err)
	}
	return nil
}

// shortObject identifies a failed fetch by table id, never by content.
func shortObject(entry judge.FileEntry) string {
	if len(entry.ID) <= 12 {
		return entry.ID
	}
	return entry.ID[:12]
}
