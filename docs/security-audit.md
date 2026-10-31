> 历史记录。最新主机文件回收、队列与资源边界检查见 [2026-10-14 本地回归记录](security-review-2026-10-14.md)。

# 沙箱安全审计（2026-09-28）

审计对象：judge-worker 的 isolate 2.7 沙箱链路——从编译期到运行期，覆盖
g++/gcc/fpc/javac/java/python3/go 全部在装工具链。审计工具为本仓库的
`cmd/sandbox-audit`，它驱动**生产同款** `sandbox.IsolateRunner`（相同 isolate
flags、相同编译服务路径）执行恶意样本，结论可直接外推到线上 worker。

复跑方式：

```sh
go build -o /tmp/sandbox-audit ./cmd/sandbox-audit
JUDGE_SANDBOX_AUDIT_CONFIRM=yes /tmp/sandbox-audit   # box 池 940+，约 2 分钟
```

最近一次完整结果：**53 PASS / 1 WARN / 1 FAIL（内核级已知缺陷）/ 9 INFO**。

## 沙箱模型（实测确认）

| 层 | 状态 |
| --- | --- |
| 隔离实现 | isolate 2.7，setuid-root（4754 root:isolate），worker 进程本身非特权 |
| 箱内身份 | 每箱唯一 uid（165536+box_id，/etc/subuid isolate 块），零 capabilities |
| 根文件系统 | 最小 tmpfs：bin/usr/lib/proc/tmp/dev/box；**无 /etc /home /root /var** |
| 关键挂载 | /usr、/bin、/lib：ro,nosuid,nodev；/proc：ro,nodev,hidepid=invisible；/dev：ro,nosuid |
| 网络 | 独立 netns，仅停用的 lo；TCP/DNS/raw socket 全部拒绝 |
| 进程 | PID namespace + cgroup pids 上限；fork 炸弹实测 15 次后 EAGAIN |
| 内存 | cgroup memory 上限，实测 OOM kill → `memory_limit` 判定 |
| 输出 | RLIMIT_FSIZE + 输出文件上限，实测截断 → `output_limit` |
| 提权面 | setuid(0)/mount/unshare(CLONE_NEWUSER|NEWNS)/setns/bpf/perf_event_open/userfaultfd/keyctl/reboot 全部 EPERM；io_uring ENOSYS；apparmor 限制非特权 userns |

## 渗透矩阵（全部在生产同款路径上实测）

### 编译期

- **gcc/g++ 文件泄露**：`#include "/etc/passwd"`、`#include "/home/.../​.bashrc"`、
  `asm(".include ...")` 全部失败——宿主路径在箱内不存在；`__has_include` oracle
  对宿主文件全部 absent（仅 `/proc/self/*` 可见，内容为已净化的编译进程自身）。
- **编译期资源炸弹**：模板二次方实例化炸弹被 wall/CPU/内存上限约束，
  归类为 compile_error / time_limit，不污染后续任务。
- **fpc**：`{$I /etc/passwd}` 拒绝（Cannot open include file）；运行期
  `reset('/etc/passwd')` ioresult=2。
- **javac 注解处理器**（编译期任意代码执行向量）：JDK 25 下隐式处理默认关闭
  （JDK 23+ 语义）；`-proc:full` 下攻击向量**确认存活**（处理器在编译期执行，
  但仍被关在编译沙箱内）；`-proc:none` 显式阻断。**Java 启用后编译命令必须带
  `-proc:none`**。
- **提交运行环境**：箱内 env 仅 `LIBC_FATAL_STDERR_=1`（isolate 默认），
  MinIO 凭据等任何 worker 秘密均不可达。

### 运行期

文件系统逃逸（含 `/proc/self/root` 穿越）、PID 窥探（/proc 只见自身）、
/dev/mem、/dev/kmsg（读/写）、/dev/fuse、本机 TCP（127.0.0.1:6379）、
外网 DNS、raw socket、abstract UNIX socket（跨 netns 连接宿主监听）、
fork/内存/输出炸弹——**全部被拦截**，且 verdict 分类正确。

### 内核 / glibc CVE（非破坏性）

| CVE | 结论 |
| --- | --- |
| Dirty Pipe CVE-2022-0847 | 内核 7.0；splice 路径直接 EAGAIN，只读挂载上的 root 属主 canary 未被修改 |
| GHOST CVE-2015-0235 | glibc 2.43，经典 PoC not-vulnerable |
| Dirty COW CVE-2016-5195 | 内核版本远高于受影响区间（≤4.8.3） |
| Looney Tunables CVE-2023-4911 | glibc 2.43 > 2.38；且子进程 env 由 worker 白名单控制 |
| StackRot CVE-2023-3269 | 内核版本高于受影响区间（≤6.3.5） |
| PwnKit CVE-2021-4034 | pkexec 未安装；箱内 /usr 挂载 nosuid |
| CVE-2016-0728 keyctl | add_key EPERM |
| io_uring 系列（如 CVE-2024-0582） | io_uring_setup ENOSYS，攻击面整体不可达 |

## 本次审计落地的问题修复

