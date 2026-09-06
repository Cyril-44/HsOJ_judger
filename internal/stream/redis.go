package stream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	JobStream    = "oj:judge:jobs"
	JobGroup     = "judge-workers"
	ResultStream = "oj:judge:results"
	ResultGroup  = "backend-results"
)

type RedisConsumer struct {
	Client     *redis.Client
	Stream     string
	Group      string
	Consumer   string
	ClaimAfter time.Duration
}

func (c *RedisConsumer) Receive(ctx context.Context) (Message, error) {
	if c.Client == nil || c.Stream == "" || c.Group == "" || c.Consumer == "" {
		return Message{}, errors.New("redis consumer is not configured")
	}
	streams, err := c.Client.XReadGroup(ctx, &redis.XReadGroupArgs{
		Group: c.Group, Consumer: c.Consumer, Streams: []string{c.Stream, ">"}, Count: 1, Block: 5 * time.Second,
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
	m := streams[0].Messages[0]
	return redisMessage(m), nil
}

func (c *RedisConsumer) Ack(ctx context.Context, message Message) error {
	_, err := c.Client.XAck(ctx, c.Stream, c.Group, message.ID).Result()
	return err
}

func (c *RedisConsumer) Reclaim(ctx context.Context) error {
	if c.ClaimAfter <= 0 {
		c.ClaimAfter = time.Minute
	}
	_, _, err := c.Client.XAutoClaim(ctx, &redis.XAutoClaimArgs{
		Stream: c.Stream, Group: c.Group, Consumer: c.Consumer, MinIdle: c.ClaimAfter, Start: "0-0", Count: 100,
	}).Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return err
	}
	return nil
}

type RedisPublisher struct {
	Client *redis.Client
	Stream string
}

func (p RedisPublisher) PublishResult(ctx context.Context, messageType string, payload any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if p.Client == nil || p.Stream == "" {
		return errors.New("redis publisher is not configured")
	}
	_, err = p.Client.XAdd(ctx, &redis.XAddArgs{Stream: p.Stream, Values: map[string]any{
		"schema_version": 1, "message_type": messageType, "payload": string(body),
	}}).Result()
	return err
}

func redisMessage(m redis.XMessage) Message {
	body := m.Values["payload"]
	if body == nil {
		body = fmt.Sprint(m.Values)
	}
	return Message{ID: m.ID, Body: []byte(fmt.Sprint(body))}
}
