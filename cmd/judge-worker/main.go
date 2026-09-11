package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/cyril/HsOJ_judger/configs/languages"
	"github.com/cyril/HsOJ_judger/internal/compiler"
	"github.com/cyril/HsOJ_judger/internal/executor"
	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/object"
	"github.com/cyril/HsOJ_judger/internal/observability"
	"github.com/cyril/HsOJ_judger/internal/runtime"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
	"github.com/cyril/HsOJ_judger/internal/scheduler"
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
	options, err := redis.ParseURL(redisURL)
	if err != nil {
		logger.Error("invalid REDIS_URL", "error", err)
		os.Exit(2)
	}
	client := redis.NewClient(options)
	defer client.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := client.Ping(ctx).Err(); err != nil {
		logger.Error("redis unavailable", "error", err)
		os.Exit(1)
	}
	group := envOr("JUDGE_GROUP", stream.JobGroup)
	jobStream := envOr("JUDGE_JOBS_STREAM", stream.JobStream)
	resultStream := envOr("JUDGE_RESULTS_STREAM", stream.ResultStream)
	deadStream := envOr("JUDGE_DEAD_STREAM", stream.DeadStream)
	if err := createGroup(ctx, client, jobStream, group); err != nil {
		logger.Error("create consumer group failed", "error", err)
		os.Exit(1)
	}

	cpus := parseCPUs(os.Getenv("JUDGE_CPUS"))
	if len(cpus) == 0 {
		logger.Error("JUDGE_CPUS is required; refusing to use an unbounded host CPU set")
		os.Exit(2)
	}
	if err := validateCPUs(cpus); err != nil {
		logger.Error("JUDGE_CPUS is invalid", "error", err)
		os.Exit(2)
	}
	runner, groupRunner, sandboxName, err := configureSandbox(logger)
	if err != nil {
		logger.Error("sandbox configuration failed", "error", err)
		os.Exit(2)
	}

	definitions, err := languageDefinitions()
	if err != nil {
		logger.Error("language configuration failed", "error", err)
		os.Exit(2)
	}
	workRoot := envOr("JUDGE_WORK_ROOT", "/tmp/hs-oj-work")
	cacheRoot := envOr("JUDGE_COMPILE_CACHE", workRoot+"/compile-cache")
	if err := preparePrivateRoot(workRoot); err != nil {
		logger.Error("configure work root failed", "error", err)
		os.Exit(1)
	}
	if err := preparePrivateRoot(cacheRoot); err != nil {
		logger.Error("configure compile cache failed", "error", err)
		os.Exit(1)
	}
	if err := compiler.PruneCache(cacheRoot,
		int64(envInt("JUDGE_COMPILE_CACHE_MAX_BYTES", 8<<30)),
		envInt("JUDGE_COMPILE_CACHE_MAX_ITEMS", 4096),
	); err != nil {
		logger.Error("prune compile cache failed", "error", err)
		os.Exit(1)
	}
	compilerService := compiler.FileService{
		Runner: runner, CacheRoot: cacheRoot, Languages: definitions,
		ToolchainTag: envOr("JUDGE_TOOLCHAIN_TAG", defaultToolchainTag()),
	}
	maxConcurrent := envInt("JUDGE_MAX_CONCURRENT_CASES", 1)
	if maxConcurrent > len(cpus) {
		maxConcurrent = len(cpus)
	}
	service := runtime.JudgeService{
		Executors: executorRegistry(), Compiler: compilerService,
		Objects: object.NewRegistry(object.TempDirectoryLoader{}, object.HTTPDownloader{
			AllowedHosts: hostSet(os.Getenv("JUDGE_OBJECT_HOSTS")),
			MaxBytes:     int64(envInt("JUDGE_MAX_OBJECT_BYTES", 512<<20)),
		}),
		Runner: runner, GroupRunner: groupRunner, Allocator: scheduler.NewCPUAllocator(cpus),
		WorkRoot: workRoot, MaxConcurrent: maxConcurrent,
	}
	consumerName := envOr("JUDGE_CONSUMER", hostname())
	consumer := &stream.RedisConsumer{
		Client: client, Stream: jobStream, Group: group, Consumer: consumerName,
		ClaimAfter: envDuration("JUDGE_CLAIM_AFTER", time.Minute),
	}
	worker := runtime.Worker{
		Consumer: consumer,
		Publisher: stream.RedisPublisher{
			Client: client, Stream: resultStream,
			Idempotency: envOr("JUDGE_RESULT_IDEMPOTENCY_PREFIX", "oj:idempotency:judge-result"),
			TTL:         envDuration("JUDGE_RESULT_IDEMPOTENCY_TTL", 24*time.Hour),
		},
		DeadLetter: stream.RedisDeadLetterPublisher{Client: client, Stream: deadStream},
		Service:    service, Logger: logger, Metrics: &observability.Metrics{},
		PublishRetries: envInt("JUDGE_PUBLISH_RETRIES", 3),
		ReclaimEvery:   envDuration("JUDGE_RECLAIM_EVERY", 30*time.Second),
	}
	logger.Info("judge worker started", "cpus", len(cpus), "sandbox", sandboxName,
		"consumer", consumerName, "schema_version", judge.SchemaVersion)
	if err := worker.Run(ctx); err != nil {
		logger.Error("judge worker stopped", "error", err)
		os.Exit(1)
	}
}

