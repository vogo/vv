# cli 领域设计(design)

> HOW。业务行为见 [spec.md](spec.md);实体字段见 [models.md](models.md)。此处不复述可从代码恢复的逻辑。

## 1. 三入口:交互式 TUI / 单提示 / 评测

CLI 系统下有三种运行入口,**共用同一套分发器与代理装配**,差别只在「交互层」:

| 入口 | 触发 | 交互层 | 用途 |
|------|------|--------|------|
| **交互式 TUI** | `vv`(默认)/ `--mode cli` | Bubble Tea/huh 常驻 TUI,斜杠命令,多轮对话 | 日常开发,人在回路 |
| **单提示** | `vv -p "..."` | 无 TUI;流式输出走 stdout,诊断走 stderr | 脚本化 / CI / pipeline / cron |
| **评测** | `vv -eval <jsonl>` | 无 TUI;跑数据集出报告 + 退出码(0 全过 / 1 否) | 离线质量度量 |

`-p` 与 `-eval` 互斥,且二者均与 `--mode http\|mcp` 互斥——它们是「短期 CLI 任务」,不适合常驻服务。

**单提示模式的专门简化**:
- 无 TUI:直接写 stdout,便于管道接下游(如 review 代码、生成 changelog)。
- **非交互式 ask_user**:遇 `ask_user` 工具调用**直接返回固定降级消息**让模型改换策略(spec CLI-R6 / ASKUSR-04)。
- 权限确认同样降级:无人值守,危险操作按拒绝处理而非无条件放过。
- 不能进入 HTTP/MCP 模式。

## 2. TUI 状态机与渲染

TUI 本质是一个状态机(完整 6 态见 [spec.md](spec.md) 状态机)。三核心态(idle / processing / confirming)是其简化视角:idle 等待输入、processing 流式接收事件、confirming(即 awaiting_confirmation)弹权限对话框。实现新增了 awaiting_user_input / compressing / shutting_down。

**增量 markdown 渲染**:流式事件一边到达一边把**已确定**的部分写屏,**未确定**部分(流尾不完整 token)留缓冲区。这样用户尽快看到响应,又不因不完整内容产生跳动(CLIMSG-02)。工具调用 / 阶段 / 子代理消息为**预渲染**(pre-rendered)终端样式,直接写 viewport 不再二次加样式(CLIMSG-06),以保证排版稳定与性能。

### 主对话视图布局

垂直堆叠单屏,无页面导航;对话框为 modal 覆盖。

```mermaid
flowchart TD
    OUT["输出区(可滚动对话历史<br/>user/agent/system/tool/...)"]
    BAR["状态栏: vv | {status} | {model} | {cost} | {tokens}"]
    IN["输入区(多行,processing 时禁用)"]
    OUT --> BAR --> IN
```

## 3. 状态栏(用户可见可观测性)

状态栏常驻于输出区与输入区之间,每帧渲染,格式 `vv | {status} | {model} | {cost} | {tokens}`:
- **model**:短名(`claude-sonnet-4-20250514` → `sonnet-4`,剥 `claude-` 前缀与日期后缀)。
- **cost**:累计 USD,`<$1` 显示 `$X.XXX`,否则 `$X.XX`;无价表显示 `N/A`。
- **tokens**:累计 input+output,千位用 `k` 后缀(`12.3k tokens`)。

cost/tokens 在每次 `llm_call_end`(含编排中子代理调用)后更新并重渲(CLIMSG-15)。数据全部来自统一**事件总线**,CLI 不自行采集(零额外开销)。

## 4. 权限模式机制

vv 在 CLI 下提供四档权限策略,从严到松(语义见 [spec.md](spec.md) CLI-R1):

| 模式 | 适用场景 |
|------|---------|
| `default` | 日常:危险或写操作弹确认 |
| `accept-edits` | 信任本次任务的写操作,不再每次确认(bash 仍确认) |
| `auto` | 完全信任本会话,几乎不打断 |
| `plan` | 只允许读和搜索;「看代码不动」 |

**判定顺序**(实现于 `vv/cli/permission.go`):

```mermaid
flowchart TD
    A[绑定本地 Effect] --> B{EffectBash 分类器?}
    B -->|blocked| R0[硬拒绝,不弹窗,先于模式检查]
    B -->|safe 且非 plan| AP0[放行]
    B -->|safe 且 plan| RJ
    B -->|dangerous/caution| C{mode == auto?}
    B -->|非 bash| C
    C -->|是| AP[放行]
    C -->|否| D{plan 且不属于免确认能力?}
    D -->|是| RJ[拒绝: not permitted in plan mode]
    D -->|否| E{属于免确认能力?}
    E -->|是| AP
    E -->|否| F{accept-edits 且 EffectFileEdit?}
    F -->|是| AP
    F -->|否| G{名称与 Effect 均匹配会话授权<br/>且非 dangerous?}
    G -->|是| AP
    G -->|否| DLG[弹确认对话框]
```

**关键设计决策**:
- **本会话粒度的「永久允许」**:未声明和外部工具只可单次确认。Allow Always 只在本会话生效,不跨会话——避免临时 yes 永久放权(spec CLI-R3)。切换模式即清空(CLI-R4),让新模式策略完整生效。
- **bash 命令分类器**:bash 不像 read/write 有清晰危险度,由分类器把单条命令归 safe/caution/dangerous/blocked。判定**先于**模式检查,使 blocked 在 auto 下仍硬拒绝、dangerous 每次重确认(CLI-R5)。规则可配置扩展。bash 分级实现属 [tools](../tools/tools-overview.md) 领域,cli 仅消费判定并据此调制对话框(dangerous 不给 "Allow Always",标题加 `[DANGEROUS: rule-name]`)。
- **路径白名单与权限模式解耦**:即使选 `auto`,工作区 allow-list 仍生效——另一道防线(属 tools 领域)。
- **非交互降级**:HTTP/MCP/单提示无终端,遇危险操作直接拒绝而非无条件放过。

