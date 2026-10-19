评测端统一验证入口：`bash ci/run.sh`。

保留实际协议解析、文件完整性和路径边界、评分依赖、编译与执行器测试，并启用并发竞态检查。对象必须使用文件 UUID 作为桶内键；任务不携带 MinIO 凭证。Linux 沙箱功能测试按各自环境条件运行，缺少内核能力时会明确跳过。

`ci/security` 使用本地临时数据验证文件回收、对象存储目标限制、并发下载去重、检查器内存和缓存容量。队列测试启动独立的 `redis-server`，仅监听私有 UNIX socket，不连接业务 Redis。运行环境需安装 Python 3、C++ 编译器与 redis-server。

入口同时执行 `go vet`、构建与固定版本的 `govulncheck`（扫描生产 Worker 的可达调用）。扫描器读取公开漏洞数据库。

真实 isolate 文件边界测试需在评测主机执行：

```bash
JUDGE_SECURITY_REAL_ISOLATE=1 go test -race ./ci/security -run TestRealIsolateSymlinkRecovery -v
```

该测试使用临时文件与 box 960–975；它和 Worker 使用相同的跨进程箱号锁。普通 CI 会明确跳过这一项。

`ci/deploy/run.sh` 验证部署检查脚本、服务启动依赖和 MinIO 身份检查工具；只使用本地临时 Redis 与 HTTP 模拟服务，不执行管理员安装。Redis 权限模板的实际交付回归位于 `ci/security/redis_acl_test.go`。详细部署步骤见 [`deploy/README.zh-CN.md`](../deploy/README.zh-CN.md)。

已部署的本机还可以明确执行以下验证，需要管理员权限、已安装的 `hsoj-judge` 账户、isolate、Redis CLI 和当前发布版本：

```bash
sudo python3 /home/cyril/HsOJ/judger/ci/deploy/verify_installed.py
```

脚本以专用账户运行 `/opt/hsoj-judge/current` 中的真实 Worker，使用生产语言定义、testlib 和相同的 Redis ACL 模板。它启动仅监听私有 UNIX socket 的临时 Redis，以及提供虚构 UUID 文件的本机 HTTP 服务，使用 box 980 起的箱号；不读取业务任务、不改业务 Redis、MinIO 或数据库。当前验证覆盖 C/C++/Python 正常程序、错误答案、编译错误、超时、输出超限、编译缓存复用，以及结果发布和任务确认，共 8 个样例。

工作目录计入专用文件系统容量；退出前先停止测试进程，再回收临时文件。结果及进程日志保留在 root 私有维护目录的 `verification-*` 中。该脚本属于当前主机的部署验证，不在普通 CI 中自动运行。