func executorRegistry() *executor.Registry {
	return executor.DefaultRegistry()
}

func createGroup(ctx context.Context, client *redis.Client, streamName, group string) error {
	err := client.XGroupCreateMkStream(ctx, streamName, group, "$").Err()
	if err == nil {
		return nil
	}
	if strings.Contains(strings.ToLower(err.Error()), "busygroup") {
		return nil
	}
	return err
}

func configureSandbox(logger observability.Logger) (sandbox.Runner, sandbox.GroupRunner, string, error) {
	kind := envOr("JUDGE_SANDBOX", "isolate")
	switch kind {
	case "isolate":
		binary := envOr("JUDGE_ISOLATE", "/usr/bin/isolate")
		if _, err := exec.LookPath(binary); err != nil {
			return nil, nil, "", fmt.Errorf("isolate sandbox %q is unavailable", binary)
		}
		boxBase := envInt("JUDGE_ISOLATE_BOX_BASE", 100+(os.Getpid()%50)*16)
		if boxBase < 0 || boxBase > 983 {
			return nil, nil, "", errors.New("JUDGE_ISOLATE_BOX_BASE must be between 0 and 983")
		}
		runner := sandbox.NewIsolateRunner(binary, boxBase)
		return runner, sandbox.NewGroupRunner(runner), runner.Name(), nil
	case "local":
		if envOr("JUDGE_ALLOW_INSECURE_SANDBOX", "") != "1" {
			return nil, nil, "", errors.New("local sandbox requires JUDGE_ALLOW_INSECURE_SANDBOX=1")
		}
		logger.Error("local sandbox is enabled; use only for isolated tests", "sandbox", "local-insecure")
		local := sandbox.LocalRunner{AllowInsecure: true}
		return local, local, local.Name(), nil
	default:
		return nil, nil, "", fmt.Errorf("unsupported JUDGE_SANDBOX %q", kind)
	}
}

