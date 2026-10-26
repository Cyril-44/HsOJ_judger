# 交互程序的目录权限

系统 Worker 使用 `UMask=0077`，而 isolate 内的程序使用独立 UID。
`stageProgram` 把可执行文件或解释型源码放在运行根目录下的 `program/` 子目录。
只有文件的 `0755`/`0644` 权限还不够：`MkdirAll(..., 0755)` 会被 umask 收窄为
`0700`，沙箱用户无法经过这一层目录。表现是所有交互测试点立即 RE，C++ 提示
`execve: Permission denied`，Python 提示无法打开源码。

暂存程序后显式设置这个目录为 `0755`。私有父目录和生产服务的 umask 保持不变，
只开放本次沙箱挂载中程序所在子目录的遍历和读取。无需改变题目、头文件、交互器、
数据库、MinIO 权限或历史结果。通信题复用同一个程序暂存函数。

## 本机回归

```bash
JUDGE_SECURITY_REAL_ISOLATE=1 go test -race ./internal/executor \
  -run '^TestRealIsolateInteractivePrivateUmask$' -v
```

测试在子进程设置 `0077`，通过实际 isolate UID 运行 C++/Python 与 testlib 交互器，
验证正常回复、错误回复、双向记录和关闭记录。使用 box 980–995，与生产 box 900–915
分开，并继续使用跨进程箱号锁。普通 CI 无此显式环境变量时会跳过。
这类权限回归不能仅用同 UID 的 LocalRunner 验证。

更新后的 `ci/deploy/verify_installed.py` 将四个交互案例加入部署后检查，共 17 个案例。
该脚本需要管理员身份，在专用用户下运行已安装 Worker，连接独立临时 Redis 与本地
虚构文件服务，不连接业务队列、数据库或桶：

```bash
sudo python3 /home/cyril/HsOJ/judger/ci/deploy/verify_installed.py
```

现有服务通过 `deploy/install-release.py` 安装新版本；安装器保留旧版本、配置与切换
记录，启动失败会回退。部署后从提交详情页重测，系统追加评测修订，原 RE 历史保留。
