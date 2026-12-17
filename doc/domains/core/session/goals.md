# 会话目标管理

从 v0.2.0 起，Session、Session Tree、Goals 和计划写树默认开启。多项交付可以同时保留，每个会话同一时刻只允许一个顶层 Run。选择目标不会暂停其他目标，临时查看不移动 Cursor。当前工作完成后不会自动启动下一项。

## 默认配置

```yaml
session:
  enabled: true
session_tree:
  enabled: true
  goals:
    enabled: true
orchestrate:
  write_tree: true
```

不需要在配置文件重复写入这些默认值。显式设为 false 可以关闭对应功能。关闭 Session 时未配置的树和 Goals 一起关闭，关闭树时未配置的 Goals 也关闭。关闭 orchestrate.write_tree 只跳过 plan_task 的计划镜像。

使用 agents.interrupt_enabled 或 session_tree.vector_index.enabled 时，如果没有明确配置 Goals，保留原有模式。显式开启不兼容的组合会在装配时报告错误。受管模式不开放旧 checkpoint 和冻结工具批次的恢复入口。需要旧功能时显式设置 session_tree.goals.enabled 为 false。不要在新旧进程间共享写入同一会话。

## CLI

本地 --goal 命令直接访问当前项目的会话目录，无需模型密钥。命令与参数作为同一个字符串传入。请将下面的 ID 换成 list 返回的完整 ID。

```sh
vv --session demo --goal 'add 定位数据库延迟'
vv --session demo --goal 'add 整理发布说明'
vv --session demo --goal list
vv --session demo --goal 'show ID'
vv --session demo --goal 'pause ID'
vv --session demo --goal 'resume ID'
vv --session demo --goal 'select ID'
vv --session demo -p '继续'
```

add 默认选择新目标。activate 激活 pending，cancel 终止目标，complete ID 表示用户直接认可结果。批量修订使用 --goal 'apply JSON'，内容与 HTTP 提交体一致。目标节点 ID 不随重命名或重规划而改变。

原有会话先用 list 预览。legacy 为 true 时，确认后使用 --goal upgrade。升级保留原根节点 ID、计划层次与证据，增加中性根。旧摘要可能已经被压缩，原目标按标题恢复，初始只读。核对后通过 refine 明确设置限制和 read_only。文件备份为会话目录的 tree/tree.json.legacy。升级失败不覆盖原树。关闭开关不能撤销升级。

## HTTP

| 请求 | 行为 |
|---|---|
| GET /v1/sessions/{id}/goals | 全量目录，含当前标记和树版本 |
| GET /v1/sessions/{id}/goals/{gid} | 单项目标详情 |
| POST /v1/sessions/{id}/goals/changes | 按预期树版本提交整组操作 |

空会话版本为 0。以下示例创建两项目标并保留第一项为焦点。

```json
{
  "expected_version": 0,
  "request_id": "turn-1",
  "changes": [
    {"op":"create","title":"查数据库延迟","constraints":["禁止修改代码"],"read_only":true,"acceptance":["给出慢查询证据"]},
    {"op":"create","title":"整理发布说明"}
  ]
}
```

返回 version、按操作顺序排列的 ids、最后一项 id 和变更摘要 digest。重试时复用相同 request_id 与 changes。409 表示忙、旧版本、重复键冲突或格式不匹配，先重新读取。400 表示参数错误，404 表示缺失目标，422 表示不允许的转换或容量不足，503 表示存储不可用。树的原始写路由在受管模式下不挂载。读取现有 /tree 仍可查看任务结构。

| 操作 | 规则 |
|---|---|
| create、replace | title 必填，可指定 objective、select、pending、read_only、constraints、acceptance。replace 的 id 指向旧目标。后续操作可用 $new 引用最近一次新建项 |
| select、activate、pause、resume、cancel | id 指向目标。恢复时优先返回仍有效的书签。取消后不自动重开 |
| block、unblock | reason 记录阻塞原因或解除依据 |
| refine | objective 替换期望，constraints 追加约束，remove 显式删除指定约束，acceptance 整体替换验收项。read_only 为可执行的只读限制。语义变化提升 revision |
| progress、add_task、cursor、task | reason 保存下一步。创建子任务提供目标 id、revision 和 title。cursor 和 task 指向当前分支，task 使用 status 更新步骤 |
| evidence、complete | evidence 提供目标 id、revision、criterion 和 ref。complete 检查所有当前版本验收项都有引用。approved 为 true 代表来自可信调用方的用户认可 |
| upgrade | 仅用于旧树，必须单独提交 |

调用方负责身份隔离和证据真实性。证据引用存在不代表框架验证了产物内容。单树最多 1024 个节点，回执最多 16384 条。达到上限应归档并切换会话。

## 自然语言与权限

Dispatcher 的同步、流式入口共享同一处理。要跨轮恢复，请传相同的 session_id。未提供 ID 的单次 Dispatcher 请求会获得独立会话。MCP 启用 expose_dispatcher 后向 Dispatcher 传 input 与 session_id。明确的“继续”可直接使用当前目标，其他自然语言请求通常增加一次无工具的模型解析调用，只提供本轮文本与有界工作目录。模型输出经宿主校验后批量提交，再构建主工作上下文。自然语言判断可能出错，重要修订建议使用明确命令并核对 list / show。

