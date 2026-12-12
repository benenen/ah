# 回归性质与验证边界

以 `d326cad` 的 77 个提交为起点，按 `git log --grep='^fix'` 检出 16 个修复提交。一个提交可能处理多个问题。下表区分生成式测试、固定场景和环境检查，未穷尽夹在功能提交中的修复。

## 有界验证与推导

### 标签等价关系

令 F 为 Go 的 unicode.SimpleFold，K 为 foldTag。对每个合法 Unicode 标量 r，TestTagFoldAllRunes 穷举检查 K(r) = K(F(r)) 且 K(r) 与 r 满足 EqualFold。沿折叠环逐步应用第一个等式可得同环同键。若两键相同，由第二个条件及等价关系的传递性可得两个字符同环。每个标量映为一个标量，因 UTF-8 可唯一解码，结论逐字符推广到任意合法 UTF-8 字符串。

处理前 i 个输入后，输出恰含每个非空标签等价类的首次拼写，按首次出现排序。空输入成立。下一项去空白后为空或已见时输出不变，否则仅追加该项并登记该类，故归纳成立。FuzzTagEdits 以逐项 EqualFold 为参照，同时检查移除、缺失项报错和原切片不变。

**反例**　小写化不能替代 EqualFold。Σ 与 ς 经 EqualFold 比较相等，小写化分别得到 σ 和 ς。当前 TOML 配置校验用小写化判重，CLI 去重和 HasTag 用 EqualFold，二者对这对标签结论不同。本轮保留旧配置的读取规则。

### 历史状态与查询

假定数据库只经 Store 修改，SQLite 将成功的写语句串行化。固定一个未复用的 ID，初态为 running。Finish 唯一允许的转移是从 running 到 success、failed、canceled 之一，SQL 更新条件要求旧状态为 running。按写入顺序归纳，第一次成功更新后再无语句能使该 ID 回到 running。Clean 只删除终态，AUTOINCREMENT 排除 ID 重用。因此成功完成次数 ≤ 1。崩溃可能使记录永远停在 running，不能保证恰好一次。

对固定状态 s，索引按 (status, rowid) 排列，id 为 INTEGER PRIMARY KEY。取 s 的连续区间逆序扫描与按 id 降序再过滤 s 同序。其余谓词只丢弃行，取前 k 条保持同一结果。TestStatusSearchMatchesUnfilteredOrder 检查 4 种状态和 5 个截断长度。TestHistoryFinishTraces 枚举 125 条三步轨迹，TestHistoryFinishHasOneWinnerAcrossHandles 另外检查多连接竞争。

### 路径与删除

远端单个条目非空、不为点或双点且不含斜线，故在规范绝对 POSIX 根目录下拼接只会增加一个分量。对深度归纳得到词法包含关系。此结论不涉及符号链接切换、不同连接指向同一存储或并发替换目录。TestPlanRejectsSymlinkAndRelativeSelfCopy 检查 12 组路径的预览和写入均拒绝自复制。

**反例**　内容 aaaa 与 bbbb 可具有相同长度、权限和修改时间。TestFastCompareAndPreserveTimes 展示快速比较会跳过这种差异。即使关闭快速比较，删除前的 sameInventory 也只复查清单元数据，见[既有复现记录](memory/known-pitfalls.md)。需要稳定源内容时应使用只读快照。

## 历史修复对应检查

| 提交 | 性质或检查 | 边界 |
| --- | --- | --- |
| 7e61b38、788108f | TestDialTimeoutErrorDescribesStageAndHint 改变超时预算，检查阶段、提示和错误链 | 未穷举计时器竞争 |
| 6221e6c | TestPlainExportPortRoundTrip、TestHistoryConnectionFilterUsesCharacterPrefixes、TestDirectorySyncFailureRetainsExtras | 备份与删除现可组合，见 TestSyncBackupAndDelete。未模拟断电 |
| 4987303、631bdcc | TestExpandHomeTilde、FuzzPowerShellCommandEncoding 检查路径和脚本封装 | 未验证所有信任回调时序和真实 Windows shell |
| c88b234 | TestBackupKeepFlagBounds、TestFlagScope、FuzzForwardTableCell | 运行参数检查覆盖一级子命令 |
| d6f8e8e | TestLocalPathsRejectsAllUnicodeControls、TestRemotePathsPreserveNamesAndDirectorySuffixes | 远端断线尚缺生成式故障注入 |
| e3701ba | TestStaleClassification 枚举状态、套接字和取消组合 | 并发 Stop 与 Close 仍用场景测试 |
| c6c9b06 | FuzzRemoteDirectoryEntryStaysUnderRoot、自复制矩阵、TestResumeRejectsCorruptPartialAndChangedSource 在 5 个偏移破坏片段 | 未枚举文件系统错误 |
| 661faae | TestDialRejectsInvalidOptionShell 枚举非法字符，动态转发有超时及取消场景 | Windows 子进程生命周期和 sudo 仍缺生成式验证 |
| c5b1177 | TestFlagScope、TestJumpGraphsExhaustively、FuzzTagEdits、TestPollByteDrainsBufferedBytesOnHUP、TestHistoryRunForceOverride | 跳板图穷举限 4 节点，另测链长至 40 |
| 4ca4ba3 | TestAgentAuthenticationAfterSlowTrustDecision、启动锁下的 kill 和 restart | 固定时序场景 |
| 0266aaa、1d51684 | TestShellTabCompletion、Windows 交叉编译 | 环境回归，尚无生成式测试 |
| 9759d83、53f436e | FuzzProgressBarRedraw、TestTerminalModesForwardUTF8AndRemappedErase | 终端模式受平台限制 |

## 性能复测

在两个版本使用同一份基准测试文件，分别编译测试二进制，交替运行 5 次。可用以下命令复测当前版本。

```sh
go test ./internal/history ./internal/cli -run '^$' -bench 'FindLastFailure|NormalizeTags' -benchmem -benchtime=400ms -count=5
```

Linux amd64 本机单次操作耗时中位数如下。数据库已打开，建索引和插入数据均不计时。首次打开已有库需要构建索引，后续写入需要维护索引。4096 个标签的每次分配从约 240 KB 增至 284 KB。

| 输入 | d326cad | 本轮 |
| --- | ---: | ---: |
| 10 万条记录中仅最早一条失败，取最近一条失败 | 10.205 ms | 75.673 µs |
| 4096 个不同的小写 ASCII 标签 | 43.349 ms | 390.728 µs |
| 4 个不同的小写 ASCII 标签 | 215.1 ns | 138.0 ns |

这些数据不包含进程启动、SSH 握手或文件传输。
