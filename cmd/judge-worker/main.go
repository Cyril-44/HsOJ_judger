package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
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
	"github.com/cyril/HsOJ_judger/internal/safefile"
	"github.com/cyril/HsOJ_judger/internal/sandbox"
	"github.com/cyril/HsOJ_judger/internal/scheduler"
	"github.com/cyril/HsOJ_judger/internal/stream"
	"github.com/joho/godotenv"
	"github.com/redis/go-redis/v9"
	"golang.org/x/sys/unix"
)

func main() {
	logger := observability.StdLogger{Logger: log.Default()}
	if os.Geteuid() == 0 {
		logger.Error("judge worker must run as an unprivileged OS user; isolate supplies its own privileged helper")
		os.Exit(2)
	}
	if err := loadEnv(".env"); err != nil {
		logger.Error("cannot load .env; check file permissions and syntax")
		os.Exit(2)
	}
	workerID := workerIdentity()
	if workerID == "" {
		logger.Error("JUDGE_WORKER_ID must be a canonical UUID")
		os.Exit(2)
	}
	cpuOption := flag.String("cpus", os.Getenv("JUDGE_CPUS"), "CPU IDs/ranges, for example 2,4-7 (overrides JUDGE_CPUS)")
	parallelOption := flag.String("parallelism", envOr("JUDGE_MAX_CONCURRENT_CASES", "1"), "parallel testcases; 1 runs sequentially")
	flag.Parse()
	cpus, err := parseCPUs(*cpuOption)
	if err != nil {
		logger.Error("JUDGE_CPUS is invalid", "error", err)
		os.Exit(2)
	}
	if len(cpus) == 0 {
		logger.Error("JUDGE_CPUS is required; refusing to use an unbounded host CPU set")
		os.Exit(2)
	}
	compileCPUs, err := parseCPUs(os.Getenv("JUDGE_COMPILE_CPUS"))
	if err != nil {
		logger.Error("JUDGE_COMPILE_CPUS is invalid", "error", err)
		os.Exit(2)
	}
	if err := validateCPUs(cpus, compileCPUs); err != nil {
		logger.Error("invalid worker CPU assignment", "error", err)
		os.Exit(2)
	}
	maxConcurrent, err := parseParallelism(*parallelOption, len(cpus))
	if err != nil {
		logger.Error("parallelism must be between 1 and the number of configured CPUs")
		os.Exit(2)
	}
	resources, err := readResourceLimits()
	if err != nil {
		logger.Error("invalid worker resource limits", "error", err)
		os.Exit(2)
	}
	redisURL := envOr("REDIS_URL", "")
	if redisURL == "" {
		logger.Error("REDIS_URL is required; refusing to start without Redis Streams")
		os.Exit(2)
	}
	options, err := redis.ParseURL(redisURL)
	if err != nil {
		// URL parsing errors can include the original username/password.
		logger.Error("invalid REDIS_URL; expected a valid redis:// or rediss:// connection URI")
		os.Exit(2)
	}
	options.ContextTimeoutEnabled = true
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
	objectCacheRoot := envOr("JUDGE_OBJECT_CACHE", workRoot+"/object-cache")
	if err := preparePrivateRoot(workRoot); err != nil {
		logger.Error("configure work root failed", "error", err)
		os.Exit(1)
	}
	if err := preparePrivateRoot(cacheRoot); err != nil {
		logger.Error("configure compile cache failed", "error", err)
		os.Exit(1)
	}
	objectCache, err := object.NewCache(
		objectCacheRoot,
		resources.objectBytes,
		int(resources.objectItems),
	)
	if err != nil {
		logger.Error("configure object micro-cache failed", "error", err)
		os.Exit(1)
	}
	if err := compiler.PruneCache(cacheRoot,
		resources.compileBytes,
		int(resources.compileItems),
	); err != nil {
		logger.Error("prune compile cache failed", "error", err)
		os.Exit(1)
	}
	compilerService := compiler.FileService{
		Runner: runner, CacheRoot: cacheRoot, Languages: definitions,
		ToolchainTag:  envOr("JUDGE_TOOLCHAIN_TAG", defaultToolchainTag()),
		CacheMaxBytes: resources.compileBytes,
		CacheMaxItems: int(resources.compileItems),
	}
	minioLoader, err := configureStorage()
	if err != nil {
		logger.Error("object storage configuration failed", "error", err)
		os.Exit(2)
	}
	artifactStore, err := configureArtifactStore()
	if err != nil {
		logger.Error("artifact storage configuration failed", "error", err)
		os.Exit(2)
	}
	testlibDir, testlibSHA, err := prepareTestlib()
	if err != nil {
		logger.Error("testlib configuration failed", "error", err)
		os.Exit(2)
	}
	var compileAllocator *scheduler.CPUAllocator
	if len(compileCPUs) > 0 {
		compileAllocator = scheduler.NewCPUAllocator(compileCPUs)
	}
	service := runtime.JudgeService{
		Executors: executorRegistry(), Compiler: compilerService,
		Objects:     object.NewRegistry(minioLoader),
		ObjectCache: objectCache,
		Artifacts:   artifactStore,
		Runner:      runner, GroupRunner: groupRunner,
		Allocator: scheduler.NewCPUAllocator(cpus), CompileAllocator: compileAllocator,
		WorkRoot: workRoot, MaxConcurrent: maxConcurrent,
		TestlibDir: testlibDir, TestlibSHA: testlibSHA,
		MaxFileBytes:           resources.fileBytes,
		MaxMemoryBytes:         resources.memoryBytes,
		TotalMemoryBudgetBytes: resources.totalMemory,
	}
	consumerName := envOr("JUDGE_CONSUMER", hostname()+"-"+strconv.Itoa(os.Getpid()))
	consumer := &stream.RedisConsumer{
		Client: client, Stream: jobStream, Group: group, Consumer: consumerName,
		ClaimAfter: envDuration("JUDGE_CLAIM_AFTER", time.Minute), FrozenWorkerID: workerID,
	}
	worker := runtime.Worker{
		Consumer: consumer, TerminationLookup: (stream.TerminationLookup{Client: client}).Terminated,
		Publisher: stream.RedisPublisher{
			Client: client, Stream: resultStream,
			Idempotency: envOr("JUDGE_RESULT_IDEMPOTENCY_PREFIX", "oj:idempotency:judge-result"),
			TTL:         envDuration("JUDGE_RESULT_IDEMPOTENCY_TTL", 24*time.Hour),
		},
		DeadLetter: stream.RedisDeadLetterPublisher{Client: client, Stream: deadStream},
		Service:    service, Logger: logger, Metrics: &observability.Metrics{},
		PublishRetries: envInt("JUDGE_PUBLISH_RETRIES", 3),
		ReclaimEvery:   envDuration("JUDGE_RECLAIM_EVERY", 30*time.Second),
		FreezeLookup: func(checkCtx context.Context) (bool, error) {
			return client.SIsMember(checkCtx, workerFreezeSetKey, workerID).Result()
		},
	}
	logger.Info("judge worker started", "cpus", cpus, "parallel_cases", maxConcurrent, "compile_cpus", compileCPUs, "sandbox", sandboxName,
		"consumer", consumerName, "max_memory_bytes", service.MaxMemoryBytes,
		"total_memory_budget_bytes", service.TotalMemoryBudgetBytes, "object_cache_max_bytes", objectCache.MaxBytes(), "object_cache_max_items", objectCache.MaxItems())
	heartbeat := newWorkerHeartbeat(consumerName, cpus, maxConcurrent, sandboxName, service, time.Now())
	go runWorkerHeartbeat(ctx, client, heartbeat, logger)
	if err := worker.Run(ctx); err != nil {
		logger.Error("judge worker stopped", "error", err)
		os.Exit(1)
	}
}

