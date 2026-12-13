# 本机评测服务加固部署与维护

这是对 HsOJ 现有代码的本地检查和必要安全回归测试。权限测试使用独立的临时 Redis；文件存储工具测试使用本地模拟服务，没有修改业务桶中的对象。

## 当前状态

本机已完成切换，并于 2026-10-19 复核：独立系统用户 `hsoj-judge`、MinIO 只读身份、Redis 持久化 ACL、容量受限的工作文件系统和系统级 Worker 服务均已生效。API 健康检查为 200，任务与结果交付组的 pending、lag 均为 0。旧个人用户 Worker 服务已停用。

当前版本为 `/opt/hsoj-judge/releases/hardening-2026-10-18-r2`，由 `/opt/hsoj-judge/current` 指向。初始版本与切换记录保留在私人维护目录中。实际结果、验证范围和限制见 [加固成果记录](../docs/hardening-2026-10-19.md)。

本次临时免密 sudo 授权已撤销并归档；以下管理员维护命令恢复使用正常的 sudo 认证。

API 支持带账户密码的 `redis://`，以及校验证书的 `rediss://`；解析失败不打印连接密码。本机 Redis 仍仅在回环地址提供服务。

### 启用上传实时进度与聊天通知频道

若已有主机上的 API 收到 `NOPERM`（`hsoj:upload:*` 或 `hsoj:chat:*`），可分别运行以下维护脚本。它们从 root-only `/etc/hsoj/redis-admin.env` 读取现有管理员密码（JSON 字符串格式），只向 `hsoj-api` 增加对应频道 selector，验证允许/拒绝边界后执行 `ACL SAVE`；不改动其他账户或密码：

```bash
sudo python3 /home/cyril/HsOJ/judger/deploy/enable-upload-progress.py
sudo python3 /home/cyril/HsOJ/judger/deploy/enable-chat-pubsub.py
```

### 启用评测 Worker 状态与终止标记权限

若现有部署的 API 或 Worker 在 `oj:judge:workers`、`oj:judge:terminated` 上收到 `NOPERM`，可先以 root-only `/etc/hsoj/redis-admin.env` 中的管理员凭据预览：

```bash
sudo python3 /home/cyril/HsOJ/judger/deploy/enable-judge-operations.py
```

默认只运行 ACL DRYRUN 并显示将补充的 selector。确认输出后，显式传 `--apply` 才会向 `hsoj-api` 增加读取 Worker 状态和写终止标记权限，向 `hsoj-judge` 增加维护 Worker 状态集合与查询终止标记权限；随后检查跨角色、其他命名空间、`XDEL` 和 `FLUSH` 仍被拒绝，并执行 `ACL SAVE`。脚本要求 Redis 的 ACL 文件路径为 `/etc/redis/hsoj-users.acl`，不更改账户、密码或键数据。Worker 状态集合 TTL 为 2 分钟；不需要 `ZREM` 权限。

```bash
sudo python3 /home/cyril/HsOJ/judger/deploy/enable-judge-operations.py --apply
```

### Ranked jobs 队列的一次性切换

新 API 将入队顺序写入所选 jobs 流对应的 `:ready`、`:payloads`、`:sequence` 与 `:admitted:<job UUID>` 键；Worker 原子领取后写入该流。跨角色 Lua 脚本的所有 KEYS 都放在同一 ACL selector 范围。新 Worker 还只读查询 `oj:judge:frozen-workers`。切换时用新流隔离旧格式，例如 `oj:judge:jobs:ranked`；不要删除、裁剪、确认或重建旧流。

先对真实选定流预览持久 ACL 的增量。脚本会分别检查 API、Worker 和 queue-maintenance 角色；维护账户只得到所选流的元数据读取、pending 查询及 `XTRIM` 权限。其他流、其他队列命名空间、跨角色写入、`XDEL` 和 `FLUSH` 仍需被拒绝。

```bash
sudo python3 /home/cyril/HsOJ/judger/deploy/enable-judge-operations.py \
  --jobs-stream oj:judge:jobs:ranked
# 仅在审阅 dry-run 的 selector 和允许/拒绝结果后执行：
sudo python3 /home/cyril/HsOJ/judger/deploy/enable-judge-operations.py \
  --jobs-stream oj:judge:jobs:ranked --apply
```

