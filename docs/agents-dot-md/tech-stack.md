# 技术栈与验证

> 引入依赖、实现 Go 代码或执行构建时读取。

Go 版本和依赖见 [go.mod](../../go.mod)。新增依赖前先检查现有依赖是否能满足需求，再核对兼容性并固定版本。底层包独立于 Cobra。CLI 提供密码输入和主机信任回调。补全只使用非交互凭据。

本地命令见[开发与验证](../development.md)。检查并发改动时运行 `make test-race`。改动 SSH、复制、转发或 sudo 后运行 `make e2e`，用真实 OpenSSH 覆盖 SFTP 发布扩展、GatewayPorts 和 sudo。报告缺少的验证条件。

[CI 工作流](../../.github/workflows/ci.yml)覆盖 Linux 和 macOS 的终端与守护进程分支，并交叉编译 Windows。修改这些分支时按目标平台验证。发布需要保持无 CGO，并通过[发布工作流](../../.github/workflows/release.yml)注入版本信息。