func configureArtifactStore() (*object.MinioArtifactStore, error) {
	accessKey := strings.TrimSpace(os.Getenv("JUDGE_S3_ACCESS_KEY"))
	secretKey := strings.TrimSpace(os.Getenv("JUDGE_S3_SECRET_KEY"))
	endpoint := strings.TrimSpace(os.Getenv("JUDGE_S3_ENDPOINT"))
	if accessKey == "" || secretKey == "" || endpoint == "" {
		return nil, errors.New("JUDGE_S3_ACCESS_KEY, JUDGE_S3_SECRET_KEY and JUDGE_S3_ENDPOINT are required")
	}
	secure, err := strconv.ParseBool(envOr("JUDGE_S3_USE_SSL", "true"))
	if err != nil {
		return nil, errors.New("JUDGE_S3_USE_SSL must be a boolean")
	}
	bucket := strings.TrimSpace(envOr("JUDGE_ARTIFACT_BUCKET", "hsoj-judge-artifacts"))
	if bucket == strings.TrimSpace(os.Getenv("JUDGE_S3_BUCKET")) {
		return nil, errors.New("JUDGE_ARTIFACT_BUCKET must be separate from JUDGE_S3_BUCKET")
	}
	return &object.MinioArtifactStore{AccessKey: accessKey, SecretKey: secretKey,
		Region: envOr("JUDGE_S3_REGION", ""), Endpoint: endpoint, Bucket: bucket, UseSSL: secure,
		PutTimeout: envDuration("JUDGE_ARTIFACT_PUT_TIMEOUT", 90*time.Second)}, nil
}

