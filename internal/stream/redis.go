package stream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/redis/go-redis/v9"
)

const (
	JobStream    = "oj:judge:jobs"
	JobGroup     = "judge-workers"
	ResultStream = "oj:judge:results"
	ResultGroup  = "backend-results"
	DeadStream   = "oj:judge:dead"
)

type RedisConsumer struct {
	Client        *redis.Client
	Stream        string
	Group         string
	Consumer      string
	ClaimAfter    time.Duration
	reclaimCursor string
}

type JobLease struct {
	Stream, Group, Consumer, MessageID string
}

func (c *RedisConsumer) Lease(message Message) JobLease {
	return JobLease{Stream: c.Stream, Group: c.Group, Consumer: c.Consumer, MessageID: message.ID}
}

func (c *RedisConsumer) configured() bool {
	return c.Client != nil && c.Stream != "" && c.Group != "" && c.Consumer != ""
}

func (c *RedisConsumer) Receive(ctx context.Context) (Message, error) {
	if !c.configured() {
		return Message{}, errors.New("redis consumer is not configured")
	}
	streams, err := c.Client.XReadGroup(ctx, &redis.XReadGroupArgs{
		Group: c.Group, Consumer: c.Consumer,
		Streams: []string{c.Stream, ">"}, Count: 1, Block: 5 * time.Second,
	}).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return Message{}, context.DeadlineExceeded
		}
		return Message{}, err
	}
	if len(streams) == 0 || len(streams[0].Messages) == 0 {
		return Message{}, context.DeadlineExceeded
	}
	return redisMessage(streams[0].Messages[0]), nil
}

func (c *RedisConsumer) Ack(ctx context.Context, message Message) error {
	if !c.configured() {
		return errors.New("redis consumer is not configured")
	}
	owned, err := ackLeaseScript.Run(ctx, c.Client, []string{c.Stream}, c.Group, c.Consumer, message.ID).Int()
	if err != nil {
		return err
	}
	if owned != 1 {
		return errors.New("cannot acknowledge a job owned by another consumer")
	}
	return nil
}

var ackLeaseScript = redis.NewScript(`
local pending = redis.call('XPENDING', KEYS[1], ARGV[1], ARGV[3], ARGV[3], 1)
if #pending ~= 1 or pending[1][2] ~= ARGV[2] then return 0 end
return redis.call('XACK', KEYS[1], ARGV[1], ARGV[3])
`)

func (c *RedisConsumer) Reclaim(ctx context.Context) ([]Message, error) {
	if !c.configured() {
		return nil, errors.New("redis consumer is not configured")
	}
	if c.ClaimAfter <= 0 {
		c.ClaimAfter = time.Minute
	}
	start := c.reclaimCursor
	if start == "" {
		start = "0-0"
	}
	result, next, err := c.Client.XAutoClaim(ctx, &redis.XAutoClaimArgs{
		Stream: c.Stream, Group: c.Group, Consumer: c.Consumer,
		MinIdle: c.ClaimAfter, Start: start, Count: 1,
	}).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return nil, nil
		}
		return nil, err
	}
	c.reclaimCursor = next
	for _, item := range result {
		if len(item.Values) > 0 {
			return []Message{redisMessage(item)}, nil
		}
	}
	return nil, nil
}

func (c *RedisConsumer) LeaseInterval() time.Duration {
	idle := c.ClaimAfter
	if idle <= 0 {
		idle = time.Minute
	}
	return idle / 3
}

var renewLeaseScript = redis.NewScript(`
local pending = redis.call('XPENDING', KEYS[1], ARGV[1], ARGV[3], ARGV[3], 1)
if #pending ~= 1 or pending[1][2] ~= ARGV[2] then return 0 end
local claimed = redis.call('XCLAIM', KEYS[1], ARGV[1], ARGV[2], 0, ARGV[3], 'JUSTID')
return #claimed
`)

func (c *RedisConsumer) Renew(ctx context.Context, message Message) error {
	if !c.configured() {
		return errors.New("redis consumer is not configured")
	}
	owned, err := renewLeaseScript.Run(ctx, c.Client, []string{c.Stream}, c.Group, c.Consumer, message.ID).Int()
	if err != nil {
		return err
	}
	if owned != 1 {
		return errors.New("judge job lease lost")
	}
	return nil
}

type RedisPublisher struct {
	Client      *redis.Client
	Stream      string
	Idempotency string
	TTL         time.Duration
}

