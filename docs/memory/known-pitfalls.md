# 已知坑

> 测试与 CI 中不显然、容易复发的问题及做法。

- 2026-09-30 跟踪 CI 时，`gh run watch` 遇到 GitHub API 502 会提前退出。用 `gh run view ID --json status,conclusion` 轮询到结束。
- 2026-11-15 经 Windows OpenSSH 执行 PowerShell 命令：`powershell.exe -EncodedCommand …` 在测试机上不管加什么参数都以 -1（ah 显示 `status 4294967295`）退出且没有输出，普通 `-Command` 正常，pwsh 7 不受影响；推测是安全软件拦截了 encoded command（待验证）。另外 pwsh 用 `-EncodedCommand` 时错误流会以 `#< CLIXML` 输出。做法：命令放进 base64，在 `-Command` 里用 `[scriptblock]::Create(... FromBase64String ...)` 解码执行（`internal/sshclient/shell_select.go` 的 `powerShellCommand`）。
- 2026-11-15 PowerShell 先输出字符串、再输出对象时，表格格式化有延迟，紧接着 `exit` 会把表格丢掉（例：`Write-Output x; ls | Select -First 2 Name` 只打印 x）。做法：用户命令放进 `& { … } | Out-Default`，先把输出刷完再 `exit`。