// loadEnv preserves existing environment variables and allows deployments
// configured entirely through the environment to omit the file.
func loadEnv(path string) error {
	f, err := safefile.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Getuid() || info.Mode().Perm()&0077 != 0 {
		return errors.New("dotenv must belong to the worker user and deny group/other access")
	}
	values, err := godotenv.Parse(f)
	if err != nil {
		return err
	}
	for key, value := range values {
		if _, exists := os.LookupEnv(key); !exists {
			if err := os.Setenv(key, value); err != nil {
				return err
			}
		}
	}
	return nil
}

func executorRegistry() *executor.Registry {
	return executor.DefaultRegistry()
}

func createGroup(ctx context.Context, client *redis.Client, streamName, group string) error {
	err := client.XGroupCreateMkStream(ctx, streamName, group, "0-0").Err()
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
		if runner.Taskset == "" {
			return nil, nil, "", errors.New("taskset is required for CPU affinity")
		}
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
		buildCommands := append(append([]string{}, definition.Compile...), definition.Package...)
		if len(definition.Compile) > 0 && (!hasPlaceholders(definition.Compile, "source") || !hasPlaceholders(buildCommands, "output")) {
			return nil, fmt.Errorf("language %q build commands must use {source} and {output}", name)
		}
		if definition.SourceName != "" && (filepath.Base(definition.SourceName) != definition.SourceName || definition.SourceName == "." || strings.ContainsAny(definition.SourceName, `/\\`)) {
			return nil, fmt.Errorf("language %q has an invalid source filename", name)
		}
		runPlaceholder := "binary"
		if len(definition.Compile) == 0 {
			runPlaceholder = "source"
		}
		if !hasPlaceholders(definition.Run, runPlaceholder) {
			return nil, fmt.Errorf("language %q run command must use {%s}", name, runPlaceholder)
		}
		lang := compiler.FromDefinition(definition)
		versions := append([]string{""}, lang.Versions...)
		for _, version := range versions {
			resolved, err := lang.ForVersion(version)
			if err != nil {
				return nil, err
			}
			for _, command := range [][]string{resolved.Compile, resolved.Package, resolved.Run} {
				if len(command) > 0 && command[0] != "{binary}" {
					if !filepath.IsAbs(command[0]) {
						return nil, fmt.Errorf("language %q requires absolute tool paths", name)
					}
					if _, err := absoluteProgram(command[0]); err != nil {
						return nil, err
					}
				}
			}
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
	return "declarative-config-v3"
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

type resourceLimits struct {
	objectBytes, objectItems, compileBytes, compileItems int64
	fileBytes, memoryBytes, totalMemory                  int64
}

func readResourceLimits() (resourceLimits, error) {
	r := resourceLimits{
		objectBytes: object.DefaultCacheMaxBytes, objectItems: object.DefaultCacheMaxItems,
		compileBytes: 256 << 20, compileItems: 4096, fileBytes: 1 << 30,
		memoryBytes: runtime.DefaultMaxMemoryBytes, totalMemory: scheduler.DefaultMemoryBudget,
	}
	for key, dest := range map[string]*int64{
		"JUDGE_OBJECT_CACHE_MAX_BYTES": &r.objectBytes, "JUDGE_OBJECT_CACHE_MAX_ITEMS": &r.objectItems,
		"JUDGE_COMPILE_CACHE_MAX_BYTES": &r.compileBytes, "JUDGE_COMPILE_CACHE_MAX_ITEMS": &r.compileItems,
		"JUDGE_MAX_FILE_BYTES": &r.fileBytes, "JUDGE_MAX_MEMORY_BYTES": &r.memoryBytes,
		"JUDGE_TOTAL_MEMORY_BUDGET_BYTES": &r.totalMemory,
	} {
		raw, ok := os.LookupEnv(key)
		if !ok {
			continue
		}
		n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil || n <= 0 || int64(int(n)) != n {
			return resourceLimits{}, fmt.Errorf("%s must be a positive integer", key)
		}
		*dest = n
	}
	if r.memoryBytes > r.totalMemory {
		return resourceLimits{}, errors.New("JUDGE_MAX_MEMORY_BYTES exceeds JUDGE_TOTAL_MEMORY_BUDGET_BYTES")
	}
	return r, nil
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

func parseCPUs(value string) ([]int, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	var cpus []int
	seen := map[int]bool{}
	for _, item := range strings.Split(value, ",") {
		bounds := strings.Split(strings.TrimSpace(item), "-")
		if len(bounds) > 2 {
			return nil, errors.New("invalid CPU range")
		}
		first, err := strconv.Atoi(bounds[0])
		if err != nil || first < 0 || first >= 1024 {
			return nil, errors.New("CPU IDs must be between 0 and 1023")
		}
		last := first
		if len(bounds) == 2 {
			last, err = strconv.Atoi(bounds[1])
			if err != nil || last < first || last >= 1024 {
				return nil, errors.New("invalid CPU range")
			}
		}
		for n := first; n <= last; n++ {
			if !seen[n] {
				seen[n] = true
				cpus = append(cpus, n)
			}
		}
	}
	return cpus, nil
}

func validateCPUs(cpus, compileCPUs []int) error {
	goruntime.LockOSThread()
	defer goruntime.UnlockOSThread()
	var original unix.CPUSet
	if err := unix.SchedGetaffinity(0, &original); err != nil {
		return fmt.Errorf("read CPU affinity: %w", err)
	}
	allowed := original
	if len(compileCPUs) > 0 {
		// The worker can inherit a narrower CPUAffinity than the service's
		// cpuset. Probe the same affinity change taskset will make for cases.
		var requested unix.CPUSet
		for _, cpu := range cpus {
			requested.Set(cpu)
		}
		for _, cpu := range compileCPUs {
			if requested.IsSet(cpu) || !original.IsSet(cpu) {
				return fmt.Errorf("compile CPU %d must be in the worker affinity and outside JUDGE_CPUS", cpu)
			}
		}
		if err := unix.SchedSetaffinity(0, &requested); err != nil {
			return fmt.Errorf("probe case CPU affinity: %w", err)
		}
		readErr := unix.SchedGetaffinity(0, &allowed)
		if err := unix.SchedSetaffinity(0, &original); err != nil {
			return fmt.Errorf("restore worker CPU affinity: %w", err)
		}
		if readErr != nil {
			return fmt.Errorf("read case CPU affinity: %w", readErr)
		}
	}
	for _, cpu := range cpus {
		if cpu < 0 || cpu >= 1024 || !allowed.IsSet(cpu) {
			return fmt.Errorf("CPU %d is outside this service's allowed CPU set", cpu)
		}
		path := filepath.Join("/sys/devices/system/cpu", fmt.Sprintf("cpu%d", cpu))
		if _, err := os.Stat(path); err != nil {
			return fmt.Errorf("CPU %d is unavailable", cpu)
		}
	}
	return nil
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
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || int(stat.Uid) != os.Getuid() {
		return errors.New("root must belong to the worker OS user")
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

// configureStorage builds the MinIO loader from worker-private credentials.
// Jobs carry only the non-secret endpoint/bucket pointer; the keys never
// travel inside a job message.
func configureStorage() (*object.MinioLoader, error) {
	accessKey := strings.TrimSpace(os.Getenv("JUDGE_S3_ACCESS_KEY"))
	secretKey := strings.TrimSpace(os.Getenv("JUDGE_S3_SECRET_KEY"))
	if accessKey == "" || secretKey == "" {
		return nil, errors.New("JUDGE_S3_ACCESS_KEY and JUDGE_S3_SECRET_KEY are required")
	}
	endpoint := strings.TrimSpace(os.Getenv("JUDGE_S3_ENDPOINT"))
	bucket := strings.TrimSpace(os.Getenv("JUDGE_S3_BUCKET"))
	secure, err := strconv.ParseBool(envOr("JUDGE_S3_USE_SSL", "true"))
	if endpoint == "" || bucket == "" || err != nil {
		return nil, errors.New("JUDGE_S3_ENDPOINT, JUDGE_S3_BUCKET and valid JUDGE_S3_USE_SSL are required")
	}
	return &object.MinioLoader{
		AccessKey:  accessKey,
		SecretKey:  secretKey,
		Region:     envOr("JUDGE_S3_REGION", ""),
		Storage:    judge.StorageSpec{Kind: judge.StorageMinio, Endpoint: endpoint, Bucket: bucket, UseSSL: secure},
		GetTimeout: envDuration("JUDGE_S3_GET_TIMEOUT", 60*time.Second),
	}, nil
}

// prepareTestlib resolves the vendored testlib.h directory and its digest.
func prepareTestlib() (string, string, error) {
	dir := envOr("JUDGE_TESTLIB_DIR", "assets/testlib")
	if !filepath.IsAbs(dir) {
		if absolute, err := filepath.Abs(dir); err == nil {
			dir = absolute
		} else {
			return "", "", err
		}
	}
	// Resolve the trusted deployment's version link once. File copies crossing
	// the workspace boundary deliberately reject links in every path component.
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", "", fmt.Errorf("testlib directory is unavailable: %w", err)
	}
	dir = resolved
	header := filepath.Join(dir, "testlib.h")
	data, err := os.ReadFile(header)
	if err != nil {
		return "", "", fmt.Errorf("testlib.h is unavailable: %w", err)
	}
	sum := sha256.Sum256(data)
	return dir, hex.EncodeToString(sum[:]), nil
}

func parseParallelism(raw string, cpuCount int) (int, error) {
	count, err := strconv.Atoi(raw)
	if err != nil || count < 1 || count > cpuCount {
		return 0, errors.New("parallelism must be between 1 and the number of configured CPUs")
	}
	return count, nil
}
