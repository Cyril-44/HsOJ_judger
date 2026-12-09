package security

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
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
	jobsStream := stream.JobStream + ":ranked"
	rules := strings.NewReplacer("@ADMIN_HASH@", hash, "@API_HASH@", hash, "@JUDGE_HASH@", hash,
		"@JOBS@", jobsStream, "@READY@", jobsStream+":ready", "@PAYLOADS@", jobsStream+":payloads",
		"@SEQUENCE@", jobsStream+":sequence", "@ADMITTED@", jobsStream+":admitted:*",
		"@RESULTS@", stream.ResultStream, "@DEAD@", stream.DeadStream,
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
			t.Fatalf("set ACL user from %q: %v", strings.TrimPrefix(line, "user "), err)
		}
	}
	if err := admin.Do(ctx, "ACL", "SETUSER", "hsoj-queue-maintenance", "reset", "on", ">fixture-password",
		"+ping", "+hello", "+client|setinfo",
		"(~"+jobsStream+" +eval +exists +xlen +xinfo|groups +xpending +xtrim)").Err(); err != nil {
		t.Fatal(err)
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
	queueMaintenance := client("hsoj-queue-maintenance")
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
	if err := worker.XGroupCreateMkStream(ctx, jobsStream, stream.JobGroup, "0-0").Err(); err != nil {
		t.Fatal(err)
	}
	if err := queueMaintenance.Exists(ctx, jobsStream).Err(); err != nil {
		t.Fatalf("maintenance stream existence: %v", err)
	}
	if err := queueMaintenance.XLen(ctx, jobsStream).Err(); err != nil {
		t.Fatalf("maintenance stream length: %v", err)
	}
	if err := queueMaintenance.Do(ctx, "XINFO", "GROUPS", jobsStream).Err(); err != nil {
		t.Fatalf("maintenance group metadata: %v", err)
	}
	if err := queueMaintenance.XPending(ctx, jobsStream, stream.JobGroup).Err(); err != nil {
		t.Fatalf("maintenance pending metadata: %v", err)
	}
	trimScript, err := os.ReadFile("../../deploy/trim-acknowledged-stream.lua")
	if err != nil {
		t.Fatal(err)
	}
	if err := queueMaintenance.Eval(ctx, string(trimScript), []string{jobsStream}, stream.JobGroup, "100", "0").Err(); err != nil {
		t.Fatalf("maintenance read-only trim planning script: %v", err)
	}
	if err := api.XGroupCreateMkStream(ctx, stream.ResultStream, stream.ResultGroup, "0-0").Err(); err != nil {
		t.Fatal(err)
	}
	// Exercise real ranked-queue operations under each production ACL identity.
	const admitScript = `local score=redis.call('ZSCORE',KEYS[1],ARGV[1]); if score or redis.call('EXISTS',KEYS[4])==1 then return 0 end; local receipt=redis.call('SET',KEYS[4],ARGV[1],'NX','EX',86400); if not receipt then return 0 end; local seq=redis.call('INCR',KEYS[3]); redis.call('HSET',KEYS[2],ARGV[1],ARGV[2]); redis.call('ZADD',KEYS[1],seq,ARGV[1]); return 1`
	if err := api.Eval(ctx, admitScript, []string{jobsStream + ":ready", jobsStream + ":payloads", jobsStream + ":sequence", jobsStream + ":admitted:ranked-job"}, "ranked-job", "{}").Err(); err != nil {
		t.Fatalf("API ranked admission script: %v", err)
	}
	sha, err := operator.ScriptLoad(ctx, admitScript).Result()
	if err != nil {
		t.Fatal(err)
	}
	if err := api.EvalSha(ctx, sha, []string{jobsStream + ":ready", jobsStream + ":payloads", jobsStream + ":sequence", jobsStream + ":admitted:ranked-job"}, "ranked-job", "{}").Err(); err != nil {
		t.Fatalf("API ranked admission EVALSHA: %v", err)
	}
	if found, err := worker.SIsMember(ctx, "oj:judge:frozen-workers", "acl-fixture").Result(); err != nil || found {
		t.Fatalf("Worker freeze lookup: found=%v err=%v", found, err)
	}
	if values, err := api.SMIsMember(ctx, "oj:judge:frozen-workers", "acl-fixture").Result(); err != nil || len(values) != 1 || values[0] {
		t.Fatalf("API batch freeze lookup: values=%v err=%v", values, err)
	}
	c := &stream.RedisConsumer{Client: worker, Stream: jobsStream, Group: stream.JobGroup, Consumer: "acl-fixture", FrozenWorkerID: "acl-fixture", ClaimAfter: time.Minute}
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
	if err := operator.XClaim(ctx, &redis.XClaimArgs{Stream: jobsStream, Group: stream.JobGroup, Consumer: "new-owner", MinIdle: 0, Messages: []string{message.ID}}).Err(); err != nil {
		t.Fatal(err)
	}
	if err := p.PublishLeasedProgress(ctx, progress, c.Lease(message)); err == nil {
		t.Fatal("old owner published live progress after transfer")
	}
	if err := operator.XClaim(ctx, &redis.XClaimArgs{Stream: jobsStream, Group: stream.JobGroup, Consumer: "acl-fixture", MinIdle: 0, Messages: []string{message.ID}}).Err(); err != nil {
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
		for _, command := range [][]any{{"GET", "other:private"}, {"SET", "other:private", "x"}, {"DEL", jobsStream}, {"FLUSHALL"}, {"CONFIG", "GET", "port"}, {"ACL", "LIST"}, {"XTRIM", jobsStream, "MAXLEN", 0}} {
			if err := who.Do(ctx, command...).Err(); err == nil || !strings.Contains(err.Error(), "NOPERM") {
				t.Fatalf("permission boundary failed for %v: %v", command, err)
			}
		}
	}
	// Ranked claims append to the selected delivery stream from Lua; Redis ACL
	// command grants also allow the same XADD directly for that exact stream.
	for _, command := range [][]any{{"XADD", "other:judge:jobs", "*", "payload", "{}"}, {"SET", jobsStream, "x"}, {"EVAL", "return redis.call('SET', KEYS[1], 'x')", 1, jobsStream}} {
		if err := worker.Do(ctx, command...).Err(); err == nil {
			t.Fatalf("worker changed the source queue with %v", command)
		}
	}
	for _, command := range [][]any{{"XADD", jobsStream, "*", "payload", "{}"}, {"XDEL", jobsStream, "0-1"}, {"XTRIM", jobsStream + ":other", "MAXLEN", "0"}} {
		if err := queueMaintenance.Do(ctx, command...).Err(); err == nil || !strings.Contains(err.Error(), "NOPERM") {
			t.Fatalf("queue maintenance permission boundary failed for %v: %v", command, err)
		}
	}
	if err := api.XAdd(ctx, &redis.XAddArgs{Stream: stream.ResultStream, Values: map[string]any{"payload": "{}"}}).Err(); err == nil {
		t.Fatal("API can forge worker results")
	}
	if err := api.XAdd(ctx, &redis.XAddArgs{Stream: jobsStream, Values: map[string]any{"payload": "{}"}}).Err(); err == nil || !strings.Contains(err.Error(), "NOPERM") {
		t.Fatalf("API can bypass ranked job admission with XADD: %v", err)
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

// The additive upgrade previously left the Worker with separate selectors for
// the jobs stream and result idempotency key. Redis requires a single selector
// to authorize the two KEYS passed to leased terminal publication.
func TestDeploymentACLAdditiveUpgradeAllowsLeasedTerminalPublish(t *testing.T) {
	admin := isolatedRedis(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	jobs := stream.JobStream + ":ranked"
	idempotency := "oj:idempotency:judge-result"
	resultStream := stream.ResultStream
	if err := admin.Do(ctx, "ACL", "SETUSER", "hsoj-judge", "reset", "on", ">fixture-password",
		"+ping", "+hello", "+client|setinfo", "+eval", "+evalsha",
		"(~"+jobs+" +xgroup|create +xreadgroup +xpending +xack +xadd)",
		"(~"+idempotency+":* +exists +set)",
		"(~"+resultStream+" +xadd)").Err(); err != nil {
		t.Fatal(err)
	}
	worker := redis.NewClient(&redis.Options{Network: "unix", Addr: admin.Options().Addr,
		Username: "hsoj-judge", Password: "fixture-password", ContextTimeoutEnabled: true})
	t.Cleanup(func() { worker.Close() })
	if err := worker.Ping(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	if err := worker.XGroupCreateMkStream(ctx, jobs, stream.JobGroup, "0-0").Err(); err != nil {
		t.Fatal(err)
	}
	if err := worker.XAdd(ctx, &redis.XAddArgs{Stream: jobs, Values: map[string]any{"payload": `{}`}}).Err(); err != nil {
		t.Fatal(err)
	}
	got, err := worker.XReadGroup(ctx, &redis.XReadGroupArgs{Group: stream.JobGroup,
		Consumer: "acl-upgrade", Streams: []string{jobs, ">"}, Count: 1}).Result()
	if err != nil || len(got) != 1 || len(got[0].Messages) != 1 {
		t.Fatalf("read leased job: got=%v err=%v", got, err)
	}
	message := got[0].Messages[0]
	lease := stream.JobLease{Stream: jobs, Group: stream.JobGroup, Consumer: "acl-upgrade", MessageID: message.ID}
	publisher := stream.RedisPublisher{Client: worker, Stream: resultStream,
		Idempotency: idempotency, TTL: time.Hour}
	result := judge.JobResult{JobID: "acl-upgrade-job", RunID: "run-1", Attempt: 1}
	identity := "acl-upgrade-job:run-1:1"
	if _, err := publisher.PublishLeasedResultOnce(ctx, identity, result, lease); err == nil || !strings.Contains(err.Error(), "NOPERM") {
		t.Fatalf("leased terminal publication succeeded before additive grant: %v", err)
	}
	// Ask the production updater's pure builder for the selector, then apply
	// exactly that grant to this old-shape ACL fixture.
	output, err := exec.Command("python3", "-c",
		"import json,runpy,sys; m=runpy.run_path(sys.argv[1]); print(json.dumps(m['leased_terminal_grant'](sys.argv[2],sys.argv[3])))",
		"../../deploy/enable-judge-operations.py", jobs, idempotency).Output()
	if err != nil {
		t.Fatalf("load deployment grant builder: %v", err)
	}
	var grant struct {
		Selector string     `json:"selector"`
		Commands [][]string `json:"commands"`
	}
	if err := json.Unmarshal(output, &grant); err != nil {
		t.Fatalf("decode deployment grant builder output %q: %v", output, err)
	}
	if len(grant.Commands) != 2 || grant.Commands[0][0] != "EVAL" || grant.Commands[1][0] != "EVALSHA" {
		t.Fatalf("unexpected deployment DRYRUN commands: %v", grant.Commands)
	}
	if err := admin.Do(ctx, "ACL", "SETUSER", "hsoj-judge", grant.Selector).Err(); err != nil {
		t.Fatalf("apply production additive selector %q: %v", grant.Selector, err)
	}
	for _, command := range grant.Commands {
		args := make([]any, len(command)+3)
		args[0], args[1], args[2] = "ACL", "DRYRUN", "hsoj-judge"
		for i := range command {
			args[i+3] = command[i]
		}
		if err := admin.Do(ctx, args...).Err(); err != nil {
			t.Fatalf("deployment DRYRUN %v: %v", command[0], err)
		}
	}
	if _, err := publisher.PublishLeasedResultOnce(ctx, identity, result, lease); err != nil {
		t.Fatalf("leased terminal publication (EVALSHA): %v", err)
	}
	if _, err := publisher.PublishLeasedResultOnce(ctx, identity, result, lease); err != nil {
		t.Fatalf("terminal publication retry: %v", err)
	}
	if n, err := admin.XLen(ctx, resultStream).Result(); err != nil || n != 1 {
		t.Fatalf("terminal publication was not exactly once: len=%d err=%v", n, err)
	}
	if err := worker.XAck(ctx, jobs, stream.JobGroup, message.ID).Err(); err != nil {
		t.Fatalf("leased job ACK: %v", err)
	}
	if err := worker.Do(ctx, "EVAL", "return 1", 2, idempotency+":other", "other:judge:jobs").Err(); err == nil || !strings.Contains(err.Error(), "NOPERM") {
		t.Fatalf("combined selector authorized unrelated keys: %v", err)
	}
	sha, err := admin.ScriptLoad(ctx, "return 1").Result()
	if err != nil {
		t.Fatal(err)
	}
	if err := worker.Do(ctx, "EVALSHA", sha, 2, idempotency+":probe", "other:judge:jobs").Err(); err == nil || !strings.Contains(err.Error(), "NOPERM") {
		t.Fatalf("EVALSHA combined selector authorized unrelated keys: %v", err)
	}
}