ACL apply 只增补精确 selector 并执行 `ACL SAVE`，不写队列或数据库。queue-maintenance 的 systemd unit 及手动维护命令也要把 `--jobs-stream` 改为新流；ACL 仍只给该维护身份检查和裁剪权限，不给 API 或 Worker `XTRIM`。

在维护窗口，先停止旧 API 写入服务和旧 Worker，确认两者均已停止后，用只读工具将旧 stream 的 unread、PEL entry ID、consumer/delivery 元数据，以及从每条 `payload.job_id` 解出的 UUID 输出到 root 私有文件。工具有每组上限，缺失/损坏 payload 或并发变化会中止；它不会返回 payload，也不会改变组游标或流数据。

```bash
sudo install -d -o root -g root -m 0700 /var/lib/hsoj-maintenance/ranked-cutover
sudo sh -c 'umask 077; python3 /home/cyril/HsOJ/judger/deploy/export-legacy-job-ids.py \
  --stream oj:judge:jobs --max-per-group 1000 \
  > /var/lib/hsoj-maintenance/ranked-cutover/legacy-job-ids.json'
```

从导出 UUID 和数据库 outbox 的未发布记录形成待恢复 ID 的私有清单。DB owner 只对清单中确切的 `judge.outbox.id` 执行一次事务性重置 `data = data - 'publishedAt'`，且要求 `outbox.deleted_at IS NULL`、`data->>'terminatedAt' IS NULL`、`data->'job'->>'job_id' = id`。标准作业还须有 `judge.revisions` 行满足 `parent_id = outbox.data->'job'->>'submission_id'`、`data->'revision'->>'jobId' = outbox.id`、`finishedAt IS NULL`、状态为 `queued` 或 `running`；样例作业须不存在 `judge.sample_results(id = outbox.id, deleted_at IS NULL)`。只重置仍活跃且确实需要重新发布的精确 ID。不要把已标记 published 但在旧 stream unread/PEL 清单之外的 DB waiting ID 重新入队。保留旧 stream、PEL、历史结果和结果去重键原样。

将 API `judge.jobs_stream` 和 Worker `JUDGE_JOBS_STREAM` 同时设为 `oj:judge:jobs:ranked`，结果流继续用原配置。先启动新 API，确认健康检查及既有 `backend-results` consumer 正常；再启动新 Worker，确认新 jobs 流只有预期的 `judge-workers` group，检查该组 lag/pending 和结果 consumer 的 lag/pending。检查旧 jobs 流长度及各组 unread/PEL 仍与切换前 inventory 一致。这样仅重新发布仍活跃的导出作业，既有已完成作业及结果不变。

恢复流程只在已停止的旧写入端之后执行；本节没有在线执行数据库重置或队列切换。ACL 可先单独完成和审阅，正式切流仍需由 DB owner 使用私有 ID 清单完成上述资格核验与事务。

### 受限的 Redis 流维护

`maintain-queue-streams.py` 仅检查并维护配置的 jobs/results 流（默认 `oj:judge:jobs`、`oj:judge:results`），期望组分别为 `judge-workers`、`backend-results`。默认只输出流长度、组状态和安全 MINID，不修改数据；`--apply` 才执行裁剪。脚本逐个检查流中的所有消费组，以最小 `last-delivered-id` 和所有组的最早 pending ID 作为边界；若边界及之前没有 pending 项，MINID 会推进到边界的精确后继，以便清除最后一个已确认条目。Lua 使用十进制字符串递增 Stream ID，避免 64 位 ID 精度损失；每次最多处理 1000 个条目，单次运行最多 5 秒，后续由 systemd 定时重试。pending 项和未读项始终保留，其他 Redis 键不动。输出中的 `safe_minid` 是本次 MINID 截止值；没有流或缺少期望消费组时跳过。

**现存历史结果需先完成离线恢复协调。恢复完成前，不要传 `--apply`，也不要启用 timer。** 可先用 dry-run 查看待维护边界，不会传输或打印流条目负载：

```bash
sudo python3 /home/cyril/HsOJ/judger/deploy/maintain-queue-streams.py \
  --host 127.0.0.1 --port 6379 --user hsoj-queue-maintenance \
  --password-file /etc/hsoj/queue-maintenance.password
```