## 5. 确认对话框与 ask_user 对话框

两类 modal 对话框(均用 huh),语义相反,需区分:

| 维度 | 确认对话框 | ask_user 对话框 |
|------|-----------|----------------|
| 触发 | 工具需用户授权 | 代理调用 `ask_user` 工具 |
| 输入 | 三选一(Allow / Allow Always / Deny);dangerous bash 仅二选 | 自由文本(多行) |
| 超时 | **永不超时**(CLI-R7),无限等待 | `ask_user_timeout`,超时返回降级消息 |
| Ctrl+C | 视同 Deny | 取消代理运行,返回降级消息 |
| 非交互 | 降级为拒绝 | 立即返回固定降级消息 |

实现 `vv/cli/permission.go`、`vv/cli/askuser.go`。

## 6. 斜杠命令(控制平面)

斜杠命令是 TUI 的「控制平面」,让用户不离开会话即做元操作。它们**故意做得轻**——不属于代理能力,而是用户对 vv 进程的元操作,这种分离让代理提示词无需处理 UI 控制(spec CLI-R8)。实现入口 `vv/cli/memory.go: handleCommand`(在路由到代理前拦截)。`/skill-*` 分流在 `/memory` early-return **之前**,避免斜杠被当下发给 LLM。

| 命令 | 作用 | 实现 |
|------|------|------|
| `/exit`、`/quit` | 触发关闭流程(见 §8) | cli.go |
| `/help` | 列出可用命令 | cli.go |
| `/compact` | 手动触发上下文压缩 | memory.go: handleCompactCommand |
| `/permission [mode]` | 显示 / 切换权限模式,切换清空允许集 | permission.go: handlePermissionCommand |
| `/memory list\|show\|set\|delete` | 管理共享 namespace 记忆(user-path) | memory.go |
| `/skill-extract [session_id]` | 从已落盘会话提取 Skill 提案;缺省当前会话。未配置时提示未配置且拦截斜杠 | skillevolve.go |
| `/skill-proposals` | 列出磁盘提案队列 | skillevolve.go |
| `/skill-approve <id>` | 批准 pending 提案:写 SKILL.md、热注册、刷新 schema | skillevolve.go |
| `/skill-reject <id>` | 拒绝 pending 提案 | skillevolve.go |
| `/budget` | 显示 session/daily 预算用量 | budget.go: renderBudgetReport |

> `--tree <id>`、`--session` 为启动 flag 而非斜杠命令(`tree.go` / `resume.go`)。

**会话恢复** 使用 --session 打开已有会话时，CLI 从 transcript 恢复近期消息。受管目标模式下，下一次请求只提交最新用户输入，由 Dispatcher 调用 Session Turn Manager 解析目标后重建历史，避免重复注入。

## 7. 上下文压缩通知

受管模式的自动判断、/compact、重启与模型溢出策略见[多目标上下文压缩](../session/compaction.md)。CLI 显示成功覆盖数量，手动命令还显示处理结果与前后估算量。历史更新由会话协调器提交，界面无需异步替换受管历史。

关闭 Goals 后沿用 CLI 会话级 ConversationCompactor。达到正常线后按完整轮次保护近期内容，分批提炼较早的消息。发生溢出且本轮没有工具调用时，最多尝试一次紧急压缩和重试。

## 8. 启动与关闭

- **启动**:与 HTTP 模式共用初始化路径(加载配置、建 LLM client、注册工具、建代理、建路由),再启 Bubble Tea TUI(进 alternate screen,保留用户原终端内容),显示 welcome。`--debug` 在 TUI 模式写文件(`~/.vv/debug-<pid>.log`,`VV_DEBUG_FILE` 可覆盖)而非 tty,避免污染 TUI;`-p` 模式写 stderr。
- **关闭**:`/exit` 或 idle 下 Ctrl+C 触发;processing 下首次 Ctrl+C 取消当前运行(回 idle),二次才退出(CLISHUT-01)。退出必须**完整恢复终端**(光标、屏幕模式、echo),并优雅取消活动代理运行(CLISHUT-02/03)。

## 9. 技术取舍小结

| 取舍 | 选择 | 理由 |
|------|------|------|
| 调用分发器 | **in-process 直接调用**,非 HTTP | CLI 与代理同进程,省序列化/网络开销;CLIMSG-03 直接传内存对话历史 |
| 对话持久化 | **仅内存,不持久化** | 对话文本无需落盘;session 领域按 id 落事件流即足够恢复上下文 |
| Allow Always 范围 | **会话内,不跨会话** | 临时授权不应永久化;安全优先 |
| ask_user 输入 | **自由文本,无结构化** | MVP 简化;模型可在问题文本里自定义格式 |
| 确认 vs ask_user 超时 | **确认不超时 / ask_user 超时** | 授权需人明确决定;问答可在无人时降级继续 |
| debug 输出 | **TUI 写文件 / -p 写 stderr** | 绝不污染 stdout 的 TUI 渲染 |
| 可观测性数据源 | **统一事件总线旁路订阅** | 子系统未启用即零开销(零成本默认路径) |

自然语言对话遵循[目标变更边界](../session/goals.md#自然语言变更边界)。当提示明确操作和目标 ID 时，可用 --goal list 查询后再提交。--goal apply 继续直接提交显式管理批次，不调用 Resolver。
