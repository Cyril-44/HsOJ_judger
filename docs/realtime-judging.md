# 实时评测与并行执行

Worker 通过结果 Redis Stream 发送 `judge.job_progress`，API 将进度和不可变历史一起提交到 PostgreSQL，再通知提交详情页。每次连接先发送数据库中的最新快照；15 秒心跳维持连接，前端自动刷新访问凭证、重连，并以 5 秒轮询兜底。进度读取无需重复申请 reCAPTCHA。

页面区分准备与编译、等待测试、正在测试和已完成。并行时同时显示所有正在运行的测试点；单点完成即可显示 AC、WA 等判定、耗时、内存和实际得分。每个测试点生成的文件仅保留最多 1 KiB 预览、总字节数和截断状态。编译日志单独保存。重新评测始终创建新修订。

进度消息只携带任务/运行/测试点标识和有界统计，不包含测试数据正文。发布校验 Redis 任务所有权；接收校验运行编号、修订次数、测试点标识和序号。数据库保存流位置，重复或较旧消息不回退状态，最终结果优先。结果接收失败后，API 会先重放同一消费者未确认的消息；提交数据库后才确认。

## 配置线程数和 CPU

生产服务读取 `/etc/hsoj/judge.env`，由管理员选择：

```dotenv
JUDGE_CPUS="2,4-5"
JUDGE_MAX_CONCURRENT_CASES="3"
```

上例最多同时执行三个测试点，只使用 CPU 2、4、5。编号可用逗号和闭区间；必须存在并在服务允许的 CPU 集合内。线程数必须在 1 到所选 CPU 数量之间，非法配置启动时直接报错。用 `lscpu -e=CPU,CORE,SOCKET,ONLINE` 检查编号；优先选择不同物理核心，以减少相互影响。

```bash
sudoedit /etc/hsoj/judge.env
sudo systemctl restart hsoj-judge.service
journalctl -u hsoj-judge.service -n 30 --no-pager
```

单核模式设置 `JUDGE_CPUS="2"`、`JUDGE_MAX_CONCURRENT_CASES="1"`，始终只同时执行一个测试点或编译任务，测试点仍可跨组轮转。默认线程数仍为 1。前台运行也可以使用 `bin/judge-worker --cpus 2,4-5 --parallelism 3`，命令行覆盖环境配置；其余生产沙箱、存储和身份配置仍必须齐全。部署包准备工具保留用户配置的线程数。

Worker 的全局工作池始终以测试点为执行单位，跨 Subtask、跨提交共享线程上限。各 Subtask 的测试点轮流进入队列，大组不会挡住其他组；数组原位置仍决定测试点编号，乱序完成不会串号。每份提交复用一次编译和已下载文件。Worker 同时准备最多 `max(2, 线程数)` 份提交，不再等待上一份提交完成才领取下一份。

API 在提交和 outbox 入库后批量发布，每批最多 64 份提交，通过 Redis pipeline 一次发送。每份任务带齐所有 Subtask 和测试点。发布失败保留 outbox 供重试，重复结果仍按任务身份去重。

Worker 在领取测试点时检查是否可跳过，并在拿到执行槽后再次检查。`min` 组出现已判定的 0% 时，尚未开始的同组点可跳过。依赖要求前置组每个点均为 AC 且原始得分为 100%。一旦确认依赖失败，尚未开始的下游点也可跳过。未确定的依赖不阻塞并行执行，已开始的点照常返回真实结果。跳过的点以原编号发送 `skipped` 完成事件，由 API 汇总最终分数。每次评测只维护本次运行的内存状态。

每个活动测试点独占一个配置的 CPU；交互题参与者、通信题各阶段、自定义 checker 使用该点租用的 CPU。编译和链接也进入同一工作池并租用 CPU，避免其他提交的编译与测试点共用一个 CPU。CPU 时间仍按各点沙箱统计，不用整次任务墙钟时间代替。

当前 isolate 池固定 16 个 box。全局调度同时限制执行槽和沙箱容量：普通题预留一个，交互/通信题一次预留两个，不会出现两份交互任务分别占一半沙箱而互相等待。有效并发受线程数、CPU 数和沙箱容量限制：普通题最多 16 点，交互/通信题最多 8 点；混合题型共同计入这一总量。

## 更新现有系统服务

完成构建后，准备含以下文件的独立目录，并生成 `sha256.json`（键为下列相对路径，值为 SHA-256）：

- `bin/judge-worker`
- `configs/languages/languages.json`
- `assets/testlib/testlib.h`

在 API、前端更新后运行：

```bash
sudo python3 /home/cyril/HsOJ/judger/deploy/install-release.py /absolute/path/to/worker-realtime-RELEASE
```

安装器核对完整文件清单和复制后的校验和，拒绝符号链接；将新版本写到 `/opt/hsoj-judge/releases/<目录名>`，停止服务后原子切换 `current` 并启动。启动检查失败自动切回旧版本。重复执行会复用校验通过的暂存版本；不完整的暂存版本另行保留并创建新目录。新旧版本以及切换历史全部保留，原 CPU、线程数和凭据配置保持不变。维护时中断的任务保留在队列，Worker 会通过原有租约回收逻辑继续处理。

评测消息格式变更时，按[部署说明](../deploy/README.zh-CN.md)排空队列并配套更新 API 和 Worker。
