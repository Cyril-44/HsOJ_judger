# HsOJ Judge Worker

这是 HsOJ 的 Redis Streams 评测 Worker。它只消费 `judge.job`、执行沙箱内编译/评测、最终发布一次 `judge.job_result`；不连接业务数据库，不暴露业务 HTTP 接口，也不执行用户提供的 shell 字符串。

## 协议

当前协议为 **schema version 2**。Worker 拒绝 v1 envelope，API 与 Worker 必须同时升级。完整字段约束见 [`api/judge-protocol.schema.json`](api/judge-protocol.schema.json)。

任务 envelope：

```json
{
  "schema_version": 2,
  "message_type": "judge.job",
  "payload": { "...": "internal/judge.Job" }
}
```

结果 envelope 使用 `schema_version: 2`、`message_type: "judge.job_result"`，payload 是 `internal/judge.JobResult`。终态结果满足：

- `job_id`、`run_id`、`attempt` 与输入一致；
- `case_count == len(case_results)`；
- `case_results[i].case_no == i + 1`；
- 每个测试点结果的 `job_id/run_id/case_id` 一致且非空；
- `total_time_ms` 为测试点时间合计，`peak_memory_kb` 为测试点内存峰值；
- verdict 只使用小写规范值：`accepted`、`wrong_answer`、`time_limit`、`memory_limit`、`output_limit_exceeded`、`runtime_error`、`compile_error`、`system_error`。

### 对象传输

第一阶段使用临时目录：

```text
transfer.kind = temp_directory
transfer.root_path = /tmp/problem/<submissionId>/<revisionNo>/
ObjectRef.transfer_kind = temp_file
ObjectRef.path = 相对 root 的安全路径
```

Worker 通过 `Job.ResolveTempObject` 的等价安全解析和 `openat(..., O_NOFOLLOW)` 逐级打开对象，拒绝绝对路径、`..`、`.`、重复分隔符、空路径、符号链接和 root 外路径。读取前后都会校验 size 与 SHA-256，并重新校验落盘副本。对象内容不会进入日志，也不会被拼成命令；所有编译和运行命令都来自部署配置的固定参数数组。

对象加载抽象为 `temp_directory` / `http_download` / future `remote_adapter`。HTTP 下载器要求部署显式配置 HTTPS host allowlist，并跟随重定向时逐跳复查 allowlist。

## 题型

执行器通过注册表分发；新增题型实现 `executor.Executor` 后注册，不需要修改 Worker 主循环。

| kind | 行为 |
| --- | --- |
| `traditional` | 编译提交，逐测试点运行，默认精确比对，checker JSON 可扩展 exact/token/custom |
| `interactive` | 用户进程与 interactor 通过显式 stdio 协议通信，二者均在独立沙箱中运行 |
| `communication` | 校验 `participants >= 2`，为多个角色提供独立进程、管道或 UNIX socket broker、握手、回合与整体超时 |
| `output_only` | 不运行传统提交程序，校验答案对象；测试点禁止携带 input |

传统题支持依赖组、分组权重、组内全对才获得组权重、并发测试点和每测试点干净沙箱。其他题型按依赖拓扑顺序执行。

通信题的握手线为 `HELLO <role>\n`。socket 模式由 broker 校验；pipes 模式由 Worker 校验后把各角色的握手线转发给其他角色，再按配置的 `turns` 轮流转发后续行。

## Redis Streams

默认值：

| 用途 | 环境变量 | 默认值 |
| --- | --- | --- |
| 任务流 | `JUDGE_JOBS_STREAM` | `oj:judge:jobs` |
| consumer group | `JUDGE_GROUP` | `judge-workers` |
| consumer | `JUDGE_CONSUMER` | 主机名 |
| 结果流 | `JUDGE_RESULTS_STREAM` | `oj:judge:results` |
| 死信流 | `JUDGE_DEAD_STREAM` | `oj:judge:dead` |

主循环顺序是：

1. `XREADGROUP` 获取消息；
2. 解析并执行；
3. 使用 Redis Lua 以 `job_id:run_id:attempt` 为幂等键原子 `XADD + SET` 结果；
4. 只有结果或 malformed 死信成功写入后才 `XACK`；
5. 周期性 `XAUTOCLAIM` reclaim 空闲 pending 消息。

解析失败、身份字段无法构造合规结果、case 身份重复或测试规模超限的消息写入死信后 ACK；其他可构造终态的校验失败会发布 `system_error`，避免 API 永久等待。发布失败会保留输入消息 pending，由 reclaim 重试；幂等键防止重复发布结果。

## 安全边界

