package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/cyril/HsOJ_judger/internal/compiler"
	"github.com/cyril/HsOJ_judger/internal/observability"
	"github.com/cyril/HsOJ_judger/internal/runtime"
	"github.com/cyril/HsOJ_judger/internal/scheduler"
	"github.com/cyril/HsOJ_judger/internal/storage"
	"github.com/cyril/HsOJ_judger/internal/stream"
	"github.com/redis/go-redis/v9"
)

func main() {
	logger := observability.StdLogger{Logger: log.Default()}
	redisURL := envOr("REDIS_URL", "")
	if redisURL == "" {
		logger.Error("REDIS_URL is required; refusing to start without Redis Streams")
		os.Exit(2)
	}
	opt, err := redis.ParseURL(redisURL)
	if err != nil {
		logger.Error("invalid REDIS_URL", "error", err)
		os.Exit(2)
	}
	client := redis.NewClient(opt)
	defer client.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := client.Ping(ctx).Err(); err != nil {
		logger.Error("redis unavailable", "error", err)
		os.Exit(1)
	}
	consumerName := envOr("JUDGE_CONSUMER", hostname())
	group := envOr("JUDGE_GROUP", stream.JobGroup)
	_, _ = client.XGroupCreateMkStream(ctx, stream.JobStream, group, "$").Result()
	cpus := parseCPUs(os.Getenv("JUDGE_CPUS"))
	service := runtime.Service{
		Compiler:    compiler.Service{Runner: nil, WorkDir: envOr("JUDGE_WORK_DIR", ".judge-work")},
		Allocator:   scheduler.NewCPUAllocator(cpus),
		Idempotency: storage.NewMemoryIdempotency(),
	}
	queue := &stream.RedisConsumer{Client: client, Stream: stream.JobStream, Group: group, Consumer: consumerName, ClaimAfter: time.Minute}
	publisher := stream.RedisPublisher{Client: client, Stream: stream.ResultStream}
	worker := runtime.Worker{Consumer: queue, Publisher: publisher, Service: service, Logger: logger}
	logger.Info("judge worker started", "cpus", service.Allocator.Total())
	if err := worker.Run(ctx); err != nil {
		logger.Error("judge worker stopped", "error", err)
		os.Exit(1)
	}
}

func hostname() string {
	if value, err := os.Hostname(); err == nil && value != "" {
		return value
	}
	return "judge-worker"
}

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func parseCPUs(value string) []int {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	var cpus []int
	for _, item := range strings.Split(value, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(item))
		if err == nil && n >= 0 {
			cpus = append(cpus, n)
		}
	}
	return cpus
}
