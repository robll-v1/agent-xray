# Agent X-Ray

**本地 Coding Agent 会话的纯 Go 离线诊断工作台（Bubble Tea TUI + CLI + 零 JS 离线 HTML 导出）**
**A Pure-Go, Strictly Offline, Read-Only Diagnostic Studio for Local Coding Agent Sessions (Bubble Tea TUI + CLI + Zero-JS Offline HTML Export)**

---

## 概览 / Overview

**Agent X-Ray** 是一个**纯 Go（`CGO_ENABLED=0`）原生单二进制**诊断工具，直接读取本机硬盘上 5 款主流 Coding Agent 已落盘的真实会话日志，帮助你秒级定位上下文膨胀、压缩抖动（Compaction Thrashing）、Prompt Cache 断裂、大输出刺客、失忆重读与补丁螺旋等效率黑洞。

**Agent X-Ray** is a **pure-Go (`CGO_ENABLED=0`) native single-binary** diagnostic studio that reads local session logs from 5 coding agents straight from disk—helping you pinpoint context bloat, compaction thrashing, prompt-cache breaks, large tool outputs, post-compaction amnesia, and patch spirals in seconds.

### 核心特性 / Core Guarantees

- **极低内存原生 TUI / Low-Footprint Native TUI**：基于 `bubbletea` + `lipgloss` + `bubbles`，采用**两级全屏主从视图（`ViewIndex` 全屏会话索引 ↔ `ViewDetail` 100% 全宽四标签诊断工作室）**与两级索引（轻量头/SQLite 发现 + 容量 16 的按需解析 LRU 缓存 + 0ms 索引浏览，内存仅保留 ≤512 字符预览），常驻内存稳定在 **~20–30 MB RAM**，无需 Electron、浏览器常驻进程或后台 Web 服务。
- **100% 离线、零网络、零在线轮询 / 100% Offline, Zero Network, Zero Online Polling**：不依赖任何云端 API 或登录态，`cmd/agent-xray` 依赖树中 **0 个 `net/http` 网络客户端依赖**，飞行模式下 100% 完整运行，绝不触发平台风控。
- **严格只读 / Strictly Read-Only**：所有日志文件以 `O_RDONLY` 打开，所有 SQLite 数据库以 `mode=ro&_pragma=query_only(1)`（在只读或活跃 WAL 场景下自动使用 `immutable=1`，杜绝新建或修改 `-wal`/`-shm` 文件）打开，**绝不向任何 Agent 目录写入一个字节**。
- **纯本地实时追踪 / Local Read-Only Live Watch**：内置 `fsnotify`（macOS `kqueue`）+ `500 ms` `os.Stat` 兜底尾读，支持 JSONL 半行缓冲（等待 `\n`）、`250 ms` 去抖、截断/轮转重置与 `15 s` 无写入自动切回 `IDLE`，实时刷新不丢失当前 Tab、焦点或搜索条件。
- **pprof 热点剖析 + 一键交接简报 / `pprof` Hotspots & Handoff Brief**：内置独占（`flat`）与含子（`cum`）耗时/输出体积热点剖析（支持 `top --folded` 输出 Brendan Gregg 火焰图折叠栈），以及一键生成默认脱敏 Markdown 交接/排障简报（TUI 按 `x` 或 CLI `handoff --copy` 直达剪贴板）。
- **按需零 JS 离线 HTML 快照 / On-Demand Zero-JS Offline HTML Export**：一键生成单文件暗色 Linear 风格报告，包含会话故事与高频触达文件、纯 Go 矢量 SVG 上下文心电图、双列 `pprof` 耗时与输出体积热点表、压缩/断裂台账与规则覆盖矩阵，附强 CSP 策略（`default-src 'none'; style-src 'unsafe-inline'`）与默认密钥脱敏。
- **认识论诚实 / Epistemic Honesty**：严格区分 `nil`（未观测/未上报，显示 `—`）与 `0`（实测为零），缺失维度显式标注 `CoverageGap`、`≥` 下界与 `(reported/observed)` 覆盖率，绝不伪造 `0%` 缓存命中率或把跳过检测的规则谎报为“0 问题”。

---

## 支持的 5 个本地 Agent / Supported Local Coding Agents

