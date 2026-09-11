# Judge worker implementation prompt

Use this prompt when asking a separate evaluator/judge-backend agent to finish
`cmd/judge-worker` against the API contract in this repository.

---

你是 HsOJ 的评测后端实现者。请只实现 Worker 侧编译、执行、评测和结果发布，不连接业务数据库，不暴露 HTTP 业务接口，不接受用户 shell 命令，也不直接修改任何 API 内存/数据库状态。严格遵循 `docs/development-constraints.md`、`docs/structure.md`、`internal/judge/protocol.go` 和现有 Redis Stream 消息格式。

## 输入队列

- Redis stream: `JUDGE_JOBS_STREAM`（默认 `oj:judge:jobs`）。
- Consumer group: `JUDGE_GROUP`（默认 `judge-workers`）。
- Consumer name: `JUDGE_CONSUMER`。
- 消息是 `judge.job` envelope，payload 是 `internal/judge.Job`。
- 当前协议 `schema_version` 为 `2`；必须同时更新 API 与 Worker，不兼容 v1 的旧 Stream 残留。
- 只有成功把 `judge.job_result` 写入 `JUDGE_RESULTS_STREAM`（默认 `oj:judge:results`）之后才能 ACK 输入消息。
- 校验失败、无法恢复的沙箱错误也要发布终态 `system_error` 结果，避免 API 永久等待；对确认 malformed 的消息可进入死信/告警路径，不得无限重试。

## 当前文件传输协议

第一阶段使用临时目录传输：

- Job 的 `transfer.kind` 为 `temp_directory`。
- `transfer.root_path` 必须是 `/tmp/problem/<submissionId>/<revisionNo>/` 下的专用目录。
- `ObjectRef.transfer_kind` 为 `temp_file`，`ObjectRef.path` 是相对 root 的路径。
- Worker 必须先调用 `Job.ResolveTempObject` / 等价安全解析，拒绝绝对路径、`..`、多个连续分隔符、空路径、符号链接逃逸和 root 外路径。
- 读取文件前后都必须校验 SHA-256 与 `size_bytes`。
- 不得把临时路径、源码或测试数据写入日志。
- 文件内容只进入沙箱，不得拼进 shell 命令；所有编译/运行命令使用固定参数数组。
- 这个 adapter 只是兜底实现。请把“取得 object”抽象成 `temp_directory` / `http_download` / future `remote_adapter` 接口，不得把 `/tmp` 路径硬编码进执行器。

## 必须支持的题型

1. `traditional`
   - 编译/运行提交。
   - 每个测试点必须有 input 和 expected output。
   - 支持默认精确比对，并为 checker 配置保留 JSON 扩展。
2. `interactive`
   - 运行 interactor 与提交进程通信。
   - 测试点 input/expected 可为空，交互协议、管道、超时和进程生命周期必须显式配置。
3. `communication`
   - 支持多 participant 进程。
   - 校验 `participants >= 2`，实现角色、回合、管道/socket、握手和整体超时。
4. `output_only`
   - 不运行用户提交的传统程序；将提交答案与 expected output 比对。
   - 必须拒绝携带 input 的 output-only 测试点。

题型来自注册表，不能把执行器写成只能识别四个硬编码 enum 的结构。新增类型应通过 executor kind + JSON 配置扩展。

## 执行安全

- 每个进程使用 isolate 或等价 namespace/cgroup/seccomp 沙箱。
- 禁止外网；文件系统只挂载当前 object 所需内容且只读。
- 限制 CPU、wall time、memory、输出、进程数和并发测试点。
- 用户源码不能影响其他测试点；每个 case 或逻辑 run 使用干净沙箱。
- 捕获 stdout/stderr/exit code/checker message，但不能把大文件无限制放入结果消息。
- 编译产物必须按 job/run 隔离并在终态后清理。

## 结果消息

发布到 `JUDGE_RESULTS_STREAM`：

- envelope message type: `judge.job_result`。
- payload: `internal/judge.JobResult`。
- `job_id`、`run_id`、`attempt` 必须与输入完全一致。
- `case_count == len(case_results)`。
- `case_results[i].case_no == i+1`。
- 每个 case result 的 `job_id/run_id/case_id` 必须一致且非空。
- verdict 使用小写规范：`accepted`、`wrong_answer`、`time_limit`、`memory_limit`、`output_limit_exceeded`、`runtime_error`、`compile_error`、`system_error`。
- score 为 0..100。
- `total_time_ms` 和 `peak_memory_kb` 必须由 case 结果汇总。
- 终态后发布，不能提前发布再改写同一结果。

API 是唯一权限边界。Worker 不能根据 open-source、团队或 admin 做任何授权判断，也不能把源码发给未授权客户端。

## 需要完善的功能

1. 把 `Worker.Process` 从 placeholder 替换为真实 compile/run adapter。
2. 增加执行器注册表：batch、interactive、communication、output-only。
3. 增加安全 object loader 和 checksum 校验。
4. 增加编译缓存与失败分类。
5. 增加测试点依赖组、分组权重、checker 配置。
6. 增加资源统计、取消、重试、reclaim 和幂等保护。
7. 增加结构化日志、指标与死信处理，不记录敏感内容。
8. 增加集成测试覆盖四种题型、超时、内存超限、输出超限、checker 失败、checksum 不匹配和路径逃逸。
