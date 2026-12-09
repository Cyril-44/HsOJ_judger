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
	Client         *redis.Client
	Stream         string
	Group          string
	Consumer       string
	FrozenWorkerID string
	ClaimAfter     time.Duration
	reclaimCursor  string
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
	for {
		values, err := claimRankedJobScript.Run(ctx, c.Client,
			[]string{c.Stream, c.Stream + ":ready", c.Stream + ":payloads", "oj:judge:frozen-workers"},
			c.Group, c.Consumer, c.FrozenWorkerID, strconv.Itoa(judge.SchemaVersion), judge.MessageTypeJob,
		).Slice()
		if err != nil {
			return Message{}, err
		}
		if len(values) != 0 {
			return rankedMessage(values)
		}
		timer := time.NewTimer(150 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return Message{}, ctx.Err()
		case <-timer.C:
		}
	}
}

// claimRankedJobScript moves the highest-ranked admission into the real
// consumer-group stream and immediately delivers it to this consumer. All
// operations happen in one Lua invocation so a competing worker cannot take
// the same admission.
var claimRankedJobScript = redis.NewScript(`
-- Recover a transport entry if a prior invocation appended it but failed
-- before returning the group delivery. This stream must be freshly named at
-- deployment so it cannot contain legacy, unranked admissions.
local pending_delivery = redis.call('XREADGROUP', 'GROUP', ARGV[1], ARGV[2],
  'COUNT', 1, 'STREAMS', KEYS[1], '>')
local function flatten(delivered)
  local entry = delivered[1][2][1]
  local fields = entry[2]
  local out = {entry[1]}
  local admission_id = nil
  for i = 1, #fields, 2 do
    if fields[i] == 'admission_id' then
      admission_id = fields[i + 1]
    else
      table.insert(out, fields[i])
      table.insert(out, fields[i + 1])
    end
  end
  if admission_id then
    redis.call('ZREM', KEYS[2], admission_id)
    redis.call('HDEL', KEYS[3], admission_id)
  end
  return out
end
if pending_delivery and #pending_delivery > 0 and #pending_delivery[1][2] > 0 then
  return flatten(pending_delivery)
end

-- Cap stale cleanup work per invocation so corrupt metadata cannot hold the
-- Redis server in one long-running script.
for _ = 1, 32 do
  local members = redis.call('ZRANGE', KEYS[2], 0, 0)
  if #members == 0 then return {} end
  local job_id = members[1]
  local raw = redis.call('HGET', KEYS[3], job_id)
  if not raw then
    -- A missing payload is stale queue metadata. Leave any other hash fields
    -- alone; only the matching ready member is safe to discard.
    redis.call('ZREM', KEYS[2], job_id)
  else
    if ARGV[3] ~= '' and redis.call('SISMEMBER', KEYS[4], ARGV[3]) == 1 then
      return {}
    end
    local id = redis.call('XADD', KEYS[1], '*',
      'schema_version', ARGV[4],
      'message_type', ARGV[5],
      'admission_id', job_id,
      'payload', raw)
    local delivered = redis.call('XREADGROUP', 'GROUP', ARGV[1], ARGV[2],
      'COUNT', 1, 'STREAMS', KEYS[1], '>')
    if not delivered or #delivered == 0 or #delivered[1][2] == 0 then
      return redis.error_reply('ranked job was appended but not delivered')
    end
    return flatten(delivered)
  end
end
return {}
`)

func rankedMessage(values []any) (Message, error) {
	if len(values) < 1 {
		return Message{}, errors.New("ranked job claim returned an empty message")
	}
	fields := make(map[string]any, (len(values)-1)/2)
	for i := 1; i+1 < len(values); i += 2 {
		fields[fmt.Sprint(values[i])] = values[i+1]
	}
	return redisMessage(redis.XMessage{ID: fmt.Sprint(values[0]), Values: fields}), nil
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
	claimAfter := c.ClaimAfter
	if claimAfter <= 0 {
		claimAfter = time.Minute
	}
	start := c.reclaimCursor
	if start == "" {
		start = "0-0"
	}
	result, next, err := c.Client.XAutoClaim(ctx, &redis.XAutoClaimArgs{
		Stream: c.Stream, Group: c.Group, Consumer: c.Consumer,
		MinIdle: claimAfter, Start: start, Count: 1,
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
	if p.Client == nil || p.Stream == "" {
		return errors.New("redis publisher is not configured")
	}
	_, err = p.Client.XAdd(ctx, &redis.XAddArgs{Stream: p.Stream, Values: map[string]any{
		"schema_version": judge.ResultSchemaVersion, "message_type": messageType, "payload": body,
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
			p.Stream, strconv.Itoa(judge.ResultSchemaVersion), judge.MessageTypeJobResult, body, max(1, int(ttl.Seconds())),
			lease.Group, lease.Consumer, lease.MessageID).Text()
	}
	return publishOnceScript.Run(ctx, p.Client, []string{key},
		p.Stream, strconv.Itoa(judge.ResultSchemaVersion), judge.MessageTypeJobResult, body, max(1, int(ttl.Seconds())),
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
		"payload":        inner,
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