- 生产默认使用 isolate 的 namespace/cgroup 环境，禁用网络，限制 CPU、wall time、内存、输出、进程数和 CPU 绑定；
- 编译、传统运行、checker、interactor 和每个 participant 都经过同一个 runner 抽象进入沙箱；
- 每个测试点/逻辑 run 使用独立私有目录，终态后删除；
- expected output、测试输入和程序目录对提交进程只读或不可见，输出写入受限文件；
- 编译产物按 source SHA-256 + language/toolchain fingerprint 缓存，并复制到每个 job/run 的独立工作目录；缓存有校验文件和容量/数量上限；
- Worker 不做 open-source、团队、admin 等授权判断，也不向客户端返回源码。

本地 runner 只用于测试，必须显式设置 `JUDGE_SANDBOX=local` 和 `JUDGE_ALLOW_INSECURE_SANDBOX=1`；生产不要开启。

## 启动

```bash
REDIS_URL='redis://127.0.0.1:6379/0' \
JUDGE_CPUS='2,3' \
JUDGE_CONSUMER='worker-1' \
JUDGE_LANGUAGES="$PWD/configs/languages/languages.json" \
go run ./cmd/judge-worker
```

常用配置：

| 变量 | 默认 | 说明 |
| --- | --- | --- |
| `JUDGE_ISOLATE` | `/usr/bin/isolate` | isolate 可执行文件 |
| `JUDGE_ISOLATE_BOX_BASE` | 按 PID 派生 | 当前进程的 isolate box 区间，16 个；同机多 Worker 必须显式配置互不重叠的区间 |
| `JUDGE_WORK_ROOT` | `/tmp/hs-oj-work` | Worker 私有工作目录，不能位于 `/tmp/problem` |
| `JUDGE_COMPILE_CACHE` | `$JUDGE_WORK_ROOT/compile-cache` | 编译缓存 |
| `JUDGE_COMPILE_CACHE_MAX_BYTES` | 8 GiB | 缓存字节上限 |
| `JUDGE_COMPILE_CACHE_MAX_ITEMS` | 4096 | 缓存条目上限 |
| `JUDGE_MAX_CONCURRENT_CASES` | 1 | 不超过配置 CPU 数 |
| `JUDGE_CLAIM_AFTER` | `1m` | pending reclaim 最小空闲 |
| `JUDGE_RECLAIM_EVERY` | `30s` | reclaim 周期 |
| `JUDGE_RESULT_IDEMPOTENCY_TTL` | `24h` | 结果幂等键 TTL |
| `JUDGE_OBJECT_HOSTS` | 空 | HTTPS 对象下载 host allowlist；非 443 端口需写 `host:port` |
| `JUDGE_MAX_OBJECT_BYTES` | 512 MiB | 单对象上限 |

## 手动测试任务

准备对象：

```bash
root=/tmp/problem/submission-1/1
mkdir -p "$root"
printf 'print(input(), end="")\n' > "$root/main.py"
printf 'ok\n' > "$root/input.txt"
printf 'ok\n' > "$root/expected.txt"
```

发布任务（payload 需单行 JSON；下面的缩进仅为可读性）：

```text
XADD oj:judge:jobs '*' schema_version 2 message_type judge.job payload '{
  "job_id":"job-1",
  "submission_id":"submission-1",
  "revision_no":1,
  "run_id":"run-1",
  "attempt":1,
  "problem_id":"problem-1",
  "problem_type":"traditional",
  "language":"python",
  "source":{"transfer_kind":"temp_file","path":"main.py","sha256":"cea4d6570efbb42d7d35b40ab0e4c1e7cc6bab8cfac2bcd5ced4b7816ab834e6","size_bytes":23},
  "tests":[{"case_id":"case-1","input":{"transfer_kind":"temp_file","path":"input.txt","sha256":"dc51b8c96c2d745df3bd5590d990230a482fd247123599548e0632fdbf97fc22","size_bytes":3},"expected_output":{"transfer_kind":"temp_file","path":"expected.txt","sha256":"dc51b8c96c2d745df3bd5590d990230a482fd247123599548e0632fdbf97fc22","size_bytes":3}}],
  "limits":{"cpu_ms":2000,"wall_ms":5000,"memory_bytes":268435456,"output_bytes":10485760,"processes":64},
  "transfer":{"kind":"temp_directory","root_path":"/tmp/problem/submission-1/1"}
}'
```

读取结果：

```bash
redis-cli XRANGE oj:judge:results - +
```

## 开发与测试

```bash
go test ./...
go vet ./...
```

测试覆盖传统题、交互题、通信题、output-only、依赖组/分组权重、超时、内存超限、输出超限、checker 失败、checksum 不匹配和路径逃逸。当前执行环境若禁止 UNIX domain socket，socket 集成测试会明确 SKIP；生产 runner 不受该测试环境影响。