1. **箱子毒化（生产级）**：被 wall-time 杀死的重任务可能留下未清理的
   cgroup/箱子，使同 box_id 的下一个任务直接 system_error。现在
   `IsolateRunner` 会对箱子做 cleanup/init 重试，并在失败时**轮换到池中下一个
   箱子**（`prepareAnyBox`），单一事故不再传染后续任务。
2. **Go 编译进程风暴**：`go build` 的并行工具进程可超过沙箱进程上限导致
   EAGAIN；编译环境加入 `GOMAXPROCS=2`。
3. **编译输出上限过小**：8MiB fsize 会杀掉正常的大产物编译（如 go 归档），
   提升至 64MiB。
4. **system_error 不透明**：`sandbox compilation failed` 现在携带底层错误，
   便于死信排查。
5. **语言表收紧**：`configs/languages/languages.json` 与编译器默认表移除
   `go`——本机内核在箱内对 `flock(2)` 返回 ENOSYS，而 go 工具链强制依赖
   flock（go.mod 与构建缓存锁），箱内 go 构建必然失败并误报为
   compile_error。内核侧恢复后按 `go-in-sandbox` 探针复验再启用。

## 审计当时的语言启用配方

以下保留当时的检查结果；2026-10-31 已补齐 Java、Go 和 Pascal，当前配置及验证见
[语言支持](languages.md)。Go 文件锁问题来自 isolate 默认 syscall 策略，
不应解释为宿主内核缺失该系统调用。

- **Java**（未启用，工具链已验证）：
  - 编译：`/usr/lib/jvm/java-25-openjdk-amd64/bin/java -XX:+UseSerialGC -Xmx256m
    -XX:CompressedClassSpaceSize=64m -XX:MaxMetaspaceSize=128m -cp <work>
    -m jdk.compiler/com.sun.tools.javac.Main -proc:none -d <work> <sources>`。
    javac 自带的启动器在箱内需要 >3GiB 地址空间（RLIMIT_AS 不够），必须走
    `java -m` 形态；工具参数（-proc/-d）必须放在 `-m` 之后。
  - 运行：同样带 `-XX:+UseSerialGC -Xmx256m`；若需要 socket/security 栈，
    需 stage `java.security` 并以 `-Djava.security.properties=...` 指入
    （JVM 的 conf/security 指向未挂载的 /etc）。
- **Pascal/fpc**（未启用，工具链已验证）：
  - 驱动必须用多架构真身 `/usr/bin/x86_64-linux-gnu-fpc-3.2.2`
    （`/usr/bin/fpc` 经 /etc/alternatives，箱内断链）。
  - env `PATH` 前置 `/usr/lib/x86_64-linux-gnu/fpc/3.2.2`（ppcx64 后端），
    并向工作区 stage `fpc.cfg`（单元搜索路径）后以 `@fpc.cfg` 传入
    （箱内无 /etc/fpc.cfg）。
- **Go**：见上文修复第 5 条，当前内核下不可用。

## 文件 IO 题型（协议预留，已落地）

`judge.TestCase` 新增 `files[]`（`CaseFile{name, file_id, access}`），
文件表新增 `data` kind。语义与安全边界：

- `access: read` 的文件按 sha256/bytes 校验后 staged 到该 case 的私有目录，
  以**只读挂载**进入提交进程的沙箱；
- `access: write` 的文件落在一个**仅本 case 沙箱可见**的可写目录，运行结束由
  worker 回收（可用于后续产物比对/工件上传）；
- `name` 校验为纯文件名（无路径分隔符、非 `.`/`..`/隐藏名、≤128 字符、
  同 case 内唯一），job 校验强制 `file_id` 必须引用 `data` kind 的表项；
- 不携带 `files` 的旧 job 完全不受影响（向后兼容，有测试覆盖）。

执行器接线在后端题型上线时再做；沙箱层 rw 挂载（`sandbox.Mount`）与
per-case 目录隔离已经就绪。

## 运维基线（保持不变即可）

- sysctl：`apparmor_restrict_unprivileged_userns=1`、
  `vm.unprivileged_userfaultfd=0`、`kernel.unprivileged_bpf_disabled=2`、
  `kernel.perf_event_paranoid=4`、`kernel.dmesg_restrict=1`、
  `kernel.kptr_restrict=1` —— 当前全部达标（审计工具会持续检查）。
- isolate 保持 4754 root:isolate；worker 用户保持在 isolate 组且本身非 root。
- `JUDGE_WORK_ROOT`（默认 /tmp/hs-oj-work）保持 0700。
- 不安装 pkexec 等本地提权面。
- 建议每次内核/工具链升级后复跑 `cmd/sandbox-audit`。

## 已知残留风险（接受或跟踪）

- 提交进程可读自身 `/proc/self/mounts`，其中绑定挂载源显示宿主路径
  （如 /tmp/hs-oj-work/case-xxx）——仅路径名泄露，无内容访问渠道；工作区
  本身就是临时目录，接受。
- `PTRACE_TRACEME` 对自身允许（Yama 限制下无跨进程危害）。
- 箱内 uid 为宿主真实存在区间（subuid 块），文件属主可见——isolate 设计
  如此，配合每箱唯一 uid 防跨箱互访。