| Agent (`--agent` / TUI 简码) | 默认只读发现路径 / Default Read-Only Discovery Paths | 读取的关联文件 / Sidecars & Metadata | Token 计费口径与认识论说明 / Accounting & Epistemic Notes |
| --- | --- | --- | --- |
| **Astra CLI** (`astra` / `AST`) | `~/.astra/sessions`（扫描 `v1/users/*/sessions/*.jsonl` 等主日志） | `step_events.jsonl`、`conversation_log.jsonl`、`workspace.yaml`、可选 `explain_analyze/*.json` | 互斥车道（`tokens_in` / `cache_read` / `cache_creation` / `output`）。缺失 `tokens_in` 或 `cache_creation`（如部分 Kimi 运行）保持 `nil`（`provider_partial`）并由心电图回退为 `runtime_estimated`，绝不补 `0`；无 `explain_analyze` 时标 `per_round_split_unreported`。 |
| **Codex CLI** (`codex` / `CDX`) | `~/.codex`（`sessions/**/*.jsonl[.zst]`、`archived_sessions/**/*.jsonl[.zst]`） | 只读 `~/.codex/state_5.sqlite`（秒级建索引与 `thread_spawn` 父子树，损坏/缺失时无缝回退扫描）；纯 Go `zstd` 流式解压 `.jsonl.zst` | **包含式 → 互斥式换算**：`fresh = input_tokens - cached_input_tokens`，`visible_out = output_tokens - reasoning_output_tokens`；若 `cached > input` 置 `nil` 并标 `conflicted`。同时兼容 JSONL `snake_case` 与 SQLite `camelCase`；支持原生 `compacted`/`ContextCompaction` + 隐式兜底。 |
| **Antigravity** (`antigravity` / `AGY`) | `~/.gemini/antigravity`（`brain/*/.system_generated/logs/transcript_full.jsonl`，回退 `transcript.jsonl`） | 只读 `~/.gemini/antigravity/conversation_summaries.db`（标题、工作区 URI、父子代理树） | **互斥式口径**（与 Codex 相反）：`fresh = input_tokens`，上下文占用 = `input_tokens + cache_read_tokens`。`cache_creation` 与 `reasoning_tokens` 未上报（标 `cache_write_lane_unreported` 等）；时间戳 1s 精度（`coarse_timestamps_1s`）；工具按位置配对（`tool_call_id_unpaired_positional`）；支持原生 `CHECKPOINT`；若回退精简版 `transcript.jsonl` 含截断字段则标 `tool_output_truncated_in_source`。 |
| **Claude Code** (`claude_code` / `CLD`) | `~/.claude/projects`（`<encoded-cwd>/<uuid>.jsonl` 及 `<uuid>/subagents/agent-*.jsonl`） | 可选 `sessions-index.json`（会话标题） | 互斥 4 车道（`input_tokens`、`cache_read_input_tokens`、`cache_creation_input_tokens`、`output_tokens`）。按 `message.id` 去重流式 `assistant` 帧取最终 usage；优雅处理 `<synthetic>` / `isApiErrorMessage` 报错帧；支持原生 `compact_boundary` / `summary`。 |
| **Kiro CLI** (`kiro` / `KIR`) | `~/.kiro/sessions`（**双格式共存**：Format A `cli/<uuid>.{json,jsonl}`；Format B `<ws-hash>/sess_<uuid>/{session.json,messages.jsonl}`） | Format B 额外提取 `parentSessionId` 与 `pending_interaction`↔`interaction_resolved` 审批等待 span | 拦截 Format A 中全 `0` 的假 Token 计数器（当 `context_usage_percentage`/credit 非零时输出 `nil` + `token_usage_unreported`，绝不显示 `0` 或 `0%`）；心电图按 `contextUsage % × context_window_tokens` 绘制虚线 `runtime_estimated`；压缩仅可隐式推断（`compaction_events_implicit_only`）；Format A 缺单工具耗时（`tool_duration_unmeasured`）。 |

> **提示 / Tip**：`--agent` 与 `--dir <kind=path>` 同时支持规范名及简码别名：`astra`/`ast`、`codex`/`cdx`、`antigravity`/`agy`、`claude_code`/`claude`/`cld`、`kiro`/`kir`。

---

## 构建与快速开始 / Build & Quick Start

需要 **Go 1.27+**（纯 Go，无需 CGO/C 编译器）。路径包含空格时请始终加双引号。
Requires **Go 1.27+** (pure Go, no CGO/C toolchain required). Always double-quote paths containing spaces.

### 1. 构建二进制 / Build the Binary

```bash
cd "/path/to/agent-xray"
make build
# 产出纯 Go 单二进制 / Produces pure-Go single binary: ./bin/agent-xray
```

其他常用 `Makefile` 目标 / Other `Makefile` targets：
- `make vet` — 运行 `CGO_ENABLED=0 go vet ./...`
- `make test` — 运行 `go test -race -count=1 ./...`
- `make smoke` — 构建并运行 `./bin/agent-xray smoke`（本机 5 Agent 只读自检）
- `make clean` — 清理 `bin` 与临时文件