现有主机部署时，将 `maintain-queue-streams.py` 与 `trim-acknowledged-stream.lua` 一同安装到 `/usr/local/libexec/hsoj/`，安装 `hsoj-queue-maintenance.service` 和 `.timer` 到 `/etc/systemd/system/`。Redis 要有独立账户 `hsoj-queue-maintenance`，其 ACL key selector 仅为 `~oj:judge:jobs ~oj:judge:results`（名称变更时以真实配置替换），命令仅需 `+exists +xlen +xinfo|groups +xpending +xtrim +eval +hello +client|setinfo`。本工具的 dry-run 也会用 `EVAL` 执行只读元数据检查；它不会调用 `XTRIM`。不要给 `hsoj-api` 或 `hsoj-judge` 增加 `XTRIM`、`XDEL` 或维护身份的凭据。密码用独立随机凭据，ACL 仅保存其哈希；以 root 创建 `/etc/hsoj/queue-maintenance.password`（单行明文、权限 `0600`、root 所有），systemd 通过 `LoadCredential` 将其安全传入 CLI。手动运行可传 `--password-file`，或让 `REDISCLI_AUTH` 随进程环境继承；密码不放在 unit 参数中，也不写入日志。

确认凭据和 ACL 可用后，可以先手动启动一次服务检查结果；它会实际裁剪，因此仍须在离线恢复完成后执行。确认维护窗口与结果后启用每分钟 timer：

```bash
sudo install -d -o root -g root -m 0755 /usr/local/libexec/hsoj
sudo test -e /etc/hsoj/queue-maintenance.password || sudo install -o root -g root -m 0600 /dev/null /etc/hsoj/queue-maintenance.password
sudoedit /etc/hsoj/queue-maintenance.password
sudo install -o root -g root -m 0644 /home/cyril/HsOJ/judger/deploy/maintain-queue-streams.py /usr/local/libexec/hsoj/maintain-queue-streams.py
sudo install -o root -g root -m 0644 /home/cyril/HsOJ/judger/deploy/trim-acknowledged-stream.lua /usr/local/libexec/hsoj/trim-acknowledged-stream.lua
sudo install -o root -g root -m 0644 /home/cyril/HsOJ/judger/deploy/hsoj-queue-maintenance.service /etc/systemd/system/
sudo install -o root -g root -m 0644 /home/cyril/HsOJ/judger/deploy/hsoj-queue-maintenance.timer /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl start hsoj-queue-maintenance.service
sudo systemctl enable --now hsoj-queue-maintenance.timer
```

查看最近一次的条目计数与跳过原因：`journalctl -u hsoj-queue-maintenance.service`。如果流名称不同，手动 CLI 支持 `--jobs-stream`、`--results-stream`，并据此收紧 ACL；systemd unit 参数应同步修改。不要用 `redis-cli MONITOR` 或读取流负载来验证维护。

私人部署包已准备在 `/home/cyril/.local/share/hsoj-maintenance/hardening-2026-10-14`，目录 `0700`，凭据文件 `0600`。密码随机生成；不要提交或展示这些文件。MinIO 维护工具使用独立 Go 模块，不增加 Worker 的管理 SDK 依赖，也不会下载或替换 MinIO server。

## 实时评测与并行配置

逐点进度、单核/多核切换、CPU 编号和现有服务的版本更新见 [实时评测与并行执行](../docs/realtime-judging.md)。后续版本更新使用 `install-release.py`，无需重复运行首次安装的主机切换流程。

## Job 沙箱内存预算

`JUDGE_MAX_MEMORY_BYTES` 默认 **6 GiB（6442450944 字节）**，同时检查任务级和测试点级的内存申请。
它是可接受的单沙箱上限，不会给每题预分配 6 GiB；实际限额仍取题目/测试点配置。
`JUDGE_TOTAL_MEMORY_BUDGET_BYTES` 默认 **8 GiB（8589934592 字节）**，限制所有提交同时执行的编译和测试点的内存申请之和。单沙箱上限不能超过该值。编译按命令限额计，测试点优先取点级限额。特殊比较器顺序执行，取两者较大的限额。交互题和通信题加计交互器限额。单次请求超过总预算会返回系统错误，剩余预算不足时排队等待。