goal_list 和 goal_get 只读，查询历史成果和版本依赖见[多目标上下文压缩](compaction.md)。goal_progress 可提交当前任务进度和证据，不能替用户确认完成。临时查看、无焦点及只读场景禁止执行写文件、bash 和委派等工具。只读目标执行时允许记录自身进度。自由文本约束依赖模型理解，强制只读请显式使用 read_only。主模型接收必须保留的目标要求和可裁剪的目录，专业 Agent 仅注入所选目标要求。受管模式不自动注入全局 plan.md 或向量召回。会话忙时不抢占当前执行，变更需等本轮结束。

### 自然语言变更边界

CLI 对话、HTTP 对话与 MCP Dispatcher 使用相同的意图协议。上面的 HTTP 管理表只适用于显式管理命令。模型只能提议 create、select、activate、pause、resume、cancel、refine、replace 或单独 inspect。应用按操作检查字段，拒绝未知字段、重复键、大小写变体、null 和尾随 JSON。approved、remove、revision、pending、steps、$new 均不向模型开放。只要一项无法验证，整个目标批次都不会提交。

已有目标的变更必须能对应到本轮用户原文中的完整肯定分句。建议使用 list 返回的 ID，也支持唯一且完全相同的标题。Resolver 的 quote 必须匹配完整分句。未提供 quote 时，宿主只接受能唯一匹配的句子。重名、否定、条件、引用和无法核对的修订可能需要改用明确管理命令。以下假设「说明」和「延迟」是唯一标题。

| 用户输入 | 可验证的行为 |
|---|---|
| 暂停说明，延迟只查数据库 | 同一批暂停说明并把延迟的范围收窄到数据库 |
| 不要暂停当前任务 | 拒绝错误的 pause 提案 |
| 将当前目标换成整理报告 | 替换只读目标时，新目标继承只读 |
| 只读分析，不要修改代码 | 没有持久化修订时，仅限制本轮写权限 |
| 继续 | 优先使用焦点，无焦点且只有一个 active 时选择该项。多个候选时只读 |

refine 允许从明确分句提取新范围或追加约束，禁止模型移除约束、替换验收条件或解除只读。需放宽限制时通过显式管理命令提交。文字识别仅覆盖部分句式，自然语言仍可能误判。重要变更请核对 list 或 show。

goal_progress 独立校验各操作的参数。progress 需要 reason，evidence 需要 criterion 和 ref，add_task 需要 title，task 需要 id 和 status，cursor 需要 id。宿主从存活轮次的 Authority 获取 owner 与 Revision。临时查看不能记录进度，active 只读工作仍可记录进度。管理另一项目标不会自动授权推进当前目标。

### 意图证据

模型提供候选操作和可选的原文引用。宿主从本轮输入独立核对，每个通过的目标变更都有一条对应的 Evidence。模型不能提交 Evidence。操作和目标 ID 用于构造实际变更，引用方式说明宿主如何确认目标。

| 引用方式 | 原文依据 | 位置 |
|---|---|---|
| id、title、focus | 已有目标的 ID、唯一标题或预演时的当前目标 | 从 1 开始的非空分句序号 |
| message | 新建目标时检查整条消息中的问题、否定、假设、替换和只读限制 | 0，创建前尚无目标 ID |
| continuation | 明确说“继续”且当前无焦点，只有一个 active 目标时自动选择 | 0，绑定该目标的 ID |

分句引用取自用户原文，去除两端空白。即使模型提供 quote，也必须通过完整分句匹配。新建目标的整句检查不保证模型概括的每个字段都能逐字定位。无目标变更的查询、临时查看及已有焦点的直接继续均不产生变更证据。

例如“选择说明，当前任务追加约束只读”会先按标题定位说明，再按第二个分句执行前的焦点核对“当前任务”。本轮只读与目标持久限制分别判断，不能把另一个分句中的只读要求写到无关目标。意图证据仅在本轮内存中使用，不写入目标回执或摘要，也不与 goal_progress 记录的验收证据混用。

### 多条指令与写入校验

已有目标按用户原文中的完整分句逐项核对，分句必须唯一且顺序一致。目标名 A 和 AB 可以出现在不同分句。用户说“取消 A，不要暂停 AB”时，单独的 cancel A 可以通过，包含 pause AB 的错误批次会整体拒绝。每条指令中的“当前任务”均按前序操作预演后的焦点解析。无焦点时创建 A 会选中 A，随后激活 B 仍保留 A 为焦点。此时若模型将“暂停当前目标”解释为暂停 B，系统要求澄清，整批不提交。明确说“暂停 B”可以通过。修改其他目标的约束时不能附带隐式焦点切换，有现存焦点时应单独明确选择目标。

自然语言 replace 的 title 必须等于用户给出的新交付物，objective 可省略或与 title 相同，不能夹带 constraints 或 acceptance。复杂替换请走显式管理协议。宿主会拦截常见的否定创建、假设和引用示例。只读焦点下，新建独立目标需要不同且能在原文定位的标题。URL 查询参数和可选链中的半角问号不再单独触发问句判断。

受管写工具、进度记录和计划执行要求存活的轮次绑定。授权由[工具注册时声明的 Effect](../tools/design.md#工具声明与受管轮次)决定。未知工具、外部 MCP 和辅助存储访问都需要可写工作轮次。仅复制目标视图、修改目标版本或在轮次结束后复用 Context 均不能取得写权限。显式目标管理接口继续独立校验和提交。