### 2. 启动交互式 TUI / Launch the Interactive TUI

```bash
cd "/path/to/agent-xray"

# 默认启动 TUI（默认中文界面），自动发现本机 5 个 Agent 的会话
# Launch TUI (default Chinese UI; pass --lang en for English) with automatic read-only discovery
./bin/agent-xray
./bin/agent-xray --lang en

# 显式使用 tui 子命令，按 Agent 预过滤或覆盖发现目录（--dir 可重复传入）
# Explicit tui subcommand with initial agent filter or custom roots (--dir is repeatable)
./bin/agent-xray tui --agent codex --lang zh
./bin/agent-xray --dir codex=/path/to/codex-root --dir astra=/path/to/astra-sessions
```

### 3. CLI 子命令 / CLI Subcommands

所有子命令的标志位均支持放在位置参数之前或之后。
All subcommands accept flags both before and after positional arguments.

```bash
cd "/path/to/agent-xray"

# 1) inspect：按会话 ID（支持精确或唯一前缀）或本地日志路径输出终端诊断摘要（默认中文，可 --lang en） / 严格 RFC-8259 JSON
#    Inspect a single session by ID (exact or unique prefix) or direct file path
./bin/agent-xray inspect <id|path>
./bin/agent-xray inspect <id|path> --lang en
./bin/agent-xray inspect <id|path> --json --mask-home

# 2) top：pprof 风格性能与输出体积热点剖析（支持 time / bytes、火焰图折叠栈 --folded 与严格 JSON）
#    pprof-style hotspot profiling by exclusive/inclusive Time or Output Bloat Bytes (plus Brendan Gregg --folded stacks)
./bin/agent-xray top <id|path>
./bin/agent-xray top <id|path> --metric bytes --limit 20 --mask-home
./bin/agent-xray top <id|path> --folded > /tmp/session.folded
./bin/agent-xray top <id|path> --json --mask-home

# 3) handoff：生成简洁的默认脱敏 Markdown 会话交接 / 排障简报（可 --copy 直接复制到剪贴板）
#    Generate a concise, secret-redacted Markdown handoff/triage brief (optional --copy to clipboard)
./bin/agent-xray handoff <id|path> --mask-home
./bin/agent-xray handoff <id|path> --copy --lang en --mask-home

# 4) diff：横向对比两个会话（支持跨 Agent），可选 progress（默认）或 round 对齐模式
#    Compare two sessions (even across different agents), aligned by progress (default) or round
./bin/agent-xray diff <idA> <idB>
./bin/agent-xray diff <idA> <idB> --align round --lang en --json

# 5) export：导出单文件、零 JS、强 CSP、默认脱敏与中文标签的暗色离线 HTML 快照（-o 与 --out 等价）
#    Export a standalone zero-JS dark offline HTML report (-o / --out required; default Chinese, --lang en for English)
./bin/agent-xray export <id|path> -o /tmp/agent-xray-report.html --mask-home
./bin/agent-xray export <id|path> -o /tmp/agent-xray-report-en.html --lang en --mask-home

# 6) smoke：本机 5 个 Agent 语料只读冒烟体检（默认每个 Agent 解析最新 5 份，--limit 0 解析全部）
#    Read-only smoke check across all 5 local agents (default 5 newest per agent; 0 = all)
./bin/agent-xray smoke
./bin/agent-xray smoke --limit 5 --json

# 版本与帮助 / Version & help
./bin/agent-xray --version
./bin/agent-xray --help
```

### 完整命令行标志对照 / Complete CLI Flags Reference