调度预算用于限制并行度。配置时还要为 Worker、系统、数据库及临时文件留出空间。

现有服务可用已安装的 Worker 直接调整，不必替换二进制：

```bash
sudo python3 /home/cyril/HsOJ/judger/deploy/set-memory-budget.py --apply
```

命令只修改 `/etc/hsoj/judge.env` 的内存预算，保留其他设置；原配置以 `0600` 备份，
重启失败时自动恢复。成功后输出备份位置和回滚命令。省略 `--apply` 仅预览，
`--gib` 可指定 6–16 GiB。调高前先在 `judge.env` 配置足够的总调度预算。Worker 主进程的 systemd 内存限额独立配置。

## 日常服务管理

| 服务 | systemd 范围 | 状态命令 |
| --- | --- | --- |
| API | `cyril` 用户级 | `systemctl --user status hsoj-api.service` |
| 评测 Worker | 系统级，专用账户 `hsoj-judge` | `systemctl status hsoj-judge.service` |
| 旧 Worker | 用户级，已停用 | `systemctl --user status hsoj-judge-worker.service` |

```bash
# 当前评测服务的日志与重启。
journalctl -u hsoj-judge.service -f
sudo systemctl restart hsoj-judge.service

# API 的日志与重启。
journalctl --user -u hsoj-api.service -f
systemctl --user restart hsoj-api.service
```

旧用户级 Worker 使用开发目录的环境配置，缺少生产 Redis 身份，手动启动会出现 `NOAUTH Authentication required` 重启循环。本机已停止并禁用它，并在 `~/.config/systemd/user/hsoj-judge-worker.service.d/80-system-worker.conf` 中加入：

```ini
[Unit]
ConditionPathExists=!/etc/systemd/system/hsoj-judge.service
```

因此，系统级配置存在时，误启动旧 Worker 会被跳过。主机回滚脚本会归档系统级 unit，条件随后允许恢复旧服务；它不会修改 Redis 认证策略来迁就旧配置。原用户 unit 和本次操作记录保留在 `~/.local/share/hsoj-maintenance/worker-service-recovery-20261019T161147350811Z/`。

## 切换后的配置

| 项目 | 配置 |
| --- | --- |
| Worker 身份 | `hsoj-judge`，禁止登录，加入 `isolate` 组 |
| 程序与语言定义 | `/opt/hsoj-judge/releases/<部署包名>`，root 拥有；`current` 指向本次版本 |
| Worker 凭据 | `/etc/hsoj/judge.env`，root 拥有，`0600`，由 systemd 注入 |
| MinIO | 独立账户，仅允许 `hsoj-files` 的 `GetObject`、`GetBucketLocation` |
| Redis | API、Worker、管理员三个账户；关闭匿名访问，仍仅监听回环地址 |
| Redis 数据范围 | 当前配置的任务、结果、异常记录流和结果去重键；按角色分别授权 |
| 工作目录 | 持久磁盘上的 `/var/lib/hsoj-judge-work/worker`，归 Worker 独占 |
| 测试数据缓存 | 工作目录下的 `object-cache`，默认 4 GiB、8192 项，分别由 `JUDGE_OBJECT_CACHE_MAX_BYTES` 和 `JUDGE_OBJECT_CACHE_MAX_ITEMS` 配置 |
| 临时挂载 | isolate box 和编译缓存共用 2 GiB tmpfs，最多 65536 个 inode |
| 编译缓存 | 256 MiB、4096 项，位于 `/var/lib/hsoj-judge/work/compile-cache` |
| Worker 主进程 | 内存高水位 1 GiB、上限 2 GiB，最多 256 个任务/线程，4096 个文件描述符 |
| isolate | 保留 setuid 功能，固定 box 900–915，初装默认并行度 1 |

`MemoryMax` 约束 Worker 所在 cgroup；沙箱程序使用 isolate 自己的 cgroup 和逐次资源限额，它不是所有评测进程的总内存限额。isolate 内部 `/tmp` 使用其自己的 tmpfs，并受沙箱内存限额约束。

2 GiB tmpfs 不会预分配全部物理内存，冷数据页面可换出到系统 Swap；大型题目超过文件预算时会得到资源不足诊断，原始文件仍在 MinIO。它保留运行编译产物所需的执行能力，使用 `nosuid,nodev`。当前 setuid isolate 不能配合 `NoNewPrivileges=yes`。