func (p RedisPublisher) PublishResult(ctx context.Context, messageType string, payload any) error {
	if messageType != judge.MessageTypeJobResult {
		return fmt.Errorf("refusing to publish %q on the result stream", messageType)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if len(body) > MaxMessageBytes {
		return errors.New("result exceeds stream byte limit")
	}
	if p.Client == nil || p.Stream == "" {
		return errors.New("redis publisher is not configured")
	}
	_, err = p.Client.XAdd(ctx, &redis.XAddArgs{Stream: p.Stream, Values: map[string]any{
		"schema_version": judge.SchemaVersion, "message_type": messageType, "payload": string(body),
	}}).Result()
	return err
}

var publishOnceScript = redis.NewScript(`
if redis.call('EXISTS', KEYS[1]) == 1 then
  return ''
end
local id = redis.call('XADD', ARGV[1], '*', 'schema_version', ARGV[2], 'message_type', ARGV[3], 'payload', ARGV[4])
redis.call('SET', KEYS[1], id, 'EX', ARGV[5])
return id
`)

var publishLeasedScript = redis.NewScript(`
local pending = redis.call('XPENDING', KEYS[2], ARGV[6], ARGV[8], ARGV[8], 1)
if #pending ~= 1 or pending[1][2] ~= ARGV[7] then return redis.error_reply('job lease lost') end
if redis.call('EXISTS', KEYS[1]) == 1 then return '' end
local id = redis.call('XADD', ARGV[1], '*', 'schema_version', ARGV[2], 'message_type', ARGV[3], 'payload', ARGV[4])
redis.call('SET', KEYS[1], id, 'EX', ARGV[5])
return id
`)

func (p RedisPublisher) PublishResultOnce(ctx context.Context, identity string, payload judge.JobResult) (string, error) {
	return p.publishOnce(ctx, identity, payload, nil)
}

func (p RedisPublisher) PublishLeasedResultOnce(ctx context.Context, identity string, payload judge.JobResult, lease JobLease) (string, error) {
	return p.publishOnce(ctx, identity, payload, &lease)
}

func (p RedisPublisher) publishOnce(ctx context.Context, identity string, payload judge.JobResult, lease *JobLease) (string, error) {
	if p.Client == nil || p.Stream == "" {
		return "", errors.New("redis publisher is not configured")
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	if len(body) > MaxMessageBytes {
		return "", errors.New("result exceeds stream byte limit")
	}
	ttl := p.TTL
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	prefix := p.Idempotency
	if prefix == "" {
		prefix = "oj:idempotency:judge-result"
	}
	key := prefix + ":" + identity
	if lease != nil {
		return publishLeasedScript.Run(ctx, p.Client, []string{key, lease.Stream},
			p.Stream, strconv.Itoa(judge.SchemaVersion), judge.MessageTypeJobResult, string(body), max(1, int(ttl.Seconds())),
			lease.Group, lease.Consumer, lease.MessageID).Text()
	}
	return publishOnceScript.Run(ctx, p.Client, []string{key},
		p.Stream, strconv.Itoa(judge.SchemaVersion), judge.MessageTypeJobResult, string(body), max(1, int(ttl.Seconds())),
	).Text()
}

type RedisDeadLetterPublisher struct {
	Client *redis.Client
	Stream string
}

func (p RedisDeadLetterPublisher) PublishDeadLetter(ctx context.Context, reason string, message Message) error {
	if p.Client == nil || p.Stream == "" {
		return errors.New("redis dead-letter publisher is not configured")
	}
	// The original payload travels with the dead letter so the API can
	// reconstruct what was rejected; it is bounded to keep Redis safe.
	const maxPayload = 64 << 10
	raw := message.Body
	if len(raw) > maxPayload {
		raw = raw[:maxPayload]
	}
	inner, err := json.Marshal(struct {
		MessageID string `json:"message_id"`
		Reason    string `json:"reason"`
		Payload   string `json:"payload,omitempty"`
	}{MessageID: message.ID, Reason: reason, Payload: string(raw)})
	if err != nil {
		return err
	}
	_, err = p.Client.XAdd(ctx, &redis.XAddArgs{Stream: p.Stream, Values: map[string]any{
		"schema_version": judge.SchemaVersion,
		"message_type":   judge.MessageTypeDeadLetter,
		"payload":        string(inner),
	}}).Result()
	return err
}

func redisMessage(m redis.XMessage) Message {
	headers := make(map[string]string, len(m.Values))
	for key, value := range m.Values {
		if key == "payload" {
			continue
		}
		headers[key] = fmt.Sprint(value)
	}
	payload := m.Values["payload"]
	if payload == nil {
		payload = fmt.Sprint(m.Values)
	}
	version := headers["schema_version"]
	if version == "" {
		version = "0"
	}
	parsedVersion, err := strconv.Atoi(version)
	if err != nil {
		parsedVersion = 0
	}
	body, err := json.Marshal(Envelope{
		SchemaVersion: parsedVersion,
		MessageType:   headers["message_type"],
		Payload:       json.RawMessage(payloadText(payload)),
	})
	if err != nil {
		// ParseJob will reject a non-JSON envelope and the Worker can dead-letter it.
		body = []byte(fmt.Sprint(payload))
	}
	return Message{ID: m.ID, Body: body, Headers: headers}
}

func payloadText(value any) string {
	switch value := value.(type) {
	case string:
		return value
	case []byte:
		return string(value)
	default:
		return fmt.Sprint(value)
	}
}
