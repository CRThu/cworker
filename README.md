<div align="center">

# 🥕 cworker

**轻量级 Windows 任务编排与原生进程治理工具**

[![Platform](https://img.shields.io/badge/Platform-Windows%2010%20%2F%2011%20%2F%20Server-0078D6?logo=windows&logoColor=white)](#-快速开始)
[![Go](https://img.shields.io/badge/Go-1.21+-00ADD8?logo=go&logoColor=white)](https://golang.org)
[![Single Binary](https://img.shields.io/badge/Binary-~8MB%20Standalone-orange)](#-构建与开发)
[![License](https://img.shields.io/badge/License-Apache%202.0-blue.svg)](LICENSE)

<p align="center">
  <a href="#-核心特性">核心特性</a> •
  <a href="#-web-控制台">Web 控制台</a> •
  <a href="#-架构拓扑">架构拓扑</a> •
  <a href="#-快速安装">快速安装</a> •
  <a href="#-快速开始">快速开始</a> •
  <a href="#-命令行速查">CLI 速查</a> •
  <a href="#-节点账本与-tailscale-组网">网络与账本</a> •
  <a href="#-目录结构">目录结构</a> •
  <a href="#-构建与开发">构建指南</a> •
  <a href="#-ai-agent-集成">Agent 集成</a>
</p>

<p align="center">
  <img src="img/webui.png" alt="cworker Web Console" width="850" />
</p>

</div>

---

## 💡 设计背景

在日常开发、多机协作和 AI Agent 自动化调度中，常需要在多台 Windows 机器之间异步执行命令、跟踪日志与分发文件：
* **SSH / SCP**：在 Windows 上部署与配置 sshd 较为繁琐；会话中断或强制终止时极易残留孤儿后台子进程，且缺乏原生的任务状态查询与系统资源追踪；
* **tmux / pm2**：单机进程管理便捷，但缺乏原生跨机器统一调度与文件传输能力；
* **Docker / 容器化**：在 Windows 宿主下依赖 WSL2 / Hyper-V 虚拟机，内存开销大（GB 级），跨盘 I/O 损耗高，且难以直接直通宿主原生 GPU 驱动、物理盘符与硬件外设；
* **Slurm / K8s / Nomad**：体系过于庞大，配置繁琐，难以满足轻量级机器间毫秒级即发即收的调试诉求。

**cworker（主命令：`cw`）** 无需中心调度服务器与虚拟机运行时，收敛为一个约 7.8 MB 的 Windows 原生独立二进制文件（`cw.exe`），通过本地节点账本与直连通信，提供零沙盒损耗的多机任务与文件治理。

---

## ✨ 核心特性

- 🌐 **无中心直连拓扑**：无需集中式控制面。客户端基于本地账本（`~/.cworker/nodes.json`）与系统 DNS/mDNS 直连 Worker，原生适配 Tailscale 异地异构组网。
- 🔓 **原生物理环境（零沙盒损耗）**：运行于宿主物理操作系统，全盘路径透明直达，硬件 GPU、CUDA 与物理外设 100% 直通。
- 🛡️ **Win32 Job Object 内核进程治理**：子孙进程全归入 Windows 作业对象管辖，`cw kill` 由系统内核彻底连根查杀整棵进程树，杜绝孤儿后台进程泄漏。
- ⚡ **异步长程常驻与即时同步执行**：默认毫秒级异步派发任务；亦支持前台同步直出（`-w`，退出码严格对齐）与即时自毁清理（`-wc`），零垃圾残留。
- 🐚 **多 Shell 调度与参数零损耗**：默认 CMD 极速秒启（加装双引号安全闭合防护，彻底消除引号被吞缺陷）；原生支持 PowerShell 管道（`-s pwsh` / `-s powershell`，加装退出码守卫）；支持 `--` 隔离透传复杂参数。
- 🚀 **全域流式文件治理与切片**：跨机与本地全打通的 `cp`（流式 SHA-256 核验）、`diff`（变动条目排查）与 `cat`（常数内存行切片，超 1MB 自动截取末尾 100 行）。
- 🖥️ **内嵌可视化 Web 控制台**：单二进制内嵌 Svelte 5 SPA，`cw ui` 秒级启动本地面板（127.0.0.1），提供集群监控、流式日志终端与文件互传。
- 📦 **Windows 系统服务托管**：一键部署为 Windows 系统服务（`cw service install`），开机自启、无终端弹窗打扰，崩溃 1000ms 自动重启。

---

## 🖥️ Web 控制台

除了高效的 CLI 外，`cworker` 单文件原生内嵌了开箱即用的现代化 Web 控制台（基于 Svelte 5 + TypeScript 构建，零外部运行时依赖）：

```powershell
# 启动本地 Web 控制台（严格绑定 127.0.0.1，默认自动唤起浏览器打开 http://127.0.0.1:19001）
cw ui

# 亦可指定自定义端口或禁止自动唤起浏览器
cw ui --port 19001 --no-open
```

* 📊 **集群全景看板**：实时汇总在线节点数、全局可用内存与总算力负荷，配有节点级迷你历史折线图；
* ⚡ **任务生命周期调度**：直观查看全部活跃与历史任务，一键连根查杀进程树（基于 Win32 Job Object），排查执行状态与耗时；
* 📜 **流式日志终端**：基于 WebSocket 广播通道，毫秒级实时滚屏跟随日志输出；
* 📁 **多机文件管理**：支持跨节点与本地文件的拖拽上传、双向互传与目录浏览。

---

## 🏗️ 架构拓扑

```mermaid
flowchart TD
    subgraph Client["控制端 (开发者终端 / Agent)"]
        CLI["cw CLI (cw run / ps / cp / kill)"]
        Ledger["已知节点账本 (~/.cworker/nodes.json)"]
        CLI --- Ledger
    end

    subgraph Net["网络层 (物理局域网 / Tailscale / MagicDNS)"]
        DNS["动态 DNS 解析 (net.LookupHost)"]
    end

    subgraph NodeA["受控机 A (DESKTOP-4090)"]
        WorkerA["cw worker (Windows Service :19000)"]
        TokenA["Bearer Token 鉴权"]
        JobObjA["Win32 Job Object"]
        WorkerA --- TokenA --- JobObjA
    end

    subgraph NodeB["受控机 B (TEST-BOX)"]
        WorkerB["cw worker (Windows Service :19000)"]
        TokenB["Bearer Token 鉴权"]
        JobObjB["Win32 Job Object"]
        WorkerB --- TokenB --- JobObjB
    end

    CLI -. "1. 读取账本并解析目标 IP" .-> DNS -.-> WorkerA & WorkerB
    CLI == "2. 携带 Token 下发任务 (HTTP)" ==> WorkerA
    CLI == "3. 实时日志流 (WebSocket)" ==> WorkerA
    WorkerA == "4. 跨机流式直传 (cw cp A B)" ===> CLI ===> WorkerB
```

---

## 📥 快速安装

### 方式 1：PowerShell 一键在线安装（官方推荐）

在 PowerShell 中执行以下命令一键完成安装与环境变量配置：

```powershell
# 官方直连（推荐海外或已开启代理环境）
irm https://raw.githubusercontent.com/crthu/cworker/main/install.ps1 | iex

# CDN 加速（推荐国内网络直连环境，秒级拉取）
irm https://fastly.jsdelivr.net/gh/crthu/cworker@main/install.ps1 | iex
```

> 自动拉取最新 `cw.exe` 并部署至 `%USERPROFILE%\.cworker\bin`，配置用户 `PATH` 并即刻生效。后续可直接通过 `cw update` 自升级。

### 方式 2：手动下载 Releases 单文件自举（离线或手动部署）

1. 前往 [GitHub Releases](https://github.com/crthu/cworker/releases/latest) 下载独立单文件 `cw.exe`；
2. 放置于任意目录，以管理员身份运行一次：
   ```powershell
   .\cw.exe service install
   ```
   它会自动将自身部署至 `%USERPROFILE%\.cworker\bin`、配置用户 `PATH`、放行防火墙并注册为开机自启系统服务。

---

## ⚡ 快速开始

### 1. 受控机配置（只需执行一次，以管理员身份运行 PowerShell）

```powershell
# 1. 注册为 Windows 系统服务并启动 (开机自启、无黑窗口、崩溃自愈)
cw service install
cw service start

# 2. 查看本机名片与配对命令
cw show
```

### 2. 控制端日常调度

首次配对目标节点（支持计算机名或 IP）：

```powershell
# 添加节点至本地账本 (未显式指定端口时默认推导为 19000)
cw node add desktop-4090 --token "目标机_Token"

# 亦可直接跨网段或通过 Tailscale IP 配对:
# cw node add desktop-4090 100.93.237.16:19000 --token "目标机_Token"
```

配对完成后直接派发与治理任务：

```powershell
# 1. 探测已知节点健康状态与实时负载
cw node

# 2. 派发后台任务 (支持指定工作目录 --dir 与任务名 --name)
cw run -n desktop-4090 --dir "D:\projects\ml" "python train.py --epochs 100"

# 2.1 复杂参数透传 (通过 -- 隔离，完美保留带空格参数与内部双引号)
cw run -n desktop-4090 -wc -- git commit -m "fix: resolve memory leak"

# 2.2 调度复杂 PowerShell 管道 (--shell pwsh 原生支持)
cw run -n desktop-4090 -wc --shell pwsh "Get-Process | Select-Object -First 3"

# 3. 查看全集群任务状态与 CPU / 内存开销
cw ps

# 4. 实时跟随任务输出日志 (WebSocket)
cw logs job-58a90e40 -f

# 5. 终止任务 (内核级连根清理整棵进程树)
cw kill job-58a90e40

# 6. 启动本地可视化 Web 控制台 (可选，自动打开浏览器访问 http://127.0.0.1:19001)
cw ui
```

---

## 📖 命令行速查

### 0. 全局代理与网络控制（所有子命令通用）
| 参数 | 说明 |
| :--- | :--- |
| `--proxy <url>` | 显式指定 HTTP/HTTPS/SOCKS5 代理地址（例如 `--proxy http://127.0.0.1:7890` 或 `--proxy socks5://127.0.0.1:1080`） |
| `--no-proxy` | 显式禁用所有代理，强制纯物理直连（解决注册表死代理残留，推荐高吞吐内网传输或 `cw update` 强制直连使用） |
| *默认行为* | **集群节点通信默认强制纯物理直连（无代理）**，天然绝缘 Tailscale CGNAT（`100.*`）劫持、死代理残留与大文件传输缓冲；**公网自升级（`cw update`）默认遵循系统代理**（Windows 注册表优先 $\to$ 环境变量平滑回退 $\to$ 直连） |

### 1. 节点与账本管理
| 命令 | 说明 |
| :--- | :--- |
| `cw show [--refresh]` | 输出本机名片（计算机名、IP 列表、服务状态及配对命令）；`--refresh` 可轮换 Token |
| `cw node` / `cw node ls` | 并发探测所有已知节点在线状态及整机负载 |
| `cw node add <name> [target] [--token xxx]` | 登记新节点至本地账本（省略 `target` 时自动推导为 `<name>:19000`） |
| `cw node rm <name>` | 从已知节点账本中注销节点 |
| `cw worker [--port port]` | 前台启动节点服务（适用于临时调试排查） |
| `cw service install [--port port]` | 部署至 `~/.cworker/bin`、放行 TCP `<port>,19002` 防火墙（读 `mcp.json` 自定义端口）并注册系统服务（需管理员权限） |
| `cw service uninstall` | 卸载系统服务并复原防火墙与环境变量（需管理员权限） |
| `cw service start / stop / restart / status` | Windows 系统服务生命周期启停、重启与状态查询（需管理员权限） |
| `cw mcp enable --public-url <https://origin> [--bind host:port] [--restart]` | 开启内建远端 MCP 服务（默认监听 `127.0.0.1:19002`，写入 `~/.cworker/mcp.json`；非回环 `--bind` 会尝试同步防火墙端口，无管理员权限时打印 `netsh` 命令） |
| `cw mcp disable [--restart]` | 关闭远端 MCP 开关（保留已有客户端凭证） |
| `cw mcp status` | 查看当前节点 MCP 配置与开关状态 |
| `cw mcp serve [--bind host:port]` | 前台临时启动 MCP 服务（适合本地调试；服务已启用时打印端口冲突提示） |
| `cw mcp client add <label> --redirect-uri <url>` | 生成 OAuth 2.1 `client_id` / `client_secret`（默认要求至少一个 `--redirect-uri`，首次调试可显式传 `--allow-any-redirect-uri`；密钥仅本次明文输出，落盘 SHA-256 哈希，即时生效免重启） |
| `cw mcp client list` / `cw mcp client remove <label-or-id>` | 列出已登记 OAuth 客户端 / 移除客户端并立即吊销其全部 Token（即时生效免重启） |

### 2. 任务调度与进程控制
| 命令 | 说明 |
| :--- | :--- |
| `cw run [-n node] [-w] [-c] [-s shell] [--user[=<name>]] [--dir dir] [--name name] [--token xxx] [--] <cmd>` | 派发任务；默认异步 `SYSTEM`；`--user` 切至唯一活跃登录用户（UAC 管理员默认受限令牌，多用户用 `--user=<name>`，绝不回退 `SYSTEM`）；`-wc` 同步并清理；`-s` 指定外壳；`--` 保真透传参数 |
| `cw ps [-n node] [--all] [--limit <n>]` | 查询任务运行状态与资源占用；`RUNNING` 优先置顶，默认展示最近 20 条，`--all` 展开全部 |
| `cw clean [[<node>:]<job_id>] [--days <n> \| --all] [-n node] [-y]` | 清理已终态任务及其磁盘日志；支持单任务精准清理与批量清空；正在运行的任务严格受保护 |
| `cw kill [<node>:]<job_id> [-n node]` | 终止任务并销毁整棵进程树（Win32 Job Object 内核治理，支持 `node:job_id` 定向查杀） |
| `cw logs [<node>:]<job_id> [-f] [-n lines] [--head <n>] [-L <range>] [--all]` | 查看任务日志（默认 $\le$ 1MB 全量，超限截取末尾 100 行；支持 `-f` 跟随、行切片与全量输出） |
| `cw ui [--port <port>] [--no-open]` | 启动本地 Web 控制台（严格监听 127.0.0.1，单文件内嵌 Svelte 5 SPA，提供节点管理、任务运维与文件互传） |
| `cw update [-y] [--check] [--force] [--proxy <url>] [--no-proxy] [--mirror <url>]` | 从官方 GitHub Releases 拉包自升级；无锁热替换并重启服务；有运行中任务时严格拦截 |
| `cw version` / `cw -v` | 查看当前软件版本号、构建日期与 Go 运行环境 |

### 3. 跨机与本地文件治理
| 命令 | 行为与特性 |
| :--- | :--- |
| `cw cp [-r] [-j <n>] [<node>:]<src> [<node>:]<dest>` | 文件/目录传输（本地 $\leftrightarrow$ 远端、远端 $\leftrightarrow$ 远端、本地 $\leftrightarrow$ 本地）；单遍流式 SHA-256 校验；`-r` 递归，`-j` 并发数 |
| `cw diff [-r] [--limit <n>] [--all] [<node>:]<src> [<node>:]<dest>` | 跨机或本地文件/目录 SHA-256 比对；`-r` 递归比对，默认排除相同文件；退出码：`0` 一致，`1` 差异，`2` 异常 |
| `cw cat [<node>:]<path> [-n <lines>] [--head <n>] [-L <range>] [--all]` | 终端打印远端或本地文件内容（默认 $\le$ 1MB 全量，超限截取末尾 100 行；支持行切片与全量输出） |
| `cw ls [<node>:]<path>` | 结构化输出远端或本地目录结构、大小与修改时间 |
| `cw md [<node>:]<path>` | 远端或本地递归创建目录（等同 `mkdir -p`） |
| `cw rm [-r] [-y] [<node>:]<path>` | 删除远端或本地文件或目录；非空目录需 `-r`，脚本调用带 `-y` 跳过交互确认 |

---

## 🌐 节点账本与 Tailscale 组网

### 1. 账本存储 (`%USERPROFILE%\.cworker\nodes.json`)
```json
{
  "desktop-4090": {
    "name": "desktop-4090",
    "target": "desktop-4090:19000",
    "token": "d7a8f9c1e2b34a5d..."
  },
  "gpu-box": {
    "name": "gpu-box",
    "target": "gpu-box.tailnet-xyz.ts.net:19000",
    "token": "b2c3d4e5f6a1..."
  }
}
```

### 2. Tailscale 异地组网实战
cworker 基于标准系统 DNS 解析（`net.LookupHost`），无需公网 IP 或路由器端口转发即可通过 Tailscale 跨地域直连：
1. **在受控机获取名片**：运行 `cw show`，复制输出的 Tailscale 虚拟 IP 与 Token；
2. **在控制端配对**：
   ```powershell
   # 支持 Tailscale 100.x 虚拟 IP 或 MagicDNS 域名
   cw node add gpu-box 100.86.120.45:19000 --token "xxx"
   # 或
   cw node add gpu-box gpu-box.tailnet-xyz.ts.net:19000 --token "xxx"
   ```
3. **日常调用**：此后直接执行 `cw run -n gpu-box "<cmd>"`，系统自动按域名或 IP 建立隧道直连。

---

## 📁 目录结构

### 1. 代码工程目录
```text
cworker/
├── .github/workflows/    # CI/CD (Bun+Go 自动化测试与 Release 打包)
├── cmd/                  # Cobra CLI 命令定义 (run, ps, logs, cp, ui, service...)
├── pkg/
│   ├── client/           # HTTP/WS 客户端与 Known-Nodes 账本管理
│   ├── worker/           # Worker 后台服务引擎与 API 路由
│   ├── process/          # Win32 Job Object 孤儿治理与跨 Session 单例互斥锁
│   ├── logstream/        # WebSocket 广播式日志流分发
│   ├── pathutil/         # Windows 物理路径与 node:path 强类型智能归一化
│   ├── ui/               # 本地 Web 控制台 HTTP 服务与嵌入式产物 (dist/*)
│   ├── mcp/              # 内建远端 MCP Server (Streamable HTTP + OAuth 2.1 / PKCE S256)
│   └── protocol/         # 核心通信协议契约 (SSOT)
├── web/                  # 前端现代化 SPA 控制台工程 (Svelte 5 + TS + Vite + Bun)
├── .agents/skills/cworker/ # AI Agent 技能定义
├── test/                 # 集群全拓扑、高并发与故障注入原生集成测试套件
└── build.bat             # 一键自动构建前端 SPA、编译 Go 单二进制与测试脚本
```

### 2. 默认运行时存储目录 (`%USERPROFILE%\.cworker`)
```text
%USERPROFILE%\.cworker/
├── bin\
│   └── cw.exe            # 独立生产服务副本 (避免开发调试锁死占用)
├── nodes.json            # 已知节点账本 (名称、直连地址与 Token)
├── mcp.json              # 远端 MCP 开关、监听地址、public_url 与 OAuth 客户端哈希账本
├── mcp_tokens.json       # MCP 运行时已签发 OAuth Access/Refresh Token 哈希账本
├── token                 # 本机 Worker 安全 Token
├── daemon.log            # Windows 后台系统服务守护日志
└── jobs\
    └── job-<hex>\
        └── output.log    # 各任务的持久化运行日志 (按需拉取)
```

---

## 🛠️ 构建与开发

### 环境依赖
* **Go**：1.26+（与 `go.mod` 一致，后端与统一单二进制编译）
* **Bun**：1.0+（前端 SPA 现代化构建与 Vitest 驱动）

使用仓库内置构建脚本即可完成日常开发流：
```cmd
:: 1. 自动构建前端 (Bun) 并编译单二进制至 bin\cw.exe
build.bat

:: 2. 自动运行前端 Vitest 与后端 Go 全量单元测试
build.bat test

:: 3. 运行双节点无广播与进程治理端到端全链路实测
build.bat all
```

---

## 🤖 AI Agent 集成

仓库本地内置了供 AI Agent（如 Claude Code、OpenCode、Cursor、Codex、Antigravity 等）直接使用的技能定义与调用约束：

* 📘 **技能定义**：[`.agents/skills/cworker/SKILL.md`](.agents/skills/cworker/SKILL.md)
* 📜 **调用约束与避坑准则**：[AGENTS.md](AGENTS.md)（含任务异步轮询规范、`--` 参数隔离透传、`cw rm -r -y` 高危防交互死锁说明）

---

## 📄 开源许可证

本项目基于 [Apache License 2.0](LICENSE) 开源。