| 标志 / Flag | 适用子命令 / Subcommands | 说明 / Description |
| --- | --- | --- |
| `--agent <kind>` | `tui`（默认） | 初始 Agent 筛选：`astra \| codex \| antigravity \| claude_code \| kiro` |
| `--lang <zh\|en>` | `tui`（默认）, `inspect`, `top`, `handoff`, `diff`, `export` | 界面与输出语言：`zh`（默认中文）或 `en`（英文；TUI 内亦可按 `y` / `F2` 即时切换） |
| `--dir <kind=path>` | 全部 / All | 覆盖指定 Agent 的本地发现根目录（可重复指定；也可直接传纯目录作为隔离 `$HOME` 根目录） |
| `--no-redact` | 全部 / All | 关闭默认密钥脱敏（**默认开启脱敏** / redaction is **ON** by default） |
| `--mask-home` | `inspect`, `top`, `handoff`, `export` | 将输出中的 `$HOME`、`/Users/<user>`、`/home/<user>` 路径前缀替换为 `~` |
| `--metric <mode>` | `top` | 热点聚合维度：`time`（默认，独占/含子耗时）或 `bytes`（工具输出体积膨胀） |
| `--folded` | `top` | 输出 Brendan Gregg 折叠栈格式（可直接喂给 `flamegraph.pl` / `speedscope`） |
| `--copy` | `handoff` | 同时将生成的 Markdown 交接简报复制到系统剪贴板（macOS `pbcopy`，Linux 回退 `wl-copy` / `xclip`） |
| `--align <mode>` | `diff` | 心电图对齐方式：`progress`（默认，按进度百分比对齐）或 `round`（按轮次对齐） |
| `--limit <N>` | `top`, `smoke` | `top` 最大展示帧数（默认 `20`）；`smoke` 每个 Agent 最多解析的最新会话数（默认 `5`；`0` 表示解析全部） |
| `--json` | `inspect`, `top`, `diff`, `smoke` | 输出严格 RFC-8259 JSON（内含非有限浮点数 `NaN`/`Inf` 拦截） |
| `-o, --out <out.html>` | `export` | 必填，离线 HTML 报告输出路径 |
| `-h, --help` / `-v, --version` | 全局 / Global | 显示帮助或版本信息 |

---

## 两级主从 TUI 与 4 大诊断视图 / 2-Level Master-Detail TUI & Four Views

TUI **默认采用中文界面**（按 `y` / `F2` 可即时切换中文 ↔ English，亦可用 `--lang en` 启动英文界面），采用极简无边框 `k9s × btop × Linear` 风格（90% 单色 Zinc + 3 组克制语义墨色，继承原生终端背景，**0 边框牢笼 `┌┐└┘`、0 表情符号、0 `◌` 空心圆刷屏**）：

- **Level 1 — 全屏会话索引（`ViewIndex`，启动默认视图）**
  - 顶部单行展示宏观统计（`今日 N · 近7天 M · 精选 X/Y · 脱敏`），零额外磁盘 I/O。
  - 100% 终端全宽展示完整任务标题与仓库前缀、模型、规模（体积 + 轮次）与已评估健康状态，底部 2 行实时预览路径、完整时间与模型元信息；`j`/`k` 浏览为纯内存 0ms 零延迟，绝不触发后台解析风暴。
  - 按 `Enter` 或鼠标左键点击任意会话（或直接按 `1`–`4`）即刻进入 100% 全宽诊断工作室；按 `Esc` / `Backspace` 平滑返回并完整保留光标、搜索词与滚动位置。
- **Level 2 — 100% 全宽四视图诊断工作室（`ViewDetail`）**
  - 顶部严格保持 2 行清爽结构：第 1 行为可点击 `← 会话` 返回入口 + 4 个视图页签（`1 概览` / `2 时间轴` / `3 热点` / `4 对比`）+ 右侧轻量状态文字（`[A]`、`脱敏`/`未脱敏`、`实时 ●`/`待机`/`快照`、`缺口 N`）；第 2 行为单行认识论 KPI 概览条（`耗时/活跃 · 输入 · 输出 · 缓存 · 峰值 · 压缩 · 健康 · 模型/轮次`）。宽屏（`≥ 140` 列）按 `[` 可按需开关左侧快速切换栏。

1. **Tab 1 — `1 概览` / `1 Overview`（3 行会话故事 + 盲文心电图）**
   - 顶部 **3 行可读会话故事**：第 1 行完整任务标题 + 一句话诊断结论；第 2 行纤细 `━` 活跃耗时占比条（无耗时遥测时诚实展示计数与 `耗时未测`）；第 3 行高频触达文件（`改:` / `读:`，无文件工具时自动隐藏）。
   - 主体采用 **2×4 亚像素 Unicode Braille（盲文）心电图曲线**（`U+2800..U+28FF`，无粗糙块状字符），自动全会话平滑重采样（189–279+ 轮完整呈现，0 右边界裁切），用柔和墨色区分高缓存、新鲜输入与估算占用，并精准标针 `↓` 压缩与 `×` 缓存断裂事件；按 `s` 切换 `自适应` ↔ `窗口上限` Y 轴，按 `h`/`l` 逐轮步进，下方附压缩与缓存断裂台账表。
