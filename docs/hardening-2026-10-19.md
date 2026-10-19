# 评测主机加固成果与验证记录

复核日期：2026-10-19 UTC。范围为 HsOJ 本地项目代码、评测服务及其依赖的权限配置；必要安全回归使用临时数据、独立 Redis 和本机模拟文件服务。

本机加固已部署。系统级 `hsoj-judge.service` 已启用并运行，API 健康检查返回 200，任务与结果交付组的 pending、lag 均为 0。业务数据库、桶对象和队列历史保留。

## 生效配置

| 范围 | 实际配置与核对结果 |
| --- | --- |
| 运行身份 | 独立非登录账户 `hsoj-judge`（UID 995），附加 `isolate` 组；Worker 有效 capabilities 为 0。旧 `cyril` 用户 Worker 服务已禁用。 |
| 发布版本 | `/opt/hsoj-judge/current` → `/opt/hsoj-judge/releases/hardening-2026-10-18-r2`；目录和程序由 root 持有，运行进程与当前版本的二进制 inode 一致。 |
| 凭据 | `/etc/hsoj/judge.env`、`redis-admin.env` 为 root 所有且权限 0600，由 systemd 注入 Worker 环境；Worker 无法直接读取这些文件，也无法读取 API 配置和原开发环境文件。 |
| MinIO | 新评测专用身份，仅允许读取 `hsoj-files` 对象和桶位置；真实服务验证允许读取、拒绝列举和其他账户查询。没有下载、替换或重启用户自行更新的 MinIO server。 |
| Redis | 保持回环监听，关闭默认匿名身份；API、Worker、维护账户使用独立密码和持久化 ACL。 |
| 文件容量 | 工作目录、编译缓存和 isolate box 目录共享 2 GiB tmpfs，最多 65536 个 inode；`nosuid,nodev`，保留运行编译产物所需的执行能力。 |
| 缓存 | 编译缓存上限 256 MiB、4096 项，包含在文件系统总容量内。 |
| 主进程限额 | MemoryHigh 512 MiB、MemoryMax 768 MiB、TasksMax 256、LimitNOFILE 4096、UMask 0077。 |
| 启动 | 系统 Worker 与目录初始化、挂载建立依赖；API 用户服务已启用，用户 lingering 开启。 |

Redis Worker 身份可以消费、续租、确认任务，并发布结果、异常记录和结果去重标记；不能自行投递任务、删除或裁剪业务流、清空数据库、修改 Redis 配置或访问其他应用键。API 可以投递任务、消费并确认结果，不能向结果流伪造结果。脚本执行仍受 ACL 的命令与键权限检查。真实 Redis 的 ACL DRYRUN 验证了角色限制，没有写入业务数据。

MinIO 的自身信息查询不代表管理员权限；实际验证查询其他身份来确认管理权限被拒绝。凭据和管理员设置仅保存在私人维护目录中。

```mermaid
flowchart LR
    A[API 独立 Redis 身份] -->|任务| R[Redis 持久化 ACL]
    R -->|消费与续租| W[专用账户 Worker]
    M[MinIO 评测只读身份] -->|UUID 文件| W
    W --> F[2 GiB 工作文件系统]
    F --> I[isolate 编译与执行]
    I --> B[有限量文件回收与检查]
    B -->|所有者校验与结果发布| R
    R -->|结果| A
```

## 部署中修复的问题

- 暂存目录可以安全续跑：核对原身份和文件摘要，保留凭据、创建日志及旧维护程序；不重设已有账户密码。发现的空文件暂存现场已整体归档。
- 管理凭据加载器支持 AIStor 的 `MINIO_CONFIG_ENV_FILE`、嵌套引用和 `_FILE`，检查引用循环；不执行环境文件中的表达式。
- root 部署脚本改用主机现有的 GNU grep，显式设置发布路径各级目录的访问权限，避免 umask 0077 导致专用账户无法进入工作目录。
- 文件复制明确设置目标模式：供沙箱读取的文件保持 0644、可执行文件保持 0755，私人副本保持 0600；父级工作目录仍为私人目录。
- 对可信配置中的 testlib 发布版本链接先解析实际目录；任务文件的安全读取继续拒绝路径中的符号链接。

首次切换因目录权限检查失败时，自动回滚成功恢复了原服务；对应记录整体归档后完成重新部署。未通过覆盖原记录或删除业务数据来恢复。

## 验证

| 检查 | 结果 |
| --- | --- |
| `bash ci/run.sh` | 全量竞态测试、go vet、构建、部署工具回归和可达依赖检查通过。 |
| 严格 umask 与可信发布链接回归 | 定向竞态测试通过，确保新服务配置下仍可编译、执行并读取 testlib。 |
| 已安装版本真实评测 | 以 UID 995 执行 8 个样例，全部得到预期判定，并确认队列交付、结果发布、任务 ACK。 |
| 真实 isolate 文件回收 | 同一专用账户执行临时链接样例，确认提交真实执行、主机临时文件内容未进入评测输出。 |
| 实际权限 | 匿名 Redis 返回 NOAUTH；跨角色命令被拒绝；MinIO 只读验证通过；私人配置不可被 Worker 直接读取。 |
| 服务状态 | API HTTP 200；新 Worker running，复核时自动重启计数为 0；任务和结果 pending、lag 均为 0。 |

