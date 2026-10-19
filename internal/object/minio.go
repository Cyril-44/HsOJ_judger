package object

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/cyril/HsOJ_judger/internal/judge"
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
