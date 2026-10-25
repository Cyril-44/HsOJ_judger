package executor

import (
	"io"
	"os"
	"strings"

	"github.com/cyril/HsOJ_judger/internal/judge"
)

// streamCapture records the complete stream in the existing forwarding goroutine.
// Sandbox output limits apply to the stream. Disabled recording uses the pipe
// directly, allocating no capture buffer and creating no capture files.
type streamCapture struct {
	pipe    *os.File
	data    []byte
	bytes   int64
	enabled bool
}

func newStreamCapture(pipe *os.File, enabled bool) *streamCapture {
	return &streamCapture{pipe: pipe, enabled: enabled}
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
	c.data = append(c.data, p[:n]...)
	return n, err
}
func (c *streamCapture) Close() error { return c.pipe.Close() }
func (c *streamCapture) text() (string, bool) {
	return strings.ToValidUTF8(string(c.data), "\uFFFD"), false
}
func recordsInteraction(test judge.TestCase) bool {
	return test.RecordInteraction == nil || *test.RecordInteraction
}