挂载覆盖 `/var/lib/isolate` 的原目录，切换前必须没有正在运行的 isolate 程序；原目录内容保留，回滚卸载后恢复可见。工作文件和编译缓存是临时数据，重启后重新生成。业务数据库、桶对象和队列历史保留。

## 首次安装命令（本机已执行）

下面记录的是首次切换流程，不能在已经完成切换的本机重复执行 `apply-host.sh`。脚本针对切换前的主机状态：`cyril` UID 1000，API 端口 8080，Redis 8.0.5 位于回环地址 6379、DB 0，只有默认账户，快照为 `/var/lib/redis/dump.rdb`。它会在修改前核对主机配置及专用 Redis 的数据范围；不符合就中止。

本次部署包和维护工具已生成。先复制到 root 独占的目录，然后读取服务器已有管理员凭据，创建新只读账户。**此命令可以重复执行；此前报暂存目录已存在，也直接重新执行同一条命令，不需要清理目录或生成新凭据。**

```bash
sudo bash /home/cyril/HsOJ/judger/deploy/stage.sh \
  /home/cyril/.local/share/hsoj-maintenance/hardening-2026-10-14
```

**必须等账户创建及验证成功后再继续。** 新权限允许读取对象，禁止列举及账户管理；创建与授权记录写入 `minio-account.json.operations.jsonl`，不记录密码。重复执行时先核对部署包身份和凭据，保留已加载的管理员凭据、Worker 凭据及日志；只有缺失的创建或授权步骤会继续执行。维护工具更新时，旧程序保存在暂存目录的 `.stage-history` 中；不会重新设置已有账户的密码。不同部署包、不同权限策略或无法确认来源的同名账户会中止并保留现场。

### 专用评测工件桶

部署包另外生成权限为 `0600` 的 `artifact-minio.json`。它复用现有 Worker 凭据，并包含独立的 `hsoj-judge-artifact-api` IAM 用户密钥；该用户只供 API 的第二个工件客户端和专用工件备份配置使用。既有 API 身份及其主桶权限保持原样。`load-minio-admin.py` 会把已加载的 MinIO 管理员凭据同步到该文件，同时在 `.stage-history` 保存原文件副本。不要把任何密钥写入命令参数或终端输出。

```bash
bundle=/var/lib/hsoj-maintenance/staging/hardening-2026-10-14
sudo "$bundle/minio-account" artifact-plan "$bundle/artifact-minio.json"
```

`artifact-plan` 只检查固定桶名和配置字段，不连接 MinIO。以下命令只会在确认现有 Worker 是普通非管理员用户后，为其附加写策略；并且仅在专用 API 工件 IAM 用户不存在时创建该用户，不会重置既有密钥或接管未知同名账户。它创建 `hsoj-judge-artifacts` 桶及两个精确策略。API 工件用户只有该桶的读取/列举权限，原有 API 身份及 `hsoj-files` 权限保持不变。它幂等续跑，操作日志不含凭据。**仅在经过审阅的维护窗口手工执行；此命令不会由普通主机切换脚本调用。**

```bash
sudo "$bundle/minio-account" artifact-provision "$bundle/artifact-minio.json"
sudo "$bundle/minio-account" artifact-verify "$bundle/artifact-minio.json"
```

Worker 新策略只允许在 `arn:aws:s3:::hsoj-judge-artifacts/*` 上执行 `s3:PutObject` 与 SDK 分片上传清理所需的 `s3:AbortMultipartUpload`；专用 API 工件身份允许该桶的 `s3:GetObject`、桶级 `s3:GetBucketLocation` 和 `s3:ListBucket`。列桶权限仅供专用工件备份任务扫描该桶；不允许写入/删除工件或管理桶。Worker 不获得工件读取、列举、删除权限。策略冲突会保留现场并停止。桶及策略在切换 Worker 协议前先行准备；完整保留所有尚未完成的评测请求和 pending job entries。

新 Worker 二进制可以先安全暂存：`install-release.py --stage-only` 只验证并复制不可变 release，不改 `current` 链接或 systemd 服务。跨协议切换时使用 `--activate-stopped --expected-current <旧 release 名>`；该模式要求 Worker 的 `ActiveState=inactive` 且 `MainPID=0`。若新 Worker 启动失败，它会恢复旧 release 链接但保持服务停止，不会自动启动旧协议 Worker。

