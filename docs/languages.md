# 已启用的语言

语言配置统一保存在 `configs/languages/languages.json`；未指定外部配置时的编译器默认表
也从这份文件生成。网站当前显示的 14 个选项均有真实编译和运行支持：

| 选项 | 工具链 / 默认标准 |
| --- | --- |
| C++ 11 / 14 / 17 / 20 / 23 | `/usr/bin/g++`，按 `language_version` 设置标准；省略时 C++17 |
| Java 8 / 11 / 17 / 21 / 25 | `/usr/lib/jvm/java-<版本>-openjdk-amd64/bin/{javac,jar,java}`；省略时 17 |
| Free Pascal | FPC 3.2.2 的 `ppcx64`；显式配置单元和链接库目录 |
| Python 3 | `/usr/bin/python3` |
| Go | `/usr/bin/go`，禁用 cgo、网络依赖和自动下载工具链 |
| C | `/usr/bin/gcc`，默认 C11 |

部署时须安装对应工具链。Worker 启动会检查所有配置版本的工具路径，缺失即启动失败。
主机安装路径不同，应修改部署配置。题目自己的语言白名单仍由作者配置；新题默认仅启用
C++14/17/20。

## 编译与运行边界

- Java 源码以 `Main.java` 编译；入口为 `public class Main`。禁用 annotation processor。
  javac 与 jar 在隔离环境内顺序执行，共用编译 CPU/墙钟预算；所有 class 文件打包成单个
  JAR，供缓存、逐测试点、交互和通信执行器复用。
- Debian JDK 的配置链接指向 `/etc/java-<版本>-openjdk`；只有固定 JDK 启动器获得该目录的
  只读挂载。其他 `/etc` 文件、宿主凭据和业务目录均不暴露。
- Go 编译仅放开 isolate 的 inode 锁限制（`--syscalls=65531`），保留其余限制。
  这是可信编译路径的内部设置，不是任务参数；选手程序运行仍禁止文件锁。
  构建缓存和 GOPATH 都位于当次编译目录，`-p=1`、`GOMAXPROCS=1` 限制编译并行度。
- Java、Go 的运行线程上限至少分别为 32、16；不改变测试点 CPU、物理内存、输出和墙钟限制。
  Java 使用 Serial GC、单 CPU 提示、半数物理内存作为最大堆；Go 使用 `GOMAXPROCS=1`。
  进程/线程的资源仍由整个 sandbox 的 cgroup 汇总。

## 验证与部署

`bash ci/run.sh` 执行竞态测试、静态检查、构建、部署脚本回归和依赖扫描。
已安装主机的真实隔离验证：

```bash
sudo python3 ci/deploy/verify_installed.py
# 上线前也可验证完整候选目录：
sudo python3 ci/deploy/verify_installed.py --release /opt/hsoj-judge/releases/<版本>
```

该检查使用专用非 root 用户、独立 Redis UNIX socket、本地文件夹具和 box 980–995，
不读取线上任务、MinIO 或数据库。覆盖全部 14 个选项及 Java 实际 JVM 版本、Scanner、
附加 class、打包缓存、Go 运行文件锁限制、三种新增语言的交互、CE/TLE 和原有评测路径。
安装仍使用 `deploy/install-release.py` 的校验清单、旧版本保留及启动失败自动回退流程，
保留 CPU 与并行配置。
