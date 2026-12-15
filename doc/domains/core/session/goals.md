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