2. **Tab 2 — `2 时间轴` / `2 Timeline`（140 列全宽活跃时间瀑布与执行树）**
   - 享有 100% 全屏宽度展示完整命令与目标文件路径，按 `clockDomainId` 与父子顺序绘制极简 `━━` 耗时条与空心 `░` 等待条：默认采用 **活跃时间比例（自动折叠 >60s 跨夜/长时闲置间隔并插入 `· 闲置 … ·` 分隔行）**，按 `z` 循环切换 `活跃时间 → 当前Turn（聚焦缩放） → 全局时间`；无耗时 span 渲染为 `◆` 标记，不跨时钟域伪造并行度。
   - 按 `t` 一键切换为可折叠的 **执行树（Execution Tree）**，并用 `h`/`l` 折叠或展开节点。
3. **Tab 3 — `3 热点` / `3 Hotspots`（`pprof` 热点排行 + 体检发现 + 规则覆盖矩阵）**
   - 统一虚拟缓冲全区顺滑滚动，顶部首屏呈现 **`pprof` 风格热点排行**（独占 `flat`、占比、累计 `sum%`、含子 `cum`、次数与比例条），按 `m` 即时切换 **按耗时 (`Time`) ↔ 按输出体积 (`Bytes`)**；选中任意热点或诊断发现按 `Enter`（或鼠标再次点击）**直接跳转至 `2 时间轴` 对应证据 span 并展开详情抽屉**。
   - 中段按严重度（`×` → `!` → `·`）列出确定性诊断发现并保留规范 `(RuleID)`；底部透明呈现 **规则覆盖矩阵**（`✓` 已执行、`!` 部分、`×` 已跳过及缺失缺口码，绝不将跳过规则谎报为 0 发现）。
4. **Tab 4 — `4 对比` / `4 Diff`（全宽会话横向对比 + 双盲文迷你曲线）**
   - 在索引页或详情页按 `c` 固定基线 `[A]`，高亮目标会话 `[B]` 再按 `c` 立即进入全宽对比（按 `C` 强制重设基线 `[A]`）。
   - 每行 KPI 差值均附 `精确 (exact)` / `下界 (lower_bound)` / `不可比 (incomparable_gap)` 可比性标签，内嵌**双行高清盲文心电图对比曲线**（按 `t` 切换 `按进度` / `按轮次` 对齐），并列出工具分布变化与文件触达重叠表。
5. **按需细节抽屉 — `详情` / `Inspector`（按 `Enter` / `i` 展开）与 `x` 交接简报**
   - 展示选中轮次或 span 的精确计时、5 车道 Token 分道计量与脱敏后的工具入参/输出预览，附精确 `filePath:lineStart` 溯源；支持 `n`/`p` 无缝步进与 `L` 按需读取 64 KiB 原始日志窗口。
   - 在任意 `ViewDetail` 视图按 **`x`** 一键生成并复制脱敏 Markdown 交接/排障简报到系统剪贴板（等同于 `agent-xray handoff --copy`）。

---

## 快捷键与鼠标交互速查 / Keyboard Shortcuts & Mouse Controls

以下快捷键与 `internal/tui/app.go` 实际键位绑定 100% 一致：

