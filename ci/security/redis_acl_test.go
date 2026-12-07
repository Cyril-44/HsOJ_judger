package security

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/stream"
	"github.com/redis/go-redis/v9"
)

func TestDeploymentACLAllowsDeliveryAndLimitsEachIdentity(t *testing.T) {
	admin := isolatedRedis(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	data, err := os.ReadFile("../../deploy/redis-users.acl.in")
	if err != nil {
		t.Fatal(err)
	}
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte("fixture-password")))
	rules := strings.NewReplacer("@ADMIN_HASH@", hash, "@API_HASH@", hash, "@JUDGE_HASH@", hash,
		"@JOBS@", stream.JobStream, "@RESULTS@", stream.ResultStream, "@DEAD@", stream.DeadStream,
		"@IDEMPOTENCY@", "oj:idempotency:judge-result").Replace(string(data))
	// Keep the fixture's anonymous administrator until all test users are created.
	for _, line := range strings.Split(rules, "\n") {
		if line == "" || strings.HasPrefix(line, "user default ") {
			continue
		}
		args := []any{"ACL", "SETUSER"}
		for _, word := range strings.Fields(strings.TrimPrefix(line, "user ")) {
			args = append(args, word)
		}
		if err := admin.Do(ctx, args...).Err(); err != nil {
			t.Fatal(err)
		}
	}
	client := func(user string) *redis.Client {
		c := redis.NewClient(&redis.Options{Network: "unix", Addr: admin.Options().Addr, Username: user, Password: "fixture-password", ContextTimeoutEnabled: true})
		t.Cleanup(func() { c.Close() })
		if err := c.Ping(ctx).Err(); err != nil {
			t.Fatal(err)
		}
		return c
	}
	api, worker, operator := client("hsoj-api"), client("hsoj-judge"), client("hsoj-admin")
	if err := worker.ZAdd(ctx, "oj:judge:workers", redis.Z{Score: float64(time.Now().UnixMilli()), Member: `{"id":"acl-fixture"}`}).Err(); err != nil {
		t.Fatalf("worker heartbeat write: %v", err)
	}
	if err := worker.ZRemRangeByScore(ctx, "oj:judge:workers", "-inf", "0").Err(); err != nil {
		t.Fatalf("worker heartbeat cleanup: %v", err)
	}
	if err := worker.Expire(ctx, "oj:judge:workers", 2*time.Minute).Err(); err != nil {
		t.Fatalf("worker heartbeat expiry: %v", err)
	}
	if _, err := api.ZRevRangeByScore(ctx, "oj:judge:workers", &redis.ZRangeBy{Max: "+inf", Min: "-inf", Count: 10}).Result(); err != nil {
		t.Fatalf("API heartbeat read: %v", err)
	}
	if err := api.ZAdd(ctx, "oj:judge:workers", redis.Z{Score: 0, Member: "forged"}).Err(); err == nil || !strings.Contains(err.Error(), "NOPERM") {
		t.Fatalf("API can write worker heartbeat: %v", err)
	}
	if _, err := worker.ZRevRangeByScore(ctx, "oj:judge:workers", &redis.ZRangeBy{Max: "+inf", Min: "-inf"}).Result(); err == nil || !strings.Contains(err.Error(), "NOPERM") {
		t.Fatalf("worker can read heartbeat set: %v", err)
	}
	terminatedJobID := "acl-terminated-job"
	if err := api.SAdd(ctx, stream.TerminatedJobsKey, terminatedJobID).Err(); err != nil {
		t.Fatalf("API termination marker write: %v", err)
	}
	if found, err := worker.SIsMember(ctx, stream.TerminatedJobsKey, terminatedJobID).Result(); err != nil || !found {
		t.Fatalf("worker termination marker lookup: found=%v err=%v", found, err)
	}
	if _, err := api.SIsMember(ctx, stream.TerminatedJobsKey, terminatedJobID).Result(); err == nil || !strings.Contains(err.Error(), "NOPERM") {
		t.Fatalf("API can read termination markers: %v", err)
	}
	if err := worker.SAdd(ctx, stream.TerminatedJobsKey, "forged").Err(); err == nil || !strings.Contains(err.Error(), "NOPERM") {
		t.Fatalf("worker can write termination markers: %v", err)
	}
	if err := api.SAdd(ctx, stream.TerminatedJobsKey+":other", terminatedJobID).Err(); err == nil || !strings.Contains(err.Error(), "NOPERM") {
		t.Fatalf("API can write a different termination namespace: %v", err)
	}
	if _, err := worker.SIsMember(ctx, stream.TerminatedJobsKey+":other", terminatedJobID).Result(); err == nil || !strings.Contains(err.Error(), "NOPERM") {
		t.Fatalf("worker can read a different termination namespace: %v", err)
	}
	if err := worker.XGroupCreateMkStream(ctx, stream.JobStream, stream.JobGroup, "0-0").Err(); err != nil {
		t.Fatal(err)
	}
	if err := api.XGroupCreateMkStream(ctx, stream.ResultStream, stream.ResultGroup, "0-0").Err(); err != nil {
		t.Fatal(err)
	}
	if err := api.XAdd(ctx, &redis.XAddArgs{Stream: stream.JobStream, Values: map[string]any{"payload": "{}"}}).Err(); err != nil {
		t.Fatal(err)
	}
	c := &stream.RedisConsumer{Client: worker, Stream: stream.JobStream, Group: stream.JobGroup, Consumer: "acl-fixture", ClaimAfter: time.Minute}
	message, err := c.Receive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Renew(ctx, message); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	p := stream.RedisPublisher{Client: worker, Stream: stream.ResultStream, Idempotency: "oj:idempotency:judge-result", TTL: time.Hour}
	result := judge.JobResult{JobID: "acl-job", RunID: "acl-run", Attempt: 1}
	progress := judge.JobProgress{JobID: "acl-job", RunID: "acl-run", Attempt: 1, Phase: judge.ProgressCompiling}
	if err := p.PublishLeasedProgress(ctx, progress, c.Lease(message)); err != nil {
		t.Fatal(err)
	}
	if err := operator.XClaim(ctx, &redis.XClaimArgs{Stream: stream.JobStream, Group: stream.JobGroup, Consumer: "new-owner", MinIdle: 0, Messages: []string{message.ID}}).Err(); err != nil {
		t.Fatal(err)
	}
	if err := p.PublishLeasedProgress(ctx, progress, c.Lease(message)); err == nil {
		t.Fatal("old owner published live progress after transfer")
	}
	if err := operator.XClaim(ctx, &redis.XClaimArgs{Stream: stream.JobStream, Group: stream.JobGroup, Consumer: "acl-fixture", MinIdle: 0, Messages: []string{message.ID}}).Err(); err != nil {
		t.Fatal(err)
	}
	messages, err := api.XReadGroup(ctx, &redis.XReadGroupArgs{Group: stream.ResultGroup, Consumer: "api-fixture", Streams: []string{stream.ResultStream, ">"}, Count: 1}).Result()
	if err != nil || len(messages) != 1 || len(messages[0].Messages) != 1 || messages[0].Messages[0].Values["message_type"] != judge.MessageTypeJobProgress {
		t.Fatalf("live delivery: %v", err)
	}
	// Replay under the same API identity after a handler failure/restart.
	replay, err := api.XReadGroup(ctx, &redis.XReadGroupArgs{Group: stream.ResultGroup, Consumer: "api-fixture", Streams: []string{stream.ResultStream, "0"}, Count: 1}).Result()
	if err != nil || len(replay) != 1 || len(replay[0].Messages) != 1 {
		t.Fatalf("pending live replay: %v", err)
	}
	if err := api.XAck(ctx, stream.ResultStream, stream.ResultGroup, replay[0].Messages[0].ID).Err(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := p.PublishLeasedResultOnce(ctx, "acl-job:acl-run:1", result, c.Lease(message)); err != nil {
			t.Fatal(err)
		}
	}
	items, err := api.XReadGroup(ctx, &redis.XReadGroupArgs{Group: stream.ResultGroup, Consumer: "api-fixture", Streams: []string{stream.ResultStream, ">"}, Count: 1}).Result()
	if err != nil || len(items) != 1 || len(items[0].Messages) != 1 {
		t.Fatalf("result delivery failed: %v", err)
	}
	if err := api.XAck(ctx, stream.ResultStream, stream.ResultGroup, items[0].Messages[0].ID).Err(); err != nil {
		t.Fatal(err)
	}
	if err := c.Ack(ctx, message); err != nil {
		t.Fatal(err)
	}
	if err := (stream.RedisDeadLetterPublisher{Client: worker, Stream: stream.DeadStream}).PublishDeadLetter(ctx, "fixture", message); err != nil {
		t.Fatal(err)
	}
	for _, who := range []*redis.Client{api, worker} {
		for _, command := range [][]any{{"GET", "other:private"}, {"SET", "other:private", "x"}, {"DEL", stream.JobStream}, {"FLUSHALL"}, {"CONFIG", "GET", "port"}, {"ACL", "LIST"}, {"XTRIM", stream.JobStream, "MAXLEN", 0}} {
			if err := who.Do(ctx, command...).Err(); err == nil || !strings.Contains(err.Error(), "NOPERM") {
				t.Fatalf("permission boundary failed for %v: %v", command, err)
			}
		}
	}
	for _, command := range [][]any{{"XADD", stream.JobStream, "*", "payload", "{}"}, {"SET", stream.JobStream, "x"}, {"EVAL", "return redis.call('SET', KEYS[1], 'x')", 1, stream.JobStream}} {
		if err := worker.Do(ctx, command...).Err(); err == nil {
			t.Fatalf("worker changed the source queue with %v", command)
		}
	}
	if err := api.XAdd(ctx, &redis.XAddArgs{Stream: stream.ResultStream, Values: map[string]any{"payload": "{}"}}).Err(); err == nil {
		t.Fatal("API can forge worker results")
	}
	for _, command := range [][]any{
		{"PUBLISH", "hsoj:upload:session-1", "progress"},
		{"SUBSCRIBE", "hsoj:upload:session-1"},
		{"UNSUBSCRIBE", "hsoj:upload:session-1"},
		{"PUBLISH", "hsoj:chat:hsoj:user-1", "notice"},
		{"SUBSCRIBE", "hsoj:chat:hsoj:user-1"},
		{"UNSUBSCRIBE", "hsoj:chat:hsoj:user-1"},
	} {
		if err := api.Do(ctx, command...).Err(); err != nil {
			t.Fatalf("API pub/sub channel permission %v: %v", command, err)
		}
	}
	for _, channel := range []string{"other:upload:session-1", "hsoj:other:upload:session-1", "other:chat:user-1"} {
		if err := api.Do(ctx, "PUBLISH", channel, "progress").Err(); err == nil || !strings.Contains(err.Error(), "NOPERM") {
			t.Fatalf("API publish to unrelated channel %q: %v", channel, err)
		}
	}
	for _, channel := range []string{"hsoj:upload:session-1", "hsoj:chat:hsoj:user-1"} {
		if err := worker.Do(ctx, "PUBLISH", channel, "progress").Err(); err == nil || !strings.Contains(err.Error(), "NOPERM") {
			t.Fatalf("worker published restricted channel %q: %v", channel, err)
		}
	}
	if err := operator.Do(ctx, "ACL", "SETUSER", "default", "reset", "off").Err(); err != nil {
		t.Fatal(err)
	}
	if err := admin.Ping(ctx).Err(); err == nil {
		t.Fatal("existing anonymous connection remained authorized")
	}
	if err := operator.Ping(ctx).Err(); err != nil {
		t.Fatal(err)
	}
}
