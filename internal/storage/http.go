package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// HTTPStore fetches only short-lived, explicitly supplied MinIO presigned URLs.
// It never resolves object names or accepts credentials from a job.
type HTTPStore struct {
	Client       *http.Client
	AllowedHosts map[string]bool
	MaxBytes     int64
}

func (s HTTPStore) GetURL(ctx context.Context, rawURL string) (io.ReadCloser, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, errors.New("artifact URL must be an HTTPS presigned URL")
	}
	if len(s.AllowedHosts) > 0 && !s.AllowedHosts[strings.ToLower(u.Hostname())] {
		return nil, fmt.Errorf("artifact host %q is not allowed", u.Hostname())
	}
	client := s.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		resp.Body.Close()
		return nil, fmt.Errorf("artifact download returned HTTP %s", resp.Status)
	}
	if s.MaxBytes > 0 {
		resp.Body = io.NopCloser(io.LimitReader(resp.Body, s.MaxBytes+1))
	}
	return resp.Body, nil
}
