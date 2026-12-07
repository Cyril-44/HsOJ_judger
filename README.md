# HsOJ Judge Worker

HsOJ 的评测服务：从 Redis Streams 接收任务，在沙箱中编译和运行程序，再发布评测结果。不连接业务数据库，不提供业务 HTTP 接口。

部署加固的准备文件、执行命令、验证及回滚见 [本机部署方案](deploy/README.zh-CN.md)。

```text
judge.job → 编译 → 沙箱评测 → judge.job_result
```

## 本机 systemd 服务

本机评测使用系统级 `hsoj-judge.service`，以专用账户运行：

```bash
systemctl status hsoj-judge.service
journalctl -u hsoj-judge.service -f
sudo systemctl restart hsoj-judge.service
```

旧用户级 `hsoj-judge-worker.service` 已停用。它的开发配置不含生产 Redis 认证，误启动会报 `NOAUTH`；本机已添加启动条件，在系统级评测服务配置存在时跳过旧服务。API 仍是用户级服务，使用 `systemctl --user status hsoj-api.service` 查看。完整命令与回滚说明见 [部署文档](deploy/README.zh-CN.md#日常服务管理)。

## 快速开始

运行环境：Linux（支持 openat2）、Go 1.26.11+、Redis、isolate，以及所需语言的编译器或解释器。

在项目根目录执行：

```bash
install -m 600 .env.example .env
```

按 [配置模板](.env.example) 中的注释编辑 `.env`，使用专用普通用户（具备 isolate 执行权限）启动：

```bash
go run ./cmd/judge-worker
```

## 支持的题型

| 题型 | 说明 |
| --- | --- |
| `traditional` | 编译运行；checker 支持 `default`（忽略行末空白/文末换行）、`token`（忽略全部空白）、`testlib` |
| `interactive` | 提交程序与 testlib interactor（`registerInteraction`，argv = input/交互器输出/answer 副本，stdio 双向管道）交互 |
| `communication` | `dual_source`：A/B 两份程序；`single_source`：源码与 harness 链接；`shared_source`：同一份完整代码编译一次。前两种由同一个 interactor 使用独立管道，A 退出后启动 B，耗时返回 A、B 及总和；single_source 只运行一次，按普通交互题处理 |
| `output_only` | 每测试点通过 submission UUID 选择对应答案文件，sources 为空；与 answer 按比对策略判分，checker 同 traditional |

通用装配（所有题型）：`config.headers[]` 头文件落盘（`#include "name"` 直达）、`config.wrap`（prepend/append 包裹源码）。testlib checker/interactor/harness 编译走共享缓存（键含 testlib.h 内容哈希）。所有题型以测试点为单位，跨 Subtask、跨提交共享线程池与指定 CPU；编译同样占用执行槽，分组计分和依赖由 API 汇总。配置及调度细节见 [实时评测与并行执行](docs/realtime-judging.md)。

## 接入与可靠性

使用 **Job/Progress schema version 3** 和 **terminal Result schema version 4**，与 v2 完全不兼容（v2 的 `transfer` 块与本地路径资产引用已移除）。任务消息 `judge.job` 与进度消息 `judge.job_progress` 使用 `schema_version=3`；终态 `judge.job_result` 使用 `schema_version=4`。Redis Stream 的 `payload` 是领域对象本身，不再二次包装；完整字段见 [协议定义](api/judge-protocol.schema.json)。

**文件传输（v3）**：所有文件以 uuid 文件表 + 对象存储指针交付——`storage = {kind:"minio", endpoint, bucket, use_ssl}`（非机密）+ `files[] = {id, kind, object_key, sha256, bytes}`；Worker 用自己的 S3 凭据（`JUDGE_S3_*` 环境变量，绝不进 job）经 GetObject 拉取并校验 sha256/bytes。所有 config/测试点引用均为 `file_id`，强校验存在性与 kind 匹配。 对象键严格等于文件 UUID，分类和版本只由后端数据库管理。

**评测产物（Result v4）**：`output_file`、`feed_file`、`stage_a_output_file`、`stderr_file`、`checker_output_file` 和顶层 `compile_file` 使用 `{id, bytes, sha256}` 引用私有 MinIO bucket；Redis 只携带有限大小的引用和元数据，不携带产物字节。对象 key 是随机 UUID，不是业务文件表 key，也没有公开 URL。对象元数据为 `hsoj-job-id`、`hsoj-run-id`、`hsoj-attempt`、`hsoj-case-id`（编译产物不带 case id）、`hsoj-kind` 和 `hsoj-sha256`；kind 为 `output`、`feed`、`stageAOutput`、`stderr`、`checkerOutput`、`compileOutput`。`JUDGE_ARTIFACT_BUCKET` 默认 `hsoj-judge-artifacts`，必须预先创建为私有 bucket，并与 `JUDGE_S3_BUCKET`（输入文件 bucket）分开；读写仍使用 Worker 固定 endpoint 和专用凭据。单个产物最多 512 MiB；编译器沙箱输出上限为 64 MiB，因此 `compile_file` 最多 64 MiB。`message` 和 `checker_message` 保留最多 4 KiB 的诊断文字，截断标志继续描述输出捕获状态。畸形消息进入死信流 `oj:judge:dead`（原始 payload 最多 64 KiB）；只有终态结果成功写入 `oj:judge:results` 后才 ACK 输入。生产评测使用 isolate 隔离进程，禁用网络并限制资源。

结果按 `job_id:run_id:attempt` 幂等发布，写入结果或死信后才确认任务。发布失败的任务保留待重试，空闲任务会被自动回收。

## 开发

```bash
go test ./...
go vet ./...
```

新增题型实现 `executor.Executor` 并注册即可。测试环境不支持 UNIX socket 时，相关集成测试会跳过。

持续验证入口：`bash ci/run.sh`（Go 竞态检查、编译与执行器/协议回归）。

目前支持网站显示的全部 14 个语言选项（五种 C++ 标准、五个 Java 版本、
C、Go、Python 3、Pascal）；工具链要求和隔离验证见 [语言支持](docs/languages.md)。

本地安全检查与修复记录见 [2026-10-14 记录](docs/security-review-2026-10-14.md)。MinIO 目标必须在 Worker 配置中固定；工作目录、缓存和凭据须由 Worker 用户独占。Redis 消费租约会在评测期间续期，只有当前任务所有者可以发布结果并确认任务。

## 通信题与交互记录

可直接使用的 Interactor、三种模式选手代码、harness、输入/答案及预期阶段
输出见 [通信题完整模板](examples/communication/README.md)。模板通过当前
通信执行器验证，涵盖正数、负数、边界值和阶段错误的输出保留。

前两种通信模式的交互器参数为 `input judging-output answer b-stdout b-stdin`。
使用 testlib 时调用 `registerInteraction(4, argv)`；A 使用标准输入输出，
`argv[4]` 读取 B 输出，`argv[5]` 写入 B 输入。一个交互器保持状态，
A 退出后 Worker 才启动 B。单次模式使用普通交互协议，仅运行一次。

普通交互题的 `tests[].record_interaction` 默认开启。记录关闭后直接使用
既有管道；开启时在现有转发协程中记录文本，最终产物写入私有对象存储。
输出资源限制仍由沙箱执行；产物上传使用固定分块和超时。
整次任务没有固定超时，测试点按题目/Subtask 配置限时；取消或失去租约仍终止任务。
CE/UKE 使用 `message`；CE 的原始编译日志通过 `compile_file` 引用，不写入 checker。

完整架构、三种提交模式及交互器示例见配套 API 仓库的
`docs/communication.md`。API、前端和 Worker 须一起更新。
