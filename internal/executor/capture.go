package executor

import (
	"io"
	"os"

	"github.com/cyril/HsOJ_judger/internal/judge"
)

// streamCapture forwards bytes unchanged while spooling them to a private file.
// It deliberately never retains transcript bytes in the worker heap.
type streamCapture struct {
	pipe        *os.File
	file        *os.File
	path        string
	bytes       int64
	err         error
	enabled     bool
	closed      bool
	recordLimit int64
}

func newStreamCaptureAt(pipe *os.File, enabled bool, path string) (*streamCapture, error) {
	if !enabled {
		return &streamCapture{pipe: pipe}, nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	return &streamCapture{pipe: pipe, file: f, path: path, enabled: true, recordLimit: 1024}, nil
}

func (c *streamCapture) writer() io.WriteCloser {
	if !c.enabled {
		return c.pipe
	}
	return c
}
func (c *streamCapture) Write(p []byte) (int, error) {
	n, err := c.pipe.Write(p)
	c.bytes += int64(n)
	if c.file != nil && n > 0 && c.bytes-int64(n) < c.recordLimit {
		keep := int(c.recordLimit - (c.bytes - int64(n)))
		if keep > n {
			keep = n
		}
		written, fileErr := c.file.Write(p[:keep])
		if fileErr == nil && written != keep {
			fileErr = io.ErrShortWrite
		}
		if fileErr != nil && c.err == nil {
			// Preserve live protocol flow. Report the storage error after the
			// process group finishes instead of changing contestant behavior.
			c.err = fileErr
		}
	}
	return n, err
}
func (c *streamCapture) Close() error {
	if c.closed {
		return c.err
	}
	c.closed = true
	pipeErr := c.pipe.Close()
	if c.file != nil {
		if err := c.file.Close(); c.err == nil {
			c.err = err
		}
	}
	if pipeErr != nil {
		return pipeErr
	}
	return c.err
}
func (c *streamCapture) cleanup() {
	if c.file != nil {
		_ = c.file.Close()
	}
	if c.path != "" {
		_ = os.Remove(c.path)
	}
}
func recordsInteraction(test judge.TestCase) bool {
	return test.RecordInteraction == nil || *test.RecordInteraction
}