| 按键 / 交互 / Key or Mouse | 作用 / Action |
| --- | --- |
| `Enter` | 索引页进入 100% 全宽诊断工作室；详情页打开详情抽屉（`3 热点` 页 `Enter` 直接跳到 `2 时间轴` 对应证据 span 并打开详情）/ Open session from Index; open Inspector in Detail (jumps to Timeline + Inspector from Hotspots/Findings) |
| `Esc` / `Backspace` | 逐层返回（帮助弹窗 → 详情抽屉 → 返回 `ViewIndex` 会话索引并保留光标/搜索/滚动；索引页内清除搜索/提示）/ Layered back-out (`Help → Inspector → ViewIndex preserving cursor & search`) |
| `j` / `k` 或 `↓` / `↑` | 上下移动光标或滚动当前焦点面板（索引页 0ms 零延迟浏览；热点页统一全区滚动）/ Move selection or scroll active panel (0ms Index browsing) |
| `Space` / `PgDn` / `Ctrl+D`, `b` / `PgUp` / `Ctrl+U` | 向下 / 向上半页快速滚动 / Half-page down / up fast scroll |
| `g` / `G` | 快速跳转到顶部 / 底部（`3 热点` 页 `G` 直达规则覆盖矩阵）/ Jump to top / bottom across all scrollable panes |
| `h` / `l` 或 `←` / `→` | `1 概览` 逐轮步进盲文心电图；`2 时间轴` 执行树折叠/展开节点；或左右切换面板焦点 / Step Braille ECG rounds, fold/expand Tree nodes, or switch pane |
| `1` / `2` / `3` / `4` | 切换 4 大诊断视图（`1 概览` / `2 时间轴` / `3 热点` / `4 对比`；在 `ViewIndex` 按 `1`–`4` 直接打开高亮会话到对应视图）/ Switch between the 4 Detail tabs (or open highlighted session directly from Index) |
| `[` | 详情页宽屏（`≥ 140` 列）按需折叠/展开左侧快速切换栏；详情抽屉聚焦时 `[` / `]` 切换上一 / 下一项 / Toggle optional quick-switcher rail (`>=140` cols), or step prev/next item in Inspector |
| `/` | 开启实时模糊搜索（`Enter` 确认，`Esc` 清除）/ Fuzzy search sessions (`Enter` confirm, `Esc` clear) |
| `f` | 循环切换会话信号筛选（`精选 Smart → 全部 All → 长/重 Heavy`；会话数 `> 50` 时 `精选` 自动隐藏巡检/子代理噪声）/ Cycle session noise filter (`Smart → All → Heavy`) |
| `a` | 循环切换 Agent 筛选（`全部 → cdx → ast → agy → kir → cld`）/ Cycle agent filter |
| `R` | 重新扫描本机所有 Agent 日志目录 / Rescan local agent log directories |
| `i` | 打开或关闭详情抽屉 / Toggle Inspector |
| `n` / `p`（或抽屉聚焦时 `]` / `[`） | 保持详情抽屉打开，无缝步进下一 / 上一轮次或执行区间 / Seamlessly step next / previous round or span without closing Inspector |
| `L` | 在详情抽屉中按需懒加载 64 KiB 原始日志窗口（再次按 `L` 切换 `tool_call`/`tool_result`）/ Lazily load 64 KiB raw source window |
| `s` | `1 概览` 切换盲文心电图 Y 轴缩放（`自适应` ↔ `窗口上限`）/ Toggle Braille ECG Y-axis scale (`Adaptive` ↔ `Window limit`, Tab 1) |
| `z` | `2 时间轴` 循环切换时间轴比例（`活跃时间（折叠 >60s 闲置） → 当前Turn（聚焦缩放） → 全局时间`）/ Cycle Timeline scale (`Active → Current Turn → Global`, Tab 2) |
| `m` | `3 热点` 切换 `pprof` 热点维度（`按耗时 (Time)` ↔ `按输出体积 (Bytes)`）/ Toggle `pprof` Hotspots metric (`Time` ↔ `Bytes`, Tab 3) |
| `t` | `2 时间轴` 切换 `时间轴` ↔ `执行树`；`4 对比` 切换对比对齐 `按进度` ↔ `按轮次` / Toggle Timeline↔Tree (Tab 2) or Diff alignment (Tab 4) |
| `x` | 生成并复制默认脱敏的 Markdown 交接/排障简报到剪贴板 / Copy redacted Markdown Handoff brief to clipboard |
| `w` | 开关纯本地只读实时跟踪（`kqueue` + `500 ms` `stat` 兜底）/ Toggle local read-only Live Watch |
| `c` / `C` | `c` 固定基线 `[A]`、选中目标 `[B]` 后二次按 `c` 立即进入全宽对比；`C` 强制重设基线 `[A]` / Pin `[A]` & compare; `C` force re-pins `[A]` |
| `r` | 切换密钥脱敏开关（默认 **开启**）并立即刷新当前视图与原文窗口 / Toggle secret redaction (default **ON**) |
| `e` | 将当前会话一键导出为零 JS 暗色离线 HTML 快照（保存至 `$TMPDIR/agent-xray-<id>-<timestamp>.html`）/ Export zero-JS dark offline HTML snapshot to `$TMPDIR` |
| `y` / `F2` | 即时切换界面语言（默认中文 `zh` ↔ 英文 `en`）/ Instantly toggle UI language (Chinese `zh` ↔ English `en`) |
| `Tab` / `Shift+Tab` | 在详情页内顺 / 逆序循环切换可见面板焦点 / Cycle visible pane focus in Detail |
| `?` | 打开 / 关闭快捷键帮助弹窗 / Toggle keyboard shortcuts help overlay |
| `q` / `Ctrl+C` | 停止实时跟踪并干净退出 / Stop Live Watch and quit cleanly |
| **鼠标滚轮（悬停感知）** | 滚轮直接滚动鼠标指针悬停所在的面板，每格 3 项/行，无需先切焦点 / Hover-aware wheel scrolls whichever pane the cursor is over (3 items/lines per tick) |
| **鼠标左键点击** | 索引页点击行直接进入全宽诊断；详情页点击 `← 会话` 返回索引、点击顶部页签切换视图、点击条目选中（再次点击已选中项打开详情抽屉）/ Click Index rows, `← Sessions`, top tabs, or items (second click opens Inspector) |

