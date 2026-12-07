评测端统一验证入口：`bash ci/run.sh`。

语言回归及部署验证已扩充至网站显示的全部 14 个选项，含 Java 的实际 JVM 版本、
多 class 打包和缓存、Go 编译文件锁与运行限制、Java/Go/Pascal 交互，以及新增语言
的 CE/TLE。`verify_installed.py --release <完整候选目录>` 可在上线前验证候选版本。
当前专用用户检查共 40 个案例；命令与资源边界见 [`docs/languages.md`](../docs/languages.md)。

保留实际协议解析、文件完整性和路径边界、评分依赖、编译与执行器测试，并启用并发竞态检查。对象必须使用文件 UUID 作为桶内键；任务不携带 MinIO 凭证。Linux 沙箱功能测试按各自环境条件运行，缺少内核能力时会明确跳过。

执行器回归实际编译运行三种通信模式：双源码、同源码编译一次依次启动两次，以及普通单次交互。
一个 interactor 在 A/B 之间保留状态，选手目录和管道相互独立，B 的时限从实际启动计算。
检查 A/B CPU 用时、A+B 总和、峰值内存、完整大输出、错误回复和可选 harness；不会启动已部署 Worker。
`TestCommunicationTemplates` 直接使用 `examples/communication/` 中三个独立交互器和样例。

`ci/security` 使用本地临时数据验证文件回收、对象存储目标限制、并发下载去重、检查器内存和缓存容量。队列测试启动独立的 `redis-server`，仅监听私有 UNIX socket，不连接业务 Redis。运行环境需安装 Python 3、C++ 编译器与 Redis 8.0.5；GitHub Actions 从 Redis 官方发布源下载带 SHA-256 校验的 8.0.5 源码，并优先使用该构建的 `redis-server`/`redis-cli`，以匹配部署主机的 ACL 命令支持。

入口同时执行 `go vet`、构建与固定版本的 `govulncheck`（扫描生产 Worker 的可达调用）。扫描器读取公开漏洞数据库。

真实 isolate 文件边界测试需在评测主机执行：

```bash
JUDGE_SECURITY_REAL_ISOLATE=1 go test -race ./ci/security -run TestRealIsolateSymlinkRecovery -v
JUDGE_SECURITY_REAL_ISOLATE=1 go test -race ./internal/checker -run TestRealIsolateTestlibPrivateFiles -v
```

该测试使用临时文件与 box 960–975；它和 Worker 使用相同的跨进程箱号锁。普通 CI 会明确跳过这一项。

Checker 回归使用本地临时 C++/testlib 程序和 `0600` 文件，复现生产服务
`UMask=0077` 下的文件交接；真实 isolate 验证 AC/WA、单独的提交答案文件、
空输入/答案，以及 Checker 无法改写测试文件。不连接业务队列或数据库。
默认比较器回归还覆盖逐行尾空白与末尾空行归一化、CRLF、长行和跨 64 KiB
边界空白，并断言 WA 报告 1-based 行号和词序号、AC 写入
`output and answer are identical.`。执行器测试检查有界诊断进入 `checker_message`，
检查器输出文件通过 `checker_output_file` 引用；常规错误消息不重复该诊断。

`ci/deploy/run.sh` 验证部署检查脚本、服务启动依赖和 MinIO 身份检查工具；只使用本地临时 Redis 与 HTTP 模拟服务，不执行管理员安装。Redis 权限模板的实际交付回归位于 `ci/security/redis_acl_test.go`。详细部署步骤见 [`deploy/README.zh-CN.md`](../deploy/README.zh-CN.md)。

已部署的本机还可以明确执行以下验证，需要管理员权限、已安装的 `hsoj-judge` 账户、isolate、Redis CLI 和当前发布版本：

```bash
sudo python3 /home/cyril/HsOJ/judger/ci/deploy/verify_installed.py
```

脚本以专用账户运行 `/opt/hsoj-judge/current` 中的真实 Worker，使用生产语言定义、testlib 和相同的 Redis ACL 模板。它启动仅监听私有 UNIX socket 的临时 Redis，以及提供虚构 UUID 文件的本机 HTTP 服务；同一服务只接受写入独立测试 artifact bucket 的 PUT。终态结果必须使用 v4 且不含内联输出字节，脚本会校验 artifact 引用的字节数和 SHA-256。使用 box 980 起的箱号；不读取业务任务、不改业务 Redis、MinIO 或数据库。当前验证覆盖 C/C++/Python 正常程序、错误答案、编译错误、超时、输出超限、编译缓存复用，以及结果发布和任务确认，共 13 个样例，包含 `UMask=0077` 下的 testlib AC/WA、文件 IO、提交答案和空输入/答案。

工作目录计入专用文件系统容量；退出前先停止测试进程，再回收临时文件。结果及进程日志保留在 root 私有维护目录的 `verification-*` 中。该脚本属于当前主机的部署验证，不在普通 CI 中自动运行。

实时评测回归验证跨 Subtask、跨提交的全局测试点池、单核模式、指定 CPU 独占与归还、编译共享执行槽、交互沙箱成对预留、取消后等待清理、异常后容量归还、完整逐点通知，以及任务所有权转移后的进度发布限制。部署回归验证配置保留和版本安装失败回退。均使用本地隔离 fixture。

协议版本保持 Job/Progress v3；只有终态 `judge.job_result` 使用 v4。结果回归为 100 个
各含 170,000 字节输出的测试点写入 file-backed artifact fixture，逐个校验引用、字节数和
SHA-256，并确认 Redis 发布及往返解析后的终态 payload 小于 1 MiB，且不含内联输出。
MinIO fake-S3 回归上传 64 MiB 对象，使用固定 8 MiB multipart 分块并检查对象元数据。
交互和通信阶段记录及取消后终止任务的回归仍保留。

提交答案回归验证跨测试点、跨 Subtask 的独立文件映射，普通比较、token 比较与 testlib SPJ 共用处理路径，SPJ 可读取输入及标准答案，以及未知文件 UUID、文件类型错误和传统任务混入答案文件引用时的协议校验。
`tests[].submission` 留空表示旧提交中缺失新数据要求的答案文件，该测试点直接 WA 并继续评测其他点；
提交的空文件仍通过非空 UUID 正常比较。回归同时覆盖空答案与真正空文件的区别。

交互权限回归：`JUDGE_SECURITY_REAL_ISOLATE=1 go test -race ./internal/executor -run '^TestRealIsolateInteractivePrivateUmask$' -v`。
在子进程使用生产 `UMask=0077` 和真实 isolate UID，验证 C++/Python 可经过嵌套程序目录、
正确/错误回复、双向捕获和关闭记录。使用 box 980–995，不读取业务任务或文件。
部署后的专用用户检查同步增加四个交互案例，共 17 个；背景见
[`docs/interactive-permissions.md`](../docs/interactive-permissions.md)。

交互题提供 checker 时，先完成交互，再对交互器写入 argv[2] 的完整结果文件运行
特殊比较器；未提供时继续使用 interactor 的判定。checker 每个任务只编译一次。
`TestInteractiveOptionalCheckerUsesCompleteInteractorResult` 验证超出预览大小的结果，
真实 isolate/UMask=0077 回归增加 checker 接受与拒绝两个案例。两者均使用本地
fixture 的代码和文件，不访问业务数据。

编译成功通过独立 `compiled` 进度通知，发生在选手源码编译结束之后、测试点排队之前；不依赖第一个测试点启动或最终评测包。与 API 的协议文件同步维护。
