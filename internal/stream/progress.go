package stream

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/redis/go-redis/v9"
)

var publishProgressScript = redis.NewScript(`
local pending = redis.call('XPENDING', KEYS[1], ARGV[5], ARGV[7], ARGV[7], 1)
if #pending ~= 1 or pending[1][2] ~= ARGV[6] then return redis.error_reply('job lease lost') end
return redis.call('XADD', ARGV[1], '*', 'schema_version', ARGV[2], 'message_type', ARGV[3], 'payload', ARGV[4])
`)

func (p RedisPublisher) PublishProgress(ctx context.Context, progress judge.JobProgress) error {
	return p.publishProgress(ctx, progress, nil)
}
func (p RedisPublisher) PublishLeasedProgress(ctx context.Context, progress judge.JobProgress, lease JobLease) error {
	return p.publishProgress(ctx, progress, &lease)
}
func (p RedisPublisher) publishProgress(ctx context.Context, progress judge.JobProgress, lease *JobLease) error {
	if err := progress.Validate(); err != nil {
		return err
	}
	if p.Client == nil || p.Stream == "" {
		return errors.New("redis publisher is not configured")
	}
	body, err := json.Marshal(progress)
	if err != nil {
		return err
	}
	if lease != nil {
		return publishProgressScript.Run(ctx, p.Client, []string{lease.Stream}, p.Stream, judge.SchemaVersion, judge.MessageTypeJobProgress, string(body), lease.Group, lease.Consumer, lease.MessageID).Err()
	}
	return p.Client.XAdd(ctx, &redis.XAddArgs{Stream: p.Stream, Values: map[string]any{"schema_version": judge.SchemaVersion, "message_type": judge.MessageTypeJobProgress, "payload": string(body)}}).Err()
}