```bash
sudo python3 /home/cyril/HsOJ/judger/deploy/install-release.py --stage-only \
  /var/lib/hsoj-maintenance/staging/hardening-2026-10-14/release
# 由维护人员核对当前链接的 release 名后填写，不能从过期记录复制：
sudo python3 /home/cyril/HsOJ/judger/deploy/install-release.py --activate-stopped \
  --expected-current <旧 release 名> \
  /var/lib/hsoj-maintenance/staging/hardening-2026-10-14/release
```

变更评测消息格式时，先暂停接收新任务，等待就绪队列清空、任务流和结果流的 lag 与 pending 均归零。停止 Worker，再停止 API。启动配套的 API 并通过健康检查后，激活同一契约的 Worker，验证任务投递和结果写回后恢复接收任务。仅移除消息中的协议标记无需迁移 PostgreSQL。不要删除、确认或重建待处理任务和幂等键。出现问题时成对回滚 API 与 Worker。

部署时将 `JUDGE_WORK_ROOT` 与 `JUDGE_OBJECT_CACHE` 放在同一块独立于 tmpfs 的磁盘上。父目录归 root 所有，Worker 子目录归 `hsoj-judge:hsoj-judge`，权限为 `0700`。对象缓存使用专属目录，启动时会清空重建。运行中按最近使用顺序淘汰未占用对象，同一对象并发请求合并下载。下载前预留容量并检查可用空间，缓存被占满时临时文件另有 1 GiB 总预算。作业结束后清理其私有工作区，异常遗留目录应在 Worker 停止后再处理。

文件 IO 题在同一文件系统内硬链接只读输入，选手程序退出后将校验过的普通输出文件移入判题目录。跨文件系统时流式复制。输出仅保存每文件最多 1 KiB 的预览和元数据。

管理员读取脚本支持 `/etc/default/minio` 中的 `MINIO_ROOT_USER`、`MINIO_ROOT_PASSWORD` 及相应 `_FILE` 配置，也会继续读取 `MINIO_CONFIG_ENV_FILE` 指向的环境文件；限制层数并检查循环引用，不执行 shell 表达式。本机实际凭据来自 `/etc/minio/config.env`。若服务后来使用其他凭据来源，先在 root 独占的 `minio-account.json` 中配置正确管理员身份，再重新执行 `stage.sh`；不要改 Worker 身份字段。创建中途失败时保留账户与记录，使用同一部署包续跑。

若只是管理员凭据读取失败、账户尚未创建，可用以下命令编辑私人设置并继续；密码留在本机文件中：

```bash
sudoedit /var/lib/hsoj-maintenance/staging/hardening-2026-10-14/minio-account.json
sudo bash /home/cyril/HsOJ/judger/deploy/stage.sh \
  /home/cyril/.local/share/hsoj-maintenance/hardening-2026-10-14
```

空闲时执行主机切换：

```bash
sudo bash /home/cyril/HsOJ/judger/deploy/apply-host.sh \
  /var/lib/hsoj-maintenance/staging/hardening-2026-10-14
```

脚本先检查队列、Redis 数据范围、MinIO 身份及程序校验和，随后备份配置并停止旧服务；再次确认交付组空闲后保存 Redis 快照。它安装专用账户、程序、凭据、挂载及系统服务，在新身份下运行一次真实 isolate 普通程序，再持久化 Redis ACL，恢复队列并启动 API 和新 Worker。旧个人账户的 Worker 服务停用。

有未完成的队列任务时会中止；错误时尝试自动回滚并输出私人备份位置。切换有短暂服务中断，适合空闲维护时段。脚本不改变 PostgreSQL 结构，不清理桶、不删除或裁剪流。

## 验证