---

## 8 条内置确定性诊断规则 / 8 Built-In Deterministic Diagnostic Rules

所有规则均为纯确定性规则（无 LLM 调用）；当日志缺少某条规则的必要信号时，**Rule Coverage Matrix** 会将该规则标记为 `skipped_coverage_gap` 或 `partial_coverage`，绝不静默伪造“0 问题”。

| # | Rule ID | 诊断目标 / What It Catches | 核心阈值与机制 / Deterministic Thresholds & Logic |
| --- | --- | --- | --- |
| 1 | `compaction_thrashing` | **热压缩与压缩抖动（专抓 `#1790` 类问题）**<br/>Compaction Thrashing | 融合原生压缩标记与隐式悬崖检测（`prev ≥ 20k`、`drop ≥ 15k`、`dropRatio ≥ 30%`）。`warning`：6 轮内 ≥2 次或 15 轮内 ≥3 次；`critical`：3 轮内 ≥2 次、10 轮内 ≥3 次、或浅压缩（释放 `<15%` 或压后仍 `≥85%` 窗口）后 5 轮内再次压缩。自动归责 2 轮内回填 `≥70%` 释放量的元凶工具。 |
| 2 | `cache_break_cascade` | **Prompt Cache 断裂级联**<br/>Prompt Cache Break Cascade | 触发：`prev cache_read ≥ 10k`、`drop ≥ 8k`、`dropRatio ≥ 40%`，且通过上下文占用/未缓存替代量守卫（排除自然 prompt 变短误报）。确定性归因优先级：`compaction > model_switch > session_restart > idle_ttl_gap (≥300s) > tool_or_prompt_mutation_unverified`。非压缩断裂分级：`info`（单次降 `≥15k`）、`warning`（`≥2` 次或累计替代 `≥50k`）、`critical`（`≥3` 次或 6 轮内 2 次且累计替代 `≥100k`）。 |
| 3 | `large_tool_output_assassin` | **Top-10 大输出刺客**<br/>Large Tool Output Assassin | 按 `outputBytes` 排 Top-10：`warning`（单次 `≥32 KiB`，或 Top-3 占 `≥40%` 且总工具输出 `≥64 KiB`）；`critical`（单次 `≥128 KiB` / `131,072 B`，或 `≥24 KiB` 落在压缩前 ≤2 轮内）。 |
| 4 | `duplicate_file_read` | **无修改重复读文件**<br/>Duplicate Unmodified File Read | 追踪同文件未发生修改/压缩时的行范围覆盖重读：`warning`（同段 `≥3` 次且冗余 `≥16 KiB`、或 `≥2` 次且双次均 `≥16 KiB`、或无字节数时 `≥3` 次）；`critical`（同段 `≥5` 次或冗余字节 `≥128 KiB`）。 |
| 5 | `post_compaction_amnesia_reread` | **压缩后失忆重读**<br/>Post-Compaction Amnesia Re-Read | 识别压缩前已读且未修改的文件在压缩后 **≤5 轮**内被再次读取：`warning`（`≥2` 个文件）；`critical`（`≥4` 个文件或同一文件经历 `≥2` 次压缩-失忆循环）。 |
| 6 | `repeated_identical_command` | **盲目重复相同命令**<br/>Repeated Identical Command | 识别无中间编辑的重复 shell 调用：`warning`（8 轮内 `≥3` 次，或压缩后 ≤3 轮重跑只读诊断命令）；`critical`（连续 `≥3` 次失败且 `outputHash` 相同，或无编辑重复 `≥5` 次）。 |
| 7 | `patch_spiral` | **补丁螺旋（未验证连续改代码）**<br/>Patch Spiral | 统计自上次绿灯验证命令（`go test`/`pytest`/`vitest`/`cargo test`/`npm test`/`make test`/`tsc`/`eslint` 等）后单文件连续修改次数与“改-挂”循环：`warning`（单文件 `≥4` 次修改、`≥3` 次改-挂循环，或全会话 `≤2` 文件累计 `≥8` 次修改且 0 绿灯）；`critical`（单文件 `≥6` 次修改或 `≥4` 次改-挂循环）。 |
| 8 | `retry_storm` | **重试与连续失败风暴**<br/>Retry / Error Storm | 追踪轮次重试连击、Provider 重试/错误事件及连续失败工具调用：`warning`（连续 `≥2` 重试轮、`≥3` Provider 重试、`≥4` 连续失败工具，或高失败占比）；`critical`（连续 `≥4` 重试轮、`≥6` Provider 重试、`≥6` 连续失败工具，或严重失败占比）。 |