func languageDefinitions() (map[string]compiler.Language, error) {
	path := envOr("JUDGE_LANGUAGES", "configs/languages/languages.json")
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	declarative, err := languages.Load(f)
	if err != nil {
		return nil, err
	}
	result := make(map[string]compiler.Language, len(declarative))
	for name, definition := range declarative {
		if len(definition.SourceExtensions) == 0 {
			return nil, fmt.Errorf("language %q has no source extension", name)
		}
		extension := definition.SourceExtensions[0]
		if len(extension) < 2 || !strings.HasPrefix(extension, ".") || strings.ContainsAny(extension, `/\`) {
			return nil, fmt.Errorf("language %q has an invalid source extension", name)
		}
		if len(definition.Run) == 0 {
			return nil, fmt.Errorf("language %q has no run command", name)
		}
		if len(definition.Compile) > 0 && !hasPlaceholders(definition.Compile, "source", "output") {
			return nil, fmt.Errorf("language %q compile command must use {source} and {output}", name)
		}
		runPlaceholder := "binary"
		if len(definition.Compile) == 0 {
			runPlaceholder = "source"
		}
		if !hasPlaceholders(definition.Run, runPlaceholder) {
			return nil, fmt.Errorf("language %q run command must use {%s}", name, runPlaceholder)
		}
		lang := compiler.Language{
			Name: definition.Name, Extension: extension,
			Compile: definition.Compile, Run: definition.Run,
			Interpreted: len(definition.Compile) == 0,
		}
		if len(lang.Compile) > 0 {
			absolute, err := absoluteProgram(lang.Compile[0])
			if err != nil {
				return nil, err
			}
			lang.Compile = append([]string{absolute}, lang.Compile[1:]...)
		}
		if lang.Interpreted {
			absolute, err := absoluteProgram(lang.Run[0])
			if err != nil {
				return nil, err
			}
			lang.Run = append([]string{absolute}, lang.Run[1:]...)
		}
		result[name] = lang
	}
	if len(result) == 0 {
		return nil, errors.New("language configuration is empty")
	}
	return result, nil
}

func absoluteProgram(program string) (string, error) {
	if filepath.IsAbs(program) {
		if _, err := os.Stat(program); err != nil {
			return "", fmt.Errorf("configured program %q is unavailable", program)
		}
		return program, nil
	}
	absolute, err := exec.LookPath(program)
	if err != nil {
		return "", fmt.Errorf("configured program %q is unavailable", program)
	}
	return absolute, nil
}

func defaultToolchainTag() string {
	return "declarative-config-v2"
}

func hostname() string {
	value, err := os.Hostname()
	if err != nil || value == "" {
		return "judge-worker"
	}
	return value
}

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func envInt(key string, fallback int) int {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback
	}
	n, err := strconv.Atoi(value)
	if err != nil || n <= 0 {
		return fallback
	}
	return n
}

func envDuration(key string, fallback time.Duration) time.Duration {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback
	}
	d, err := time.ParseDuration(value)
	if err != nil || d <= 0 {
		return fallback
	}
	return d
}

func parseCPUs(value string) []int {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	var cpus []int
	seen := map[int]bool{}
	for _, item := range strings.Split(value, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(item))
		if err != nil || n < 0 || seen[n] {
			continue
		}
		seen[n] = true
		cpus = append(cpus, n)
	}
	return cpus
}

func validateCPUs(cpus []int) error {
	for _, cpu := range cpus {
		path := filepath.Join("/sys/devices/system/cpu", fmt.Sprintf("cpu%d", cpu))
		if _, err := os.Stat(path); err != nil {
			return fmt.Errorf("CPU %d is unavailable", cpu)
		}
	}
	return nil
}

func hostSet(value string) map[string]bool {
	result := make(map[string]bool)
	for _, item := range strings.Split(value, ",") {
		item = strings.ToLower(strings.TrimSpace(item))
		if item != "" {
			result[item] = true
		}
	}
	return result
}

func preparePrivateRoot(raw string) error {
	if raw == "" {
		return errors.New("root is required")
	}
	root, err := filepath.Abs(raw)
	if err != nil {
		return err
	}
	root = filepath.Clean(root)
	if root == "/" || root == os.TempDir() || root == "/tmp/problem" || strings.HasPrefix(root, "/tmp/problem/") {
		return errors.New("root must be a dedicated private directory outside /tmp/problem")
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() {
		return errors.New("root is not a directory")
	}
	if resolved, err := filepath.EvalSymlinks(root); err != nil || resolved != root {
		return errors.New("root must not contain a symlink")
	}
	if err := os.Chmod(root, 0700); err != nil {
		return err
	}
	return nil
}

func hasPlaceholders(values []string, names ...string) bool {
	for _, name := range names {
		found := false
		for _, value := range values {
			if strings.Contains(value, "{"+name+"}") {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
