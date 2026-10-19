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

运行环境：Linux（支持 openat2）、Go 1.26.9+、Redis、isolate，以及所需语言的编译器或解释器。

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
| `interactive` | 提交程序与 testlib interactor（`registerInteraction`，argv = input/answer 副本，stdio 双向管道）交互 |
| `communication` | `dual_source`：main+partner 双程序，interactor 经角色前缀多路复用管道编排（`<role>\t<line>`，argv = input/answer）；`single_source`：harness.cpp 与用户源码链接为单一程序后按交互题运行 |
| `output_only` | 提交源码即答案文本，与 answer 按比对策略判分，checker 同 traditional |

通用装配（所有题型）：`config.headers[]` 头文件落盘（`#include "name"` 直达）、`config.wrap`（prepend/append 包裹源码）。testlib checker/interactor/harness 编译走共享缓存（键含 testlib.h 内容哈希）。传统题支持并发测试点与分组计分。

## 接入与可靠性

使用 **schema version 3**，与 v2 完全不兼容（v2 的 `transfer` 块与本地路径资产引用已移除）。任务消息为 `judge.job`（XADD 字段 `schema_version=3`、`message_type`、`payload`，payload 即 Job 对象本身，严禁二次信封包装），结果消息为 `judge.job_result`，完整字段见 [协议定义](api/judge-protocol.schema.json)。

**文件传输（v3）**：所有文件以 uuid 文件表 + 对象存储指针交付——`storage = {kind:"minio", endpoint, bucket, use_ssl}`（非机密）+ `files[] = {id, kind, object_key, sha256, bytes}`；Worker 用自己的 S3 凭据（`JUDGE_S3_*` 环境变量，绝不进 job）经 GetObject 拉取并校验 sha256/bytes。所有 config/测试点引用均为 `file_id`，强校验存在性与 kind 匹配。 对象键严格等于文件 UUID，分类和版本只由后端数据库管理。

畸形消息进死信流 `oj:judge:dead`（保留原始 payload（最多 64KiB）与原因）；结果成功写入 `oj:judge:results` 后才 ACK 输入。case 级附带 `output`/`feed`（各 64KiB 软上限；整任务文本共 1MiB 预算，超限在 message 标注）。生产评测使用 isolate 隔离进程，禁用网络并限制资源。

结果按 `job_id:run_id:attempt` 幂等发布，写入结果或死信后才确认任务。发布失败的任务保留待重试，空闲任务会被自动回收。

## 开发

```bash
go test ./...
go vet ./...
```

新增题型实现 `executor.Executor` 并注册即可。测试环境不支持 UNIX socket 时，相关集成测试会跳过。

持续验证入口：`bash ci/run.sh`（Go 竞态检查、编译与执行器/协议回归）。

本地安全检查与修复记录见 [2026-10-14 记录](docs/security-review-2026-10-14.md)。MinIO 目标必须在 Worker 配置中固定；工作目录、缓存和凭据须由 Worker 用户独占。Redis 消费租约会在评测期间续期，只有当前任务所有者可以发布结果并确认任务。
