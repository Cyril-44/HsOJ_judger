package stream

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func TestRedisConsumerReceivesRankedAdmissions(t *testing.T) {
	binary, err := exec.LookPath("redis-server")
	if err != nil {
		t.Skip("redis-server is unavailable")
	}
	root, err := os.MkdirTemp("/tmp", "hsoj-ranked-stream-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	socket := filepath.Join(root, "redis.sock")
	cmd := exec.Command(binary, "--port", "0", "--unixsocket", socket, "--unixsocketperm", "700", "--save", "", "--appendonly", "no")
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LANG=C"}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	client := redis.NewClient(&redis.Options{Network: "unix", Addr: socket, ContextTimeoutEnabled: true})
	t.Cleanup(func() { _ = client.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for client.Ping(ctx).Err() != nil {
		select {
		case <-ctx.Done():
			t.Fatal("isolated redis failed to start")
		case <-time.After(20 * time.Millisecond):
		}
	}

	const streamName, group = "ranked:jobs", "workers"
	if err := client.XGroupCreateMkStream(ctx, streamName, group, "0-0").Err(); err != nil {
		t.Fatal(err)
	}
	// A missing payload is stale and must not prevent the lowest-score job
	// (highest priority) from being claimed.
	if err := client.ZAdd(ctx, streamName+":ready", redis.Z{Score: 0, Member: "stale"}, redis.Z{Score: 100, Member: "low"}, redis.Z{Score: 900, Member: "high"}).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.HSet(ctx, streamName+":payloads",
		"low", `{"job_id": "low"}`,
		"high", `{"job_id":"high"}`,
	).Err(); err != nil {
		t.Fatal(err)
	}
	consumer := &RedisConsumer{Client: client, Stream: streamName, Group: group, Consumer: "worker-1"}
	for _, want := range []string{"low", "high"} {
		message, err := consumer.Receive(ctx)
		if err != nil {
			t.Fatal(err)
		}
		job, err := ParseJob(message)
		if err != nil {
			t.Fatal(err)
		}
		if job.JobID != want {
			t.Fatalf("received job %q, want %q", job.JobID, want)
		}
		entries, err := client.XRange(ctx, streamName, message.ID, message.ID).Result()
		if err != nil || len(entries) != 1 {
			t.Fatalf("read claimed stream entry: %v (entries=%d)", err, len(entries))
		}
		fields := entries[0].Values
		if len(fields) != 3 || fields["message_type"] != "judge.job" || fields["admission_id"] != want {
			t.Fatalf("unexpected ranked job fields: %v", fields)
		}
		if got := fields["payload"]; got != map[string]string{"low": `{"job_id": "low"}`, "high": `{"job_id":"high"}`}[want] {
			t.Fatalf("payload bytes changed for %s: %q", want, got)
		}
	}
	if n, err := client.ZCard(ctx, streamName+":ready").Result(); err != nil || n != 0 {
		t.Fatalf("ready queue has %d members after claims (err %v)", n, err)
	}
	if err := client.ZAdd(ctx, streamName+":ready", redis.Z{Score: 0, Member: "orphan"}).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.HSet(ctx, streamName+":payloads", "orphan", `{"job_id":"orphan"}`).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.XAdd(ctx, &redis.XAddArgs{Stream: streamName, Values: map[string]any{
		"message_type": "judge.job", "admission_id": "orphan", "payload": `{"job_id":"orphan"}`,
	}}).Err(); err != nil {
		t.Fatal(err)
	}
	message, err := consumer.Receive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	job, err := ParseJob(message)
	if err != nil || job.JobID != "orphan" {
		t.Fatalf("recovered message = %q, %v", job.JobID, err)
	}
	if exists, err := client.HExists(ctx, streamName+":payloads", "orphan").Result(); err != nil || exists {
		t.Fatalf("recovered admission payload remains (exists=%t, err=%v)", exists, err)
	}
}