2026-10-19 最后一轮 `bash ci/run.sh` 全部通过。当前运行二进制 SHA-256 为 `72eecfdb6ea5cfd915ee70ab07c74d1b2b28a79631afd1f98f0ac0d7c2e60a29`，开发目录中的构建产物也已同步，旧产物保留。

8 个实际评测样例分别为 C++ 正常、C 正常、Python 正常、Python 错误答案、C++ 编译错误、Python 超时、Python 输出超限、相同 C++ 再次执行以验证编译缓存。它们使用生产安装的二进制、语言定义、testlib 和 Redis 角色模板，连接独立临时 Redis 与虚构文件服务，没有向业务队列插入测试任务。

可达依赖扫描没有发现生产调用路径中的已知问题。Worker 依赖仍有 1 个未使用模块层面记录，维护工具有 8 个；不能据此宣称全部传递依赖没有已知问题。

当前启用 C、C++、Python。历史 isolate 检查中 Go 文件锁支持和 Java 配置有兼容性问题，这两种语言仍未启用。本轮未通过网页向 API 新增业务提交，也未主动重启整机；服务依赖、实际挂载和启动已验证。Worker 的 MemoryMax 只约束其 cgroup；沙箱使用 isolate 自身的逐次资源限额，并非所有沙箱进程合计 768 MiB。isolate 保留 setuid 能力，因此没有设置 NoNewPrivileges=yes。

## 后续服务运维修复

后续报出的 `hsoj-judge-worker.service: NOAUTH Authentication required` 来自旧用户级 Worker 被再次手动启动；该服务仍读取不含生产 Redis 身份的开发配置。系统级 `hsoj-judge.service` 一直以专用账户正常运行，重启计数为 0。

已停止并禁用旧用户服务，保留原 unit 和操作记录。新增用户级 drop-in `80-system-worker.conf`：系统级 unit 文件存在时，通过 `ConditionPathExists` 跳过旧服务启动。实际再次启动旧服务验证结果为 inactive、ConditionResult=no、NRestarts=0；新 Worker 仍为 running，API 健康检查为 200。未修改 Redis 权限或复制生产凭据到开发配置。

本次历史保存在 `/home/cyril/.local/share/hsoj-maintenance/worker-service-recovery-20261019T161147350811Z/`。完整主机回滚会先归档系统级 unit，自动解除旧服务的启动条件限制。日常操作应使用 `systemctl status hsoj-judge.service`，日志使用 `journalctl -u hsoj-judge.service`；API 则使用对应的 `--user` 命令。

## 历史与回滚

root 私有目录 `/var/lib/hsoj-maintenance/hardening-2026-10-14` 保留配置备份、切换前快照、阶段状态、操作日志、回滚脚本与验证结果。初始暂存和失败后已恢复的切换记录保存在 `/var/lib/hsoj-maintenance/history/`。初始发布版本保留，开发目录旧二进制保存在当前用户私人维护目录的 `local-build-history` 中。

最近验证记录：

- `host-verification-20261019T052053Z.json`：真实主机身份、资源限额、权限、挂载、服务和队列状态，不含密码。
- `verification-20261019T052114Z-91a0ccd5/`：8 个真实评测样例的结果和进程日志。
- `real-isolate-file-recovery.log`：专用账户下的文件回收验证。

以上均位于 root 私有目录。临时测试进程结束后再回收测试工作目录，结果日志保留。工作目录与编译缓存是可再生运行数据，tmpfs 不提供跨重启历史；原始对象、题目版本、业务记录不依赖它们保存。

调试期间的临时 sudo 授权已在 2026-10-19 05:23 UTC 撤销：原 `/etc/sudoers.d/99-hsoj-codex` 移入上述私人目录的 `temporary-authorization-revoked-20261019T052306Z/`，保留原文件与操作记录；完整 sudoers 校验通过。当前用户侧的未启用源文件也移入私人历史目录，避免重复使用旧安装路径。清除 sudo 缓存后 `sudo -n true` 已失败，确认非交互式 root 访问不再可用。撤销后 API 和 Worker 仍正常运行。

需要回滚时，在空闲维护窗口执行：

```bash
sudo bash /var/lib/hsoj-maintenance/hardening-2026-10-14/rollback-host.sh \
  /var/lib/hsoj-maintenance/hardening-2026-10-14
```

回滚保存当前 Redis 数据，恢复切换前的 Redis 配置和用户 Worker 服务，不恢复旧数据库或旧队列快照。新账户、发布目录与操作记录保留。该操作也会恢复原匿名 Redis 设置。日常查看和维护命令见 [部署文档](../deploy/README.zh-CN.md)。
