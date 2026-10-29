package security

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/object"
	judgeruntime "github.com/cyril/HsOJ_judger/internal/runtime"
	"github.com/cyril/HsOJ_judger/internal/stream"
	"github.com/redis/go-redis/v9"
)

func isolatedRedis(t *testing.T) *redis.Client {
	t.Helper()
	binary, err := exec.LookPath("redis-server")
	if err != nil {
		t.Fatal("security lease tests require redis-server")
	}
	root, err := os.MkdirTemp("/tmp", "hsoj-security-redis-")
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(root, "redis.sock")
	cmd := exec.Command(binary, "--port", "0", "--unixsocket", socket, "--unixsocketperm", "700", "--save", "", "--appendonly", "no")
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LANG=C"}
	if err := cmd.Start(); err != nil {
		os.RemoveAll(root)
		t.Fatal(err)
	}
	client := redis.NewClient(&redis.Options{Network: "unix", Addr: socket, ContextTimeoutEnabled: true})
	t.Cleanup(func() { client.Close(); cmd.Process.Kill(); cmd.Wait(); os.RemoveAll(root) })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		if err := client.Ping(ctx).Err(); err == nil {
			return client
		}
		select {
		case <-ctx.Done():
			t.Fatal("isolated redis failed to start")
		case <-time.After(20 * time.Millisecond):
		}
	}
}

type delayedObjects struct {
	fixture *objectFixture
	started chan struct{}
	once    sync.Once
}

func (d *delayedObjects) Kind() string { return judge.StorageMinio }
func (d *delayedObjects) Load(ctx context.Context, s judge.StorageSpec, e judge.FileEntry, path string) error {
	d.once.Do(func() { close(d.started) })
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(250 * time.Millisecond):
	}
	return d.fixture.Load(ctx, s, e, path)
}

func TestRedisLeasePreventsReclaimAndStopsWorkerAfterOwnershipIsLost(t *testing.T) {
	for _, lose := range []bool{false, true} {
		t.Run(map[bool]string{false: "active-renewal", true: "lost-owner"}[lose], func(t *testing.T) {
			client := isolatedRedis(t)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			const queue = "security:jobs"
			const group = "security-workers"
			if err := client.XGroupCreateMkStream(ctx, queue, group, "0-0").Err(); err != nil {
				t.Fatal(err)
			}
			fixture := &objectFixture{}
			source := fixture.entry(judge.FileSource, "42\n")
			answer := fixture.entry(judge.FileAnswer, "42\n")
			job := judge.Job{JobID: "lease-job", RunID: "lease-run", Attempt: 1, ProblemType: judge.ProblemOutputOnly, Storage: judge.StorageSpec{Kind: judge.StorageMinio, Endpoint: "fixture.test:9000", Bucket: "fixture"}, Files: []judge.FileEntry{source, answer}, Sources: []judge.SourceSpec{}, Tests: []judge.TestCase{{CaseID: "case", Answer: answer.ID, Submission: source.ID}}}
			payload, err := json.Marshal(job)
			if err != nil {
				t.Fatal(err)
			}
			if err := client.XAdd(ctx, &redis.XAddArgs{Stream: queue, Values: map[string]any{"schema_version": 3, "message_type": judge.MessageTypeJob, "payload": string(payload)}}).Err(); err != nil {
				t.Fatal(err)
			}
			first := &stream.RedisConsumer{Client: client, Stream: queue, Group: group, Consumer: "first", ClaimAfter: 150 * time.Millisecond}
			second := &stream.RedisConsumer{Client: client, Stream: queue, Group: group, Consumer: "second", ClaimAfter: 150 * time.Millisecond}
			message, err := first.Receive(ctx)
			if err != nil {
				t.Fatal(err)
			}
			delay := &delayedObjects{fixture: fixture, started: make(chan struct{})}
			worker := judgeruntime.Worker{Consumer: first, Publisher: stream.RedisPublisher{Client: client, Stream: "security:results"}, Service: judgeruntime.JudgeService{Objects: object.NewRegistry(delay), Runner: recoveredFileProbe{}, WorkRoot: t.TempDir()}}
			done := make(chan error, 1)
			go func() { done <- worker.Process(ctx, message) }()
			select {
			case <-delay.started:
			case <-ctx.Done():
				t.Fatal("worker did not start")
			}
			publishedBeforeTransfer, err := client.XLen(ctx, "security:results").Result()
			if err != nil {
				t.Fatal(err)
			}
			if lose {
				if err := client.XClaim(ctx, &redis.XClaimArgs{Stream: queue, Group: group, Consumer: "second", MinIdle: 0, Messages: []string{message.ID}}).Err(); err != nil {
					t.Fatal(err)
				}
				if err := first.Ack(ctx, message); err == nil {
					t.Fatal("old owner acknowledged stolen job")
				}
				result := judge.JobResult{JobID: job.JobID, RunID: job.RunID, Attempt: 1, Verdict: judge.VerdictSystemError, StartedAt: time.Now(), FinishedAt: time.Now()}
				if _, err := (stream.RedisPublisher{Client: client, Stream: "security:results"}).PublishLeasedResultOnce(ctx, "fixture-fence", result, first.Lease(message)); err == nil {
					t.Fatal("old owner published after lease transfer")
				}
			} else {
				time.Sleep(200 * time.Millisecond)
				claimed, err := second.Reclaim(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if len(claimed) != 0 {
					t.Fatal("long-running active job was reclaimed")
				}
			}
			select {
			case err := <-done:
				if lose && err == nil {
					t.Fatal("lost owner completed the job")
				}
				if !lose && err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("worker did not finish")
			}
			published, err := client.XLen(ctx, "security:results").Result()
			if err != nil {
				t.Fatal(err)
			}
			pending, err := client.XPending(ctx, queue, group).Result()
			if err != nil {
				t.Fatal(err)
			}
			if lose && (published != publishedBeforeTransfer || pending.Count != 1) {
				t.Fatal("lost lease published or acknowledged a result")
			}
			if !lose && (published != 5 || pending.Count != 0) {
				t.Fatal("completed job lost its result or acknowledgement")
			}
		})
	}
}

func TestRedisReclaimReturnsOneJobAndRetainsBacklog(t *testing.T) {
	client := isolatedRedis(t)
	ctx := context.Background()
	client.XGroupCreateMkStream(ctx, "jobs", "workers", "0-0")
	for i := 0; i < 3; i++ {
		client.XAdd(ctx, &redis.XAddArgs{Stream: "jobs", Values: map[string]any{"payload": "{}"}})
	}
	first := &stream.RedisConsumer{Client: client, Stream: "jobs", Group: "workers", Consumer: "first"}
	for i := 0; i < 3; i++ {
		if _, err := first.Receive(ctx); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(5 * time.Millisecond)
	second := &stream.RedisConsumer{Client: client, Stream: "jobs", Group: "workers", Consumer: "second", ClaimAfter: time.Millisecond}
	messages, err := second.Reclaim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 {
		t.Fatalf("claimed %d jobs for a serial worker", len(messages))
	}
	items, err := client.XPendingExt(ctx, &redis.XPendingExtArgs{Stream: "jobs", Group: "workers", Start: "-", End: "+", Count: 10}).Result()
	if err != nil {
		t.Fatal(err)
	}
	owned := 0
	for _, item := range items {
		if item.Consumer == "first" {
			owned++
		}
	}
	if owned != 2 {
		t.Fatal("reclaim transferred or discarded the whole backlog")
	}
}
