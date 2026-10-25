# 通信题示例

三种模式使用独立的交互器文件。测试数据的答案为 `2*x+1`。

| 模式 | 交互器 | 选手提交 |
| --- | --- | --- |
| 两个程序，A 结束后运行 B | `interactor_dual_source.cpp` | `dual_source/main.cpp` 和 `dual_source/partner.cpp` |
| 一个程序依次启动两次 | `interactor_shared_source.cpp` | `shared_source/solution.cpp` |
| 普通单次交互 | `interactor_single_source.cpp` | `single_source/solution.cpp` |

前两种只启动一个 interactor。A 从默认 stdin/stdout 交互；B 的输出读管道和输入写管道分别由 `argv[4]`、`argv[5]` 提供。
Worker 等 A 进程退出后再启动 B，B 的时限从启动时开始计算。交互器保留 A 的结果并自行组织发给 B 的输入。
对 testlib 调用 `registerInteraction(4, argv)`；不要把 B 的管道路径当成 testlib 参数。

第三种只启动一次选手程序，交互器使用普通 `registerInteraction(argc, argv)`。
若使用函数题形式，可改为提交 `single_source/functions.cpp`，并在题目中启用 `single_source/harness.cpp`；链接后的程序仍只执行一次。

在前端配置中切换模式仅启用对应的交互器资产。文件管理器可右键设置 interactor、checker、header 或可选 harness。
不需要把三种实现写入同一个文件中用阶段参数区分。

`testdata/` 保存输入和答案，`expected/` 保存 A、B 程序的预期输出。单次模式只有最终输出。
`go test ./internal/executor -run TestCommunicationTemplates -count=1` 会实际编译并运行这些文件，并校验 A/B 独立耗时及 A+B 总用时。
