package object

import (
	"context"
	"fmt"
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
	// Transport timeouts keep a stalled object store from wedging a worker.
	GetTimeout time.Duration

	mu      sync.Mutex
	clients map[string]*minio.Client
}

func (m *MinioLoader) Kind() string { return judge.StorageMinio }

func (m *MinioLoader) client(storage judge.StorageSpec) (*minio.Client, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.clients == nil {
		m.clients = make(map[string]*minio.Client)
	}
	key := storage.Endpoint + "|" + storage.Bucket + "|" + fmt.Sprint(storage.UseSSL)
	if client, ok := m.clients[key]; ok {
		return client, nil
	}
	region := m.Region
	if region == "" {
		region = "us-east-1"
	}
	client, err := minio.New(storage.Endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(m.AccessKey, m.SecretKey, ""),
		Secure: storage.UseSSL,
		Region: region,
	})
	if err != nil {
		return nil, fmt.Errorf("storage client for %s: %w", storage.Endpoint, err)
	}
	m.clients[key] = client
	return client, nil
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