---

## 隐私脱敏与离线安全保证 / Privacy, Redaction & Offline Guarantees

- **默认开启脱敏 / Redaction ON by Default**：TUI 预览、按需 64 KiB 原文窗口、`inspect`、`top`、`handoff`、`diff`、`smoke` 与 `export` 默认全部经过 `internal/redact` 确定性脱敏（仅在显式传入 `--no-redact` 或 TUI 按 `r` 时关闭）。
- **边界安全截断 / Boundary-Safe Previews**：所有 512 字符预览均为**先脱敏、再截断**，避免跨截断边界的密钥或 PEM 私钥泄露半截明文。
- **默认遮蔽的敏感凭据类型 / Secret Patterns Masked by Default**：
  - PEM 私钥块（含截断未闭合块）→ `[REDACTED:pem_private_key]`
  - HTTP / JSON `Authorization` / `Proxy-Authorization` → `[REDACTED:auth_header]`；`Cookie` / `Set-Cookie` → `[REDACTED:cookie_header]`
  - 独立 `Bearer` 令牌 → `[REDACTED:bearer_token]`；JWT → `[REDACTED:jwt]`
  - 常见云与模型 API Key：Anthropic (`sk-ant-*`)、OpenAI (`sk-*`)、GitHub (`gh[pousr]_*` / `github_pat_*`)、AWS (`AKIA*` / `ASIA*`)、Google (`AIza*`)
  - URL 内嵌凭据 `scheme://user:pass@` → `[REDACTED:url_credentials]`
  - 敏感键值赋值（`API_KEY`、`SECRET`、`ACCESS_TOKEN`、`AUTH_TOKEN`、`REFRESH_TOKEN`、`PRIVATE_KEY`、`CLIENT_SECRET`、`SIGNING_KEY`、`PASSWORD`、`PASSWD`、`CREDENTIAL`、`TOKEN`）→ `[REDACTED:secret_kv]`
  - 可选宿主路径脱敏（`--mask-home`）：将 `$HOME`、`/Users/<user>`、`/home/<user>` 替换为 `~`（保留 `/Users/Shared`）。
- **离线 HTML 零外联防护 / Zero-JS Offline HTML Sandbox**：导出的 `.html` 报告内置 `<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'">`，不含任何 `<script>` 标签、外链字体或远程资源，所有文本严格 HTML 转义，且仅在浏览器本地静态渲染。
- **路径穿越防线 / Allowed-Root Containment**：按需原文读取器 `sourceutil.ReadSourceWindow` 强制校验目标路径位于已注册只读发现根目录下且以 `O_RDONLY` 打开。

---

## 项目结构 / Repository Layout

```text
cmd/agent-xray/          单二进制 CLI 与 TUI 入口 (tui / inspect / top / handoff / diff / export / smoke)
internal/ir/             冻结统一追踪 IR v1（互斥 5 车道、CoverageGap、ClockDomain、SourceByteRef）
internal/tokens/         口径归一化、冲突拦截、缓存命中率与分域并行度计算
internal/redact/         确定性密钥与家目录脱敏器
internal/diagnostics/    8 条确定性诊断规则、压缩/缓存断裂检测与规则覆盖矩阵
internal/hotspot/        pprof 风格独占/含子耗时与输出体积热点剖析 + Brendan Gregg 折叠栈
internal/handoff/        默认脱敏的 Markdown 会话交接与排障简报生成器
internal/diff/           跨会话 / 跨 Agent 对比引擎
internal/export/         零 JS 暗色 Linear 风格离线 HTML + 纯 Go 内联 SVG 心电图导出器
internal/adapters/       5 个严格只读本地适配器 (astra / codex / antigravity / claudecode / kiro) + sourceutil + registry
internal/index/          两级本地索引与容量 16 的按需解析 LRU 缓存
internal/tailer/         基于 fsnotify (kqueue) + os.Stat 兜底的纯本地只读实时尾读器
internal/tui/            Bubble Tea 两级主从极简工作台（ViewIndex / 1 概览盲文心电图 / 2 时间轴 / 3 热点 / 4 对比 / Inspector）
scripts/                 真实语料零写入冒烟与 PTY/离线 HTML 端到端验收脚本
```

## 验证命令 / Verification Commands

```bash
cd "/path/to/agent-xray"
CGO_ENABLED=0 go vet ./...
go test -race -count=1 ./...
make smoke
```
