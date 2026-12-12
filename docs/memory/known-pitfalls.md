# 已知坑

> 测试与 CI 中不显然、容易复发的问题及做法。

- 2026-09-30 跟踪 CI 时，`gh run watch` 遇到 GitHub API 502 会提前退出。用 `gh run view ID --json status,conclusion` 轮询到结束。
- 2026-11-15 经 Windows OpenSSH 执行 PowerShell 命令：`powershell.exe -EncodedCommand …` 在测试机上不管加什么参数都以 -1（ah 显示 `status 4294967295`）退出且没有输出，普通 `-Command` 正常，pwsh 7 不受影响；推测是安全软件拦截了 encoded command（待验证）。另外 pwsh 用 `-EncodedCommand` 时错误流会以 `#< CLIXML` 输出。做法：命令放进 base64，在 `-Command` 里用 `[scriptblock]::Create(... FromBase64String ...)` 解码执行（`internal/sshclient/shell_select.go` 的 `powerShellCommand`）。
- 2026-11-15 PowerShell 先输出字符串、再输出对象时，表格格式化有延迟，紧接着 `exit` 会把表格丢掉（例：`Write-Output x; ls | Select -First 2 Name` 只打印 x）。做法：用户命令放进 `& { … } | Out-Default`，先把输出刷完再 `exit`。
- 2026-12-07 `sync --delete` 可能在源文件被原地改写后继续删除目标多余文件。删除前复查比较文件名、权限、大小和修改时间，即使关闭 `--fast`，也发现不了长度和元数据都相同的内容修改。已在本地同步的进度回调中复现等长改写并恢复原时间。排查时可用稳定的源快照复测，参见 `internal/transfer/sync.go` 的 `sameInventory`。
- 2026-12-12 macOS CI 的 `TestDirectoryDiffBatchedPreviewMatchesLocal` 比较失败。测试 SFTP 返回 `/var/…`，本地解析为 `/private/var/…`，统一目标路径前缀后 28 项完全一致（[运行日志](https://github.com/benenen/ah/actions/runs/48982406950/job/150658086706)）。本地与模拟 SFTP 共用临时目录时，可先对 `t.TempDir()` 调用 `filepath.EvalSymlinks` 再构造两端路径。
