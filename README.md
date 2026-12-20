# Gemini Desktop Cockpit

面向官方 **Google Gemini Windows 桌面客户端**（`%LOCALAPPDATA%\Google\Gemini\Gemini.exe`）的独立管理工具，采用 **Electron 桌面端（含系统托盘）+ 纯 Go 核心引擎（`CGO_ENABLED=0`）** 架构。

## 核心能力

- **多账号事务性热切换**：保存与切换 `%APPDATA%\Gemini`（自动跳过大体积缓存，保留 `Local State`、`Cookies`、`Device Bound Sessions`、`flags`、`settings.json`）及 `%LOCALAPPDATA%\Google\Gemini\Config`，带 `journal.json` 崩溃回滚保护，支持切换时保留统一全局快捷键（`Alt+G` / `Alt+Shift+G` 等）。
- **工具内账号管理与引导登录**：首次启动一键纳管现有登录态；点击「登录新账号」自动备份当前账号、拉起官方 `Gemini.exe` 原生登录窗并后台监听 `flags\active_account.json` 完成归档，避免第三方 WebView 触发安全拦截。
- **免系统代理 & 免 TUN（单进程透明分流）**：基于官方签名 `WinDivert64.sys` + 纯 Go `gVisor netstack`，**零修改官方 `Gemini.exe` 与 `app.asar`**。仅接管 `Gemini.exe`、`GeminiConnector.exe`、`GeminiAppLauncher.exe` 进程树，提取 TLS `ClientHello SNI` / HTTP `Host`（含 UDP 443 QUIC 回落与 UDP 53 FakeIP 兜底），经域名型 HTTP CONNECT / SOCKS5 转发给本地代理（如 Clash Verge `127.0.0.1:7890`）。支持按账号绑定不同出口端口。
- **MCP Server（双传输）**：内置 `stdio`（`gemini-cockpit-core.exe mcp`）与 Streamable HTTP（`http://127.0.0.1:19840/mcp`，Bearer Token 鉴权），暴露 `cockpit_status`、`list_accounts`、`switch_account`、`control_gemini`、`proxy_control`（严格脱敏，不返回 Cookie 或密钥）。
- **L1 局域网远程控台**：默认仅监听 `127.0.0.1`。在控制台开启后绑定 `0.0.0.0:<port>` 并强制 PIN / Bearer Token 鉴权，手机/平板/其他电脑可远程切号、启停客户端、开关代理或接入局域网 MCP。

## 目录结构

```text
gemini-cockpit/
├── core/        # Go 核心引擎（账号热切、WinDivert+gVisor、MCP、HTTP/SSE API、L1 局域网控台）
├── desktop/     # Electron + React + Vite + TypeScript 桌面壳与系统托盘
├── assets/      # WinDivert 2.2.2 官方包（含 SHA-256 校验）
├── bin/         # 编译产物 gemini-cockpit-core.exe 与 bin/windivert/
└── scripts/     # 一键拉取校验与构建脚本
```

## 构建与启动

```powershell
# 一键验证 WinDivert、跑 Go 单测、编译 Go 核心并构建桌面端
.\scripts\build.ps1

# 启动桌面端（关闭窗口自动缩到系统托盘）
cd desktop
npx electron .
```

> **提示**：开启 WinDivert 单进程透明分流需要一次 **管理员权限（UAC）**。普通模式下点击界面右上角或托盘菜单中的 **「UAC 提权开启代理」**，桌面端会自动安全重启核心并请求提权加载 `WinDivert64.sys`。

## MCP 接入示例

**stdio 模式（推荐写入 `mcp_config.json`）**

```json
{
  "mcpServers": {
    "gemini-cockpit": {
      "command": "C:\\path\\to\\gemini-cockpit\\bin\\gemini-cockpit-core.exe",
      "args": ["mcp"]
    }
  }
}
```

运行期间 `stdio` 会自动转发到本机守护进程的 `/mcp`（同步更新托盘与 UI 状态）；若未启动桌面端，则直接以无头模式本地运行。

## 注意事项

1. **快照备份限制**：导出的 `.zip` 快照包含由 Windows DPAPI（`os_crypt`）加密的会话文件，仅限在**同一台 Windows 用户的系统账户**下恢复使用。
2. **关于官方客户端完整性**：本工具绝不修改 `Gemini.exe` 或 `app.asar`。若你此前对官方客户端做过第三方补丁，建议先还原官方原版文件，再关闭系统代理与 TUN 测试纯 WinDivert 单进程分流效果。