```bash
systemctl --user is-active hsoj-api.service
sudo systemctl is-active hsoj-judge.service
sudo systemctl show hsoj-judge.service -p User -p MainPID -p MemoryMax -p TasksMax
findmnt -o TARGET,SOURCE,FSTYPE,SIZE,OPTIONS /var/lib/hsoj-judge
findmnt -o TARGET,SOURCE,FSTYPE,OPTIONS /var/lib/isolate
df -h /var/lib/hsoj-judge
df -i /var/lib/hsoj-judge
curl --fail --silent --show-error http://127.0.0.1:8080/healthz

# 预期 NOAUTH，表明新连接必须认证。
redis-cli PING

# 仅查询权限，不写入桶对象。
sudo /var/lib/hsoj-maintenance/staging/hardening-2026-10-14/minio-account verify \
  /var/lib/hsoj-maintenance/staging/hardening-2026-10-14/minio-account.json
```

已使用安装后的二进制和 `hsoj-judge` 身份完成 8 个真实 isolate 评测样例，覆盖 C、C++、Python 正常结果，以及错误答案、编译错误、超时、输出超限和缓存复用。验证使用独立 Redis、虚构文件和本地 HTTP 文件服务，不向业务队列或桶写入样例；实际文件回收边界测试也已通过。执行方法见 [CI 说明](../ci/README.md)。

MinIO 权限检查会查询一个不同于当前身份的测试账户，确认账户管理权限被拒绝；AIStor 允许查询自身信息，不能以该操作判断是否拥有管理员权限。

实际业务题目从网页提交到 API 的流程未在本轮新增模拟提交。本轮没有主动重启整机，已经验证服务依赖、实际挂载和服务启动。

## 回滚

本次私人备份目录为 `/var/lib/hsoj-maintenance/hardening-2026-10-14`。需要恢复时：

```bash
sudo bash /var/lib/hsoj-maintenance/hardening-2026-10-14/rollback-host.sh \
  /var/lib/hsoj-maintenance/hardening-2026-10-14
```

成功部署后的回滚先检查空闲窗口，再停止服务、保存当前 Redis 数据、恢复原 Redis 配置、卸载临时文件系统、恢复旧 Worker 和现有 API。它不恢复旧数据库或旧队列快照，避免覆盖切换之后的新业务数据。新配置移入私人备份；系统账户、MinIO 账户、版本目录和操作记录保留。回滚也会恢复切换前的匿名 Redis 设置。

## 以后重新准备

本次文件已存在，不能重复覆盖；新包使用新的时间戳目录。生成器要求切换前的匿名本机 Redis；已经切换的主机应更新现有 root 配置并保留备份，不重复首次安装脚本。

```bash
cd /home/cyril/HsOJ/judger
task_bundle="$HOME/.local/share/hsoj-maintenance/hardening-$(date -u +%Y%m%dT%H%M%S)"
go build -o bin/judge-worker ./cmd/judge-worker
python3 deploy/prepare.py "$task_bundle"
cd deploy/minio-account
go build -o "$task_bundle/minio-account" .
```

生成器依赖 PyYAML，本机已安装。方案使用现有 Redis CLI、systemd、isolate 与语言编译器，不安装或更新 MinIO server。

## 本地验证

API 配置、启动、Redis 认证/TLS及密码隐藏回归已通过。Redis ACL 测试在独立实例中验证真实消费、续租、去重发布及确认，验证跨角色限制以及禁止清空、删除、裁剪、改配置和访问其他键。

部署检查测试覆盖未读取/未确认的交付、其他数据库和其他应用数据、systemd 启动依赖。MinIO 工具使用本地模拟服务，验证所有检查请求只读且使用新 Worker 身份。

```bash
cd /home/cyril/HsOJ/judger
bash ci/deploy/run.sh
go test -race ./ci/security -run TestDeploymentACLAllowsDeliveryAndLimitsEachIdentity -count=1
```

普通 CI 不执行主机切换。systemd 模板验证在临时目录将尚未安装的程序路径替换为普通测试程序；管理员安装时再次验证真正程序路径。本机管理员安装、实际挂载、新身份下的真实程序评测均已完成。`ci/deploy/verify_installed.py` 是需要明确以管理员身份运行的额外本机验证入口。

Worker 与独立维护工具的可达依赖扫描均通过。扫描仍报告未使用模块中的条目，不代表所有传递依赖都没有已知问题。

参考：[Redis ACL 官方文档](https://redis.io/docs/latest/operate/oss_and_stack/management/security/acl/)、[MinIO 用户与权限官方说明](https://github.com/minio/minio/blob/master/docs/multi-user/README.md)、本机 `/etc/isolate` 及本地回归结果。
