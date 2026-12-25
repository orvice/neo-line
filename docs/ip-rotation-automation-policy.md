# 自动化策略与审批 — 领域模型、存储、引擎与入口边界

本文档描述 **ZOO-16（KON-324）** 自动化策略与审批的完整契约与实现：领域模型、MongoDB 集合与索引、Protobuf 契约、策略评估引擎与解耦消费管道（T2）、Admin Connect API / 审批操作 / 权限审计 / MCP 只读对齐与运行时装配（T3），以及它们与既有手动 IP Rotation 的关系。

阅读顺序建议：先看第 1 节红线，再看第 7 节权限与入口边界（运维最常查阅），其余按需。

**架构决策**见 [ADR-0009：IP 轮换自动化的解耦消费、授权与审批分离、发前重查与 MCP 零绕过](./adr/0009-ip-rotation-automation-policy.md)；**回滚与应急关闭**见 §9。

## 1. 范围与红线

- 定义领域模型、状态机、MongoDB 持久化（含唯一索引与 CAS 语义）、向后兼容的 Protobuf 契约、策略评估引擎、解耦消费管道、Admin API 与只读 MCP 面。
- **不**新增前端业务页面；仅同步 `buf generate` 产出的 `front/src/gen/neoline/v1/`。
- **不**涉及统一历史 UI、`ZOO-17`（TW1 迁移）、`ZOO-18`（CloudSigma PH1 写入）。
- **不**修改 `servers`、`monitors`、`grafana_alert_*` 等既有集合结构；`internal/grafanawebhook` 在 T2/T3 全程零修改。
- 严格遵守 [ADR-0006](./adr/0006-ip-rotation-no-authorization-in-mongodb.md)：任何策略、授权、审批、决策文档都**不保存**内联凭据或完整授权 URL。
- **TW1 / VN1 / PH1 默认关闭**：无策略文档即 `disabled`，禁止硬编码启用。
- 至多一次执行仍由既有 `executor.Service` 的槽位互斥与 `uniq_inflight_per_slot` 保证；自动化**不新增执行路径**，只复用同一条受控提交入口。
- **MCP 绝不提供**写策略、授予/撤销自动授权、审批裁决或直接提交换 IP 的能力。

## 2. 领域模型（`internal/iprotation/policy`）

包 `policy` 是纯领域包：不依赖持久化、传输或调度，也不接触 Provider。它的作用是让"什么算允许"只有一个定义，被评估引擎、Admin API 与 MCP 只读面共同复用，而不是各处重新推导。

### 2.1 策略模式（`Mode`）

| 值 | 含义 | 是否会产生操作 |
| --- | --- | --- |
| `disabled` | 默认值。不记录、不动作 | 否 |
| `notify_only` | 记录决策并按 `notify_group_ids` 通知 | 否 |
| `require_approval` | 生成审批单，等待人工裁决 | 审批通过后 |
| `automatic` | 自动执行，但必须有绑当前配置版本的显式自动授权 | 是 |

**无策略文档等价于 `disabled`**。零值 `Mode` 也是空字符串而不是某个启用值，因此"未设置"与"允许"在类型层面就不重合。

### 2.2 匹配规则（`MatchRules`）

白名单式匹配，**空规则集永不匹配（fail-closed）**：

- 三个类别：`alert_names`（大小写不敏感）、`rule_uids`（大小写不敏感）、`match_labels`（键值精确匹配，全部命中）。
- 已配置的类别必须命中；未配置的类别忽略，因此**新增类别只会收窄**匹配范围。
- 写入前统一 trim、去重、排序，使"语义相同"的两份策略字节一致，revision 比较才有意义。
- 单个列表上限 64 项、标签映射上限 32 项、单个值上限 256 字符；超限直接拒绝而不是静默截断。

### 2.3 护栏参数

| 字段 | 默认 | 范围 | 说明 |
| --- | --- | --- | --- |
| `max_event_age_seconds` | **300** | 60–3600 | 告警事件超过该年龄不再动作 |
| `approval_ttl_seconds` | **900** | 60–86400 | 审批单可裁决窗口 |
| `require_ip_tracker_healthy` | **false** | — | 可选门槛；仅对 `require_approval` / `automatic` 有意义，其它模式写入时清零 |
| `notify_group_ids` | 空 | ≤32 项 | 复用既有 `NotifyGroup`；删除通知组时级联 `$pull` |

### 2.4 暂停（单机 + 全局）

- **单机暂停**是策略文档的字段（`paused` / `paused_by` / `paused_at` / `pause_reason`），**不是删除**：暂停不丢失 `mode` 与匹配规则，恢复后行为与暂停前完全一致。恢复时清空暂停元数据，避免"谁暂停的"描述一个已不存在的暂停。
- **全局紧急暂停**是独立单文档 `ip_rotation_policy_global`，固定 `_id = "global"`。它是紧急停止，因此 `expected_revision` 可选：不指定表示"无论当前是什么版本都要停"，紧急停止不能因为并发编辑而失败。

### 2.5 显式自动授权（`AutoAuthorization`）

与 `mode=automatic` **正交**的独立文档，`ip_rotation_auto_authorizations`（`server_id` 唯一）：

- `granted_by` 必须是真实人类管理员；`granted_at`、可选 `expires_at`、`revoked_at` / `revoked_by` / `revoke_reason`、`reason`。
- `bound_config_revision` 绑定授予时的 `IPRotationConfig.revision`：**配置一变更，授权立即失配**，无需改写授权文档。
- 状态是**派生**的（`active` / `missing` / `revoked` / `expired` / `revision_mismatch`），不是存储字段，因此撤销与配置变更都即时生效。
- **撤销后立即 fail-closed 阻断执行，且不丢失已配告警匹配规则**——因为授权与策略是两份文档，撤销只动授权。
- 重复撤销幂等并保留原撤销人；授权可重新授予，重新授予总是绑定当前配置版本。

### 2.6 审批单（`Approval`）

状态机只有一条路径，`pending` 是唯一非终态：

```
pending -> approved | rejected | expired | cancelled
```

- 终态不可逆，`CanTransitionApproval` 是唯一判定入口。
- 创建时**冻结** `server_id`、`episode_id`、`event_id`、`policy_revision`、`config_revision`、`expected_current_ip`、`alert_summary`（脱敏）、`expires_at`，使后续配置变更不能悄悄改掉已批准的目标。
- 到期未裁决的 `pending` 在读取时由 CAS 落为 `expired`（条件为 `status=pending` 且 `expires_at<=now`），因此审计总能解释它为何不再可裁决。
- 一次审批只允许一次执行：`operation_id` 由 CAS 占用，占用后不可重复。

### 2.7 周期去重（`EpisodeClaim`）

告警生命周期键为 **`(server_id, episode_id)`**，`ip_rotation_policy_episodes` 上的唯一索引是权威防线：

- 同一周期在同一 Server 上**至多一次**决策/审批/执行；并发副本靠数据库唯一索引而不是进程内锁。
- 不同 Server 的同名 `episode_id` 相互独立（`episode_id` 由 Grafana 侧 `source_id` + fingerprint + starts_at 决定）。
- `ip_rotation_approvals` 上同样有 `(server_id, episode_id)` 唯一索引，因此一个生命周期也不可能产生两张审批单。

### 2.8 脱敏决策审计（`Decision`）

只存白名单字段：`decision_id`、`server_id`、`episode_id`、`event_id`、`mode`、`dry_run`、`outcome`、`reason_code`、`policy_revision`、`config_revision`、`expected_current_ip`、`approval_id`、`operation_id`、`summary`、`decided_at`。

`summary` 与 `reason` 在写入前**强制**经 `iprotation.RedactSummary`：URL、`Bearer`/`Basic` 值、`api_key`/`token`/`secret` 形态键值、长随机串都会被替换，长度上限 256 字符。绝不保存原始告警体、凭据或端点 URL。

## 3. 触发源扩展（向后兼容）

`iprotation.Trigger` 新增两个值，`proto/neoline/v1/ip_rotation.proto` 的 `IPRotationTrigger` 追加对应枚举（保持既有编号不变）：

| 值 | 编号 | 产生者 |
| --- | --- | --- |
| `IP_ROTATION_TRIGGER_MANUAL` | 1 | 人类预检/提交流程（不变） |
| `IP_ROTATION_TRIGGER_AUTOMATIC` | **2** | 策略引擎 + 有效显式自动授权 |
| `IP_ROTATION_TRIGGER_APPROVAL` | **3** | 策略引擎 + 已消费的审批单 |

`IPRotationAuthorization` 追加**仅追加**字段（16–19）：`policy_revision`、`alert_episode_id`、`alert_event_id`、`approval_id`。手动操作这四项恒为空/零，因此既有手动记录语义完全不变。

`iprotation.SubmitSource` 新增 `policy`。`prepareIPRotationOperation` 的闸门规则（纯函数，可离线测试）：

- `manual`：拒绝携带任何自动化溯源字段；来源只能是 `api` / `mcp`。
- `automatic` / `approval`：必须有 `policy_revision`、`alert_episode_id`、`alert_event_id`（`approval` 另需 `approval_id`）；来源只能是 `policy`，**`api` / `mcp` 来源不得声明自动化触发**。
- 未知 trigger / source 一律拒绝。
- 溯源标识必须是标识符形状（长度 8–128，仅字母数字与 `_ - : .`），防止自由文本混入冻结快照。

自动化与手动共享**完全相同**的槽位互斥、幂等键、当前 IP 与确认检查——自动化不放宽任何手动不变量。

## 4. MongoDB 集合与索引

| 集合 | 唯一索引 | 查询索引 | 作用 |
| --- | --- | --- | --- |
| `ip_rotation_policies` | `uniq_server_id` | — | 每 Server 一份策略；无文档即 `disabled` |
| `ip_rotation_policy_global` | 固定 `_id = "global"` | — | 全局紧急暂停单文档 |
| `ip_rotation_auto_authorizations` | `uniq_server_id` | — | 显式自动授权，绑定配置版本 |
| `ip_rotation_approvals` | `uniq_id`、`uniq_server_episode` | `server_status_created_desc`、`pending_expires_at`（部分索引） | 审批单；`(server_id, episode_id)` 唯一保证一个生命周期一张单 |
| `ip_rotation_policy_episodes` | `uniq_server_episode` | `server_claimed_desc` | 周期去重的数据库层权威防线 |
| `ip_rotation_policy_decisions` | `uniq_id` | `server_decided_desc`、`episode_decided_desc` | 脱敏决策审计 |
| `ip_rotation_policy_consumer_cursor` | 固定 `_id`（单文档） | `received_at_desc` | 消费器扫描游标；**性能提示，非正确性机制** |

索引创建分两次调用，均幂等：`EnsureIPRotationPolicyIndexes`（前 6 个集合）与 `EnsureIPRotationPolicyCursorIndexes`（游标集合），二者都在 `cmd/server/main.go` 启动时调用。游标集合独立成一次调用，是因为它属于消费器而不是策略聚合。

> 全局暂停文档不额外建 `_id` 唯一索引：MongoDB 的 `_id` 天然唯一，显式声明 `unique` 会被服务端拒绝。

### 4.1 CAS 语义

| 操作 | CAS 条件 | 失败错误 |
| --- | --- | --- |
| 策略更新 | `(server_id, revision=expected)` | `ErrIPRotationPolicyConflict` |
| 审批裁决 | `(id, status=pending, expires_at>now)` | `ErrIPRotationApprovalConflict` |
| 审批执行占用 | `(id, status=approved, operation_id 空)` | `ErrIPRotationApprovalConflict` |
| 周期占坑 | 唯一索引 `(server_id, episode_id)` | `ErrIPRotationEpisodeClaimed` |
| 全局暂停（指定 revision） | `revision=expected` 的 replace | `ErrIPRotationGlobalPauseConflict` |
| 全局暂停（**不**指定 revision） | **无条件 `$inc` upsert**，无 CAS | 不冲突 |
| 消费器游标推进 | `(固定 _id, revision=expected)` | `ErrIPRotationPolicyCursorConflict`（下一轮重读，不丢事件） |

全局暂停的两条路径刻意不同。紧急停止必须永不失败，因此「不指定 revision」的路径**不能**是读改写 CAS：并发按下停止的操作者会互相冲突，而重试次数有限，最终会有人被告知「紧急停止失败」——这与该功能的唯一目的相反。无条件 `$inc` upsert 在语义上正确（每次成功停止记一次 revision 递增），且不可能冲突。只有显式给了 revision 的调用者才是在要求真正的 compare-and-set，此时陈旧 revision 应如实拒绝。

## 5. Protobuf 契约

新增 `proto/neoline/v1/ip_rotation_policy.proto`，全部为**新增**（`buf breaking --against '.git#branch=main'` 通过）：

- 枚举：`IPRotationPolicyMode`、`IPRotationPolicyOutcome`、`IPRotationPolicyReasonCode`、`IPRotationApprovalStatus`、`IPRotationAutoAuthorizationState`。
- 消息：`IPRotationPolicy`、`IPRotationPolicyMatchRules`、`IPRotationAutoAuthorization`、`IPRotationGlobalPause`、`IPRotationApprovalRequest`、`IPRotationPolicyEpisodeClaim`、`IPRotationPolicyDecision` 及请求/响应。
- 服务：`IPRotationPolicyService`（18 个 RPC），含 **只读预演** `DryRunIPRotationPolicy`。

服务刻意**不**包含任何发送 Provider 请求的方法，也不包含可绕过审批的入口；审批裁决（`ApproveIPRotationApproval` / `RejectIPRotationApproval`）独立成对，便于 T3 用 `execute` 权限单独鉴权。

生成物：`pkg/proto/neoline/v1/ip_rotation_policy.pb.go`、`pkg/proto/neoline/v1/neolinev1connect/ip_rotation_policy.connect.go`、`front/src/gen/neoline/v1/ip_rotation_policy_pb.ts`（不手改）。

## 6. 策略评估引擎与解耦消费管道（`internal/iprotation/policy/automation`）

`automation` 包实现 T2：把已落库的告警事件变成策略决策，并只允许通过全部护栏的决策产生通知、审批单或换 IP 操作。

### 6.1 与 Webhook 接收器彻底解耦

接收器（`internal/grafanawebhook`）在 T2 **完全未被修改**。它落库事件后即返回 `202`，不做任何策略判定。

- 消费器 `Consumer` 是独立后台 worker，按 `received_at` 游标扫描 `grafana_alert_events`，逐条交给引擎评估。
- `WakeupSink` 实现接收器既有的 `EventSink`，**唯一行为是调用 `Wake()` 发一个非阻塞信号**：不读策略、不发通知、不写数据库、不触达 Provider，且**永不返回错误**（落库已成功，若报失败会诱导 Grafana 重投，而重投只会命中去重、不会补发通知）。
- 信号会**合并**（容量 1 的 channel），突发投递不会堆积无界任务。
- 游标是**性能提示，不是正确性机制**：游标丢失/回退/争用只会导致重复扫描，而重复评估同一告警生命周期是 no-op，因为权威防线是 `(server_id, episode_id)` 唯一索引。游标推进本身用 `revision` CAS，两副本不会同时推进。

### 6.2 统一护栏管道（Live 与 Dry-Run 共用）

`evaluate` 按**固定顺序**执行，任一项不通过即 fail-closed 并写入脱敏决策（稳定 `reason_code`）：

| 顺序 | 护栏 | 拒绝原因码 |
| --- | --- | --- |
| 1 | 事件必须是 `IsActionableAlert()`（firing + metric_alert + resolved 映射 + 非空 server） | `alert_not_actionable` |
| 2 | 实查周期仍为活动 firing；同机无活动 `no_data`/`collection_error` 周期（断采保护） | `episode_resolved` / `alert_not_actionable` |
| 3 | 事件未超期（`now - received_at <= max_event_age_seconds`） | `event_stale` |
| 4 | 策略存在、非 disabled、全局与单机均未暂停、匹配规则非空且命中 | `policy_missing` / `policy_disabled` / `global_paused` / `policy_paused` / `no_match_rules` / `alert_not_matched` |
| 5 | 轮换基础设施就绪：Server 启用、config 启用且端点合规、当前 IP 为 `confirmed`、槽位无在途操作（含 `outcome_unknown` 锁与 `rotation_group` 同机互斥）、可选 tracker 健康门槛 | `config_not_ready` / `current_ip_unverified` / `operation_in_flight` / `ip_tracker_unhealthy` |
| 6 | 模式授权：`automatic` 必须有有效显式自动授权 | `auto_auth_missing` / `auto_auth_revoked` / `auto_auth_expired` / `auto_auth_revision_mismatch` |

`DryRun` 走**完全相同**的管道，只把 `dry_run=true` 并返回判定：**不占去重锁、不建审批单、不发通知、不建操作、不写决策、不触达 Provider**。这是刻意的——预演若用不同逻辑就毫无价值。

### 6.3 至多一次

所有 acting 路径**先占坑再动作**：`ClaimIPRotationPolicyEpisode` 的唯一索引决定唯一赢家，重复或并发评估同一 `(server_id, episode_id)` 得到 `deduplicated`。

- 已在评估前先查一次占坑：重复评估直接返回 `deduplicated`，而不是给出误导性的「槽位被占用」（槽位正是被该生命周期自己占用的），也避免写入第二条自相矛盾的决策记录。该快路径只是优化，权威仍是下方的唯一索引。
- 动作失败（例如操作写入遇瞬时错误）时**退还占坑**，避免一次瞬时故障永久消耗该生命周期的唯一动作。

### 6.4 已恢复告警的自动清理

`resolved` 事件到达时，若该 `(server_id, episode_id)` 存在 `pending` 审批单，自动置为 `cancelled` 并写入 `reason_code=episode_resolved` 的脱敏决策，防止对已恢复告警事后误批。该 CAS 要求 `status=pending`，**绝不覆盖已发生的人工裁决**。

### 6.5 审批执行服务（T3 复用）

`ApprovalService.Approve` 封装完整序列，T3 的 Connect handler 只需鉴权后委托：

1. 审批单必须仍可裁决（pending 且未过期）；
2. **对实时状态重跑全部护栏**（暂停、撤销、配置/策略版本变化、告警已恢复、断采、槽位、当前 IP）；
3. 通过后才 CAS 消费审批单（`pending → approved`）；
4. 才写入操作（`trigger=approval`、`authorized_by=审批人`）；
5. 步骤 4 失败则用 `ReopenIPRotationApproval` 把审批单**退回 pending**，避免留下「已批准但从未执行」的孤儿状态。

护栏在步骤 2 拒绝时审批单**保持 pending**：人工并未批准一个被拒绝的动作，护栏解除后仍可对同一请求再批。`Reject` 不做任何重查——拒绝永远安全。

### 6.6 发前二次重查（TOCTOU 闭合）

`executor.Service` 新增可选 `AutomationGuard`，在 `ClaimIPRotationDispatch` **之前**、`preconditionFailure` **之后**调用：

- 关联周期仍为活动 firing；同机无新增断采；策略未暂停（全局/单机）；`automatic` 操作要求策略仍为 `automatic` 且 `policy_revision` 未变、显式授权仍有效；`approval` 操作要求审批单仍 `approved`、策略仍为 `require_approval` 且 `policy_revision` 未变；启用的 `require_ip_tracker_healthy` 仍为健康。
- **事件有效期只约束 `automatic`**（默认 300s）。`approval` 的有效期由审批单自身的 `approval_ttl_seconds`（默认 900s）控制：人工在第 5–15 分钟批准是正常操作，若在此处再套 300s 窗口，审批会先返回成功、随后派发被静默杀死，而审批单已是终态、操作不可重试。
- 任一项失败即以 `status=failed` + `error_code=automation_blocked` + `expected_execution_state=pending_dispatch` CAS 结束，**绝不发送 POST，也不消耗 dispatch 标记**（槽位随即释放）。
- **nil guard 视为 fail-closed**：没有安装策略层时，自动化操作不会被派发。
- 手动路径**完全不经过**该护栏（`trigger.IsAutomated()` 为假即跳过），行为与 T1 前逐字节一致。

### 6.7 通知

`NotifyGroupNotifier` 复用既有 `NotifyGroup` 与 `notify.Notifier`，载荷只含 `server_id`、`episode_id`、`event_id`、`mode`、`outcome`、`reason_code`、脱敏摘要、`approval_id`、`operation_id`、时间。**没有**端点、凭据、请求体或原始 webhook 载荷字段。

投递是尽力而为：单通道失败只记日志，其余通道仍投递；投递失败**不回滚**决策（生命周期已消耗唯一动作，重试只会重复通知）。

### 6.8 新增错误码

- `IP_ROTATION_ERROR_CODE_AUTOMATION_BLOCKED = 16`（发前重查拦截，POST 未发送）
- `IP_ROTATION_POLICY_REASON_CODE_AUTOMATION_ABORTED = 25`（决策后、派发前中止的粗粒度原因）

### 6.9 消费器游标集合

`ip_rotation_policy_consumer_cursor`（固定 `_id = "consumer"`）：`received_at` 水位线、`seen_at_watermark`（同一时间戳已评估的 event id，最多 256 条）、`revision` CAS 令牌。`EnsureIPRotationPolicyCursorIndexes` 幂等。

## 7. 权限与入口边界（T3 已落地）

### 7.1 Connect Admin RPC 权限矩阵

`IPRotationPolicyService` 的 18 个 RPC 在 `internal/connectapi/interceptors.go` 中逐一映射，**不是**按方法名前缀推断。未列出的方法默认落到 `admin`，因此新增方法天然安全。

| 权限 | 角色 | RPC |
| --- | --- | --- |
| `view` | `admin`、`ip_rotation_viewer`、`ip_rotation_configurator`、`ip_rotation_operator` | `GetIPRotationPolicy`、`ListIPRotationPolicies`、`GetIPRotationGlobalPause`、`GetIPRotationAutoAuthorization`、`ListIPRotationApprovals`、`GetIPRotationApproval`、`ListIPRotationPolicyDecisions`、`GetIPRotationPolicyDecision`、`ListIPRotationPolicyEpisodes`、`DryRunIPRotationPolicy` |
| `configure` | `admin`、`ip_rotation_configurator` | `UpsertIPRotationPolicy`、`DeleteIPRotationPolicy`、`PauseIPRotationPolicy` |
| `execute` | `admin`、`ip_rotation_operator` | `ApproveIPRotationApproval`、`RejectIPRotationApproval` |
| `admin` | 仅 `admin` | `GrantIPRotationAutoAuthorization`、`RevokeIPRotationAutoAuthorization`、`SetIPRotationGlobalPause` |

- 匿名调用一律 `401`，普通 `viewer` 一律 `403`；公开状态页（`StatusService.GetStatusOverview`）不暴露任何自动化状态。
- 授权与撤销自动授权、全局紧急暂停这三项**显式限定 `admin`**：前两者让人类离开回路，后者一次停掉所有 Server。审批通过刻意**不**要求 `admin`，否则"四眼原则"会塌陷成单人操作。
- 审计：`auditInterceptor` 位于 `authInterceptor` 外层，放行与被拒调用都写入 `audit_logs`（`resource_type=ip_rotation_policy`）。动作词区分 `grant` / `revoke` / `pause` / `execute` / `preflight`，使"暂停"不会与"改配置"混同。
- 关闭态（`ip_rotation_policy.disabled: true`）：18 个 RPC 全部返回 `failed_precondition`。**刻意不返回空列表**——空列表会被读成"已配置但关闭"，与"本部署不可用"是两回事。注意该开关是 opt-out，不写 `ip_rotation_policy` 段时自动化面可用；默认关闭由策略层保证（无策略文档即 `disabled`），见 §7.5。

### 7.2 审批执行：委托而非重实现

`ApproveIPRotationApproval` 只做三件事：鉴权、校验审批人断言的当前 IP 与审批单冻结值一致、委托 `automation.ApprovalService.Approve`。护栏重查（策略/配置 revision、告警仍 `firing`、断采、暂停、授权、槽位、当前 IP）与 CAS 消费、失败退回 pending 全部在服务层完成，因此 Connect 层不可能把顺序写错。

护栏拒绝时返回 `failed_precondition`，审批单**保持 pending**（人类并未批准一个被拒绝的动作）；一旦护栏解除，同一审批单仍可批准。

### 7.3 MCP 只读与零绕过

`internal/mcpserver/ip_rotation_policy.go` 注册 5 个只读工具，全部经 `addAuditedTool` 落审计：

- `get_ip_rotation_policy`（含派生 `actionable`、全局暂停、授权派生状态）
- `get_ip_rotation_auto_authorization`
- `list_ip_rotation_approvals`
- `list_ip_rotation_policy_decisions`
- `simulate_ip_rotation_policy`（只读预演，`side_effects=false`）

**零绕过是类型保证而非约定**：工具拿到的是 `store.IPRotationPolicyReadStore`，这个接口**没有任何写方法**，写策略/授自动授权/批审批在类型上不可达。`TestNoPolicyWriteToolExists` 另作黑名单断言，防止未来新增工具绕过投影。

**关键回归断言**：即使某 Server 已配 `mode=automatic` 且存在绑定当前配置 revision 的有效 `AutoAuthorization`，旧 `submit_ip_rotation` 缺少人类 `confirmed_by` 时依然被拒绝，且不产生任何操作（`TestAutomaticPolicyStillCannotLaunderAnMCPSubmit`）；旧 `preflight_ip_rotation` 在同样状态下依然不签发 `confirmation_id`。

### 7.4 运行时装配与优雅停机

- **启动**：`EnsureIPRotationPolicyIndexes` + `EnsureIPRotationPolicyCursorIndexes`（游标集合独立，需单独建索引）。
- **Guard 注入**：`AutomationGuardSlot` 是晚绑定槽位——执行器先于引擎构造（引擎需要执行器作为 submitter），槽位在执行器构造时安装、在引擎就绪后填充。**未填充前一律拒绝自动化操作**（fail-closed），手动路径完全不经过 guard。
- **Webhook 唤醒**：`WakeupSinkSlot` 同样是晚绑定槽位，`DeliverEvent` 只发非阻塞信号，**永不返回错误**。未填充时是纯 no-op。Grafana 接收端因此从不依赖自动化是否开启。
- **停机顺序**（重要）：先停策略 `Consumer`（它才会提交新操作）→ 再等 `ipRotationExec`（可能在途 POST）→ 最后关 MongoDB。先排空消费器可确保等待执行器期间不会因新提交而无限延长。
- **关闭开关**：`ip_rotation_policy.disabled: true` 时不启消费器、不注册 MCP 工具、Connect 全部 `failed_precondition`。执行器未启用时自动化同样不启动（没有执行器的自动化只会记录无人派发的操作）。

### 7.5 运行时配置项（`config.sample.yaml`）

**本段只承载运行期开关与扫描节奏。**「自动化能做什么」——模式、匹配规则、护栏窗口、通知组、暂停与显式自动授权——全部是 MongoDB 业务配置，通过 Admin Connect API 管理，**绝不写入配置文件**。

| 配置项 | 默认值 | 作用 |
| --- | --- | --- |
| `ip_rotation_policy.disabled` | `false` | 关闭整个自动化面：不启消费器、MCP 不注册 5 个只读工具、Connect 18 个 RPC 全部 `failed_precondition` |
| `ip_rotation_policy.poll_interval_seconds` | `30` | 无唤醒信号时的扫描间隔；`WakeupSink` 到达会立即触发一次扫描 |
| `ip_rotation_policy.batch_size` | `50` | 单次扫描评估的事件上限 |

> **`disabled` 的极性与安全边界**：这是一个 opt-**out** 开关，因此不写 `ip_rotation_policy` 段时自动化面是**可用**的，而不是关闭的。这仍然安全，因为「可用」不等于「会动作」：
> 1. 每台 Server 必须有自己的策略文档，**无文档即 `disabled`**（默认关闭的承诺在策略领域层，不在这里）；
> 2. `mode=automatic` 还额外要求一份**绑定当前配置 revision 的有效显式自动授权**，只能由人类 admin 授予；
> 3. 全局与单机暂停随时可以压过一切策略。
>
> 换句话说：三层各自 fail-closed，缺一不动作。若要连「可查询、可配置」也一并关闭，才需要显式 `disabled: true`。

与既有 `ip_rotation` 段的关系：

- 两者**互相独立**：关闭自动化不影响手动换 IP，关闭执行器也不影响策略的读取与配置。
- 但自动化**依赖**执行器：`ip_rotation.disabled: true` 时自动化不会启动（没有执行器，自动化只会记录无人派发的操作）。启动时会打印 `ip rotation automation policy disabled: the rotation executor is off`。
- 策略层的业务默认值（见 §2.3）不受配置影响：`max_event_age_seconds` 300、`approval_ttl_seconds` 900。

## 8. 验收与测试

离线单元测试（`internal/iprotation/policy`、`internal/iprotation/policy/automation`、`internal/iprotation/executor`、`internal/store`）：

- 策略默认值恒为 `disabled`；空匹配规则 fail-closed；模式与两个窗口的边界校验；非法枚举拒绝。
- 自动授权在未授权 / 已撤销 / 已过期 / 配置版本失配四种情况下均判定无效，且撤销不影响策略的 mode 与匹配规则。
- 审批单非法跃迁拒绝；到期审批不可批准。
- 决策与暂停原因脱敏断言（注入 URL、Bearer、`api_key` 后输出零残留）。
- Proto 枚举与持久化字符串双向映射完整覆盖，且枚举编号冻结。
- 触发源闸门：手动路径不携带溯源、自动化必须带溯源且来源为 `policy`、`api`/`mcp` 不得声明自动化。
- **T2 引擎**：四种模式完整覆盖（含无策略即 disabled）；未授权/撤销/过期/版本失配四种情况拦截且操作数 0；重复与 8 并发评估同一生命周期严格 1 次动作；已恢复（评估前、待审批中自动取消）、断采（`no_data` 事件与同机活动周期）、事件过期、槽位互斥（`accepted` / `outcome_unknown` / `rotation_group` 同机）、当前 IP `unverified`、全局与单机暂停、空匹配规则、非命中告警、tracker 门槛、配置未就绪——**每项均断言操作数 0 且假 Provider POST 命中 0**。
- **T2 预演**：与实时评估结论一致（含拒绝原因一致），且占坑/审批/操作/通知/决策写入全部为 0、Provider 请求为 0。
- **T2 审批服务**：11 项护栏变化逐项拦截且审批单保持 pending；地址不一致拒绝；过期/已裁决/已取消不可批；重复批准只产生 1 个操作；提交失败退回 pending 后可重试；拒绝在任意不健康状态下仍可用。
- **T2 执行器**：`SubmitAutomated` 溯源与幂等键；nil guard 与 guard 报错均 fail-closed（POST 0）；guard 拦截时操作以 `automation_blocked` 结束且从未进入 `DISPATCHING`（槽位释放）；guard 放行时严格 1 次 POST；**手动路径完全不经过 guard**。
- **T2 解耦**：`WakeupSink` 永不返回错误（含取消的 context 与 nil waker），只发信号不执行动作；`Wake` 合并；游标争用不丢事件。
- **脱敏**：通知与决策摘要断言不含端点、`credential_ref`、`Bearer`、`api_key`、URL query。

真实 MongoDB 集成测试（`NEOLINE_TEST_MONGO_URI`，一次性临时库）：

- 全部新增集合索引幂等创建，三处唯一约束真实存在。
- `ClaimEpisode` 8 goroutine 竞争同一 `(server_id, episode_id)`，严格 1 个赢家。
- 审批执行占用 8 goroutine 竞争同一 `approved` 审批单，严格 1 个赢家；已裁决/已过期审批被拒。
- 策略更新 `policy_revision` CAS：8 个并发写同一 revision，严格 1 个赢家、7 个冲突。
- 自动授权随配置变更即时失配、撤销即时 fail-closed、过期如实上报。
- 删除 `NotifyGroup` 级联 `$pull` 策略引用且不损坏策略其余字段。
- 所有策略/授权/审批/决策文档的 BSON 中不含端点、凭据或原始载荷。
- **T2 新增**：消费器游标 CAS（8 并发严格 1 赢家）、审批取消（一次性、不覆盖人工裁决）、审批退回（仅 approved 且未执行可退回，已执行拒绝）、占坑退还后可重新占坑。

### 8.1 端到端验收矩阵（T4，11 项场景）

同一矩阵有两份实现，逐项一一对应，便于评审并排阅读：

- **离线半**：`internal/iprotation/policy/automation/acceptance_test.go`，`go test ./...` 默认必跑，零数据库。
- **真实 MongoDB 半**：`internal/store/acceptance_s*_test.go`（`acceptance_s01_s10_s11_test.go`、`acceptance_s02_s09_test.go`，harness 与断言辅助在 `acceptance_harness_test.go` / `acceptance_support_test.go`），`NEOLINE_TEST_MONGO_URI` 下执行，**0 skip**。

### 8.2 可复现测试命令

以下命令在本仓库根目录执行。真实 MongoDB 需要一个**一次性临时实例**（下述命令假设 `127.0.0.1:27018`；用任何空闲端口与临时 `--dbpath` 均可，测试结束自行 `drop` 库）。

```bash
# 1) 离线全量（零数据库、零外部依赖）：包含 25 项离线验收矩阵
go test ./...

# 2) 真实 MongoDB 全量：包含 51 项端到端验收矩阵与全部集成用例
export NEOLINE_TEST_MONGO_URI="mongodb://127.0.0.1:27018"
export TEST_MONGO_URI="mongodb://127.0.0.1:27018"
go test ./...

# 3) 只跑验收矩阵（-v 可见逐场景与子测名称）
go test ./internal/store/ -run TestAcceptance -v -count=1
go test ./internal/iprotation/policy/automation/ -run TestAcceptanceOffline -v -count=1

# 4) 竞态检查（覆盖策略、执行器、Webhook、Connect、MCP、装配与存储）
go test -race ./internal/iprotation/... ./internal/grafanawebhook/... \
  ./internal/connectapi/... ./internal/mcpserver/... \
  ./internal/bootstrap/... ./internal/store/

# 5) 格式、静态检查与构建
gofmt -l .          # 期望：无输出
go vet ./...
go build ./...

# 6) Protobuf 与前端
buf lint
buf generate && git diff --exit-code   # 期望：生成物无多余 diff
buf breaking --against '.git#branch=main'
(cd front && pnpm install --frozen-lockfile && pnpm build)
```

**关于 skip**：无 Redis 时，`internal/sshjob` 的 3 个 Redis 契约测试（`TestRedisStoreContract`、`TestManagerOverRedis`、`TestRedisStoreRetentionAndIndexCleanup`）按仓库既有约定 skip；它们属于异步 SSH 任务，与自动化无关。设置了 `NEOLINE_TEST_MONGO_URI` 后，策略与验收矩阵的 skip 计数为 **0**。

真实 MongoDB 半驱动**完整生产链路**，只有三处刻意替身（假 Provider 端点、DNS/HTTPS 观察者、通知发送器）：

```
POST /api/webhooks/grafana   真实 Gin handler + 真实 Bearer 认证
  → grafanawebhook.Processor  真实 normalizer / classifier / mapper / store
  → MongoDB                   真实，一次性临时库（结束 drop）
  → WakeupSinkSlot            真实晚绑定 sink（只发信号）
  → automation.Consumer       真实游标扫描
  → automation.Engine         真实护栏管道
  → automation.ApprovalService 真实审批 CAS + 补偿
  → executor.Service          真实至多一次派发 + 真实 AutomationGuard
  → httppost.Provider         真实 Provider，指向本地 httptest 假端点
```

| # | 场景 | 离线测试 | MongoDB 测试 | 假 Provider POST 断言 |
| --- | --- | --- | --- | --- |
| 1 | 默认关闭与未授权拦截（TW1/VN1/PH1） | `TestAcceptanceOffline01DefaultOffAndUnauthorized` | `TestAcceptance01DefaultOffAndUnauthorizedIsIntercepted`（3 受保护 Server × 4 状态 = 12 子测） | 严格 `0` |
| 1b | MCP 无法借自动化洗白 | — | `TestAcceptance01MCPCannotLaunderThroughAutomation` | 严格 `0` |
| 2 | 重复告警与同周期至多一次 | `TestAcceptanceOffline02DuplicateActsOnce` | `TestAcceptance02DuplicateAlertActsOnce`（含 8 并发副本） | 合法同周期严格 `1`；notify_only / require_approval 严格 `0` |
| 3 | 已恢复告警（A 评估前 / B 待审批 / C 入队发前） | `TestAcceptanceOffline03RecoveredNeverActs` | `TestAcceptance03RecoveredAlertNeverRotates` | 严格 `0` |
| 4 | 断采 / 采集状态异常 | `TestAcceptanceOffline04CollectionGapNeverActs` | `TestAcceptance04CollectionGapNeverRotates` | 严格 `0` |
| 5 | 事件过期与审批过期 | `TestAcceptanceOffline05StaleEventAndExpiredApproval` | `TestAcceptance05StaleEventAndExpiredApprovalNeverRotate`（含 299s 边界放行） | 严格 `0` |
| 6 | 并发与互斥（同机 `rotation_group`、手自并发） | `TestAcceptanceOffline06OneOperationPerSlot` | `TestAcceptance06ConcurrencyAdmitsOneOperationPerSlot` | 全槽位至多 `1` |
| 7 | 权限撤销与暂停（含入队后发前） | `TestAcceptanceOffline07RevocationAndPause` | `TestAcceptance07RevocationAndPauseStopThePost` | 严格 `0` |
| 8 | 配置变化与旧 IP 变化 | `TestAcceptanceOffline08ConfigAndAddressInvalidate` | `TestAcceptance08ConfigAndAddressChangesInvalidate` | 严格 `0` |
| 9 | 结果未知锁 `outcome_unknown` | `TestAcceptanceOffline09UnknownOutcomeLock` | `TestAcceptance09UnknownOutcomeLocksTheSlot` | 严格 `0`（锁后新周期） |
| 10 | Webhook 接收器完全解耦 | `TestAcceptanceOffline10WakeupIsDecoupled` | `TestAcceptance10WebhookReceiverIsDecoupled` | 入站严格 `0`；后台路径严格 `1` |
| 11 | 预演与脱敏审计 | `TestAcceptanceOffline11DryRunAndRedaction` | `TestAcceptance11DryRunAndRedaction` | 预演严格 `0` |

补充：`TestAcceptanceOfflineEngineHasNoProviderPort` 断言引擎本身没有任何 Provider 端口——它的全部输出只是一次数据库写入，派发是执行器的职责。

### 8.2 消费器游标语义（返工第 1 轮修正）

消费器**不能**复用 `grafanawebhook.ListAlertEvents`：那是面向 Admin 只读 API 的**降序**分页查询。水位线消费者用它会把水位线推进到本页最新的时间戳，从而**永久跳过**比该页更早的所有事件。

为此在 `internal/store` 提供**升序**扫描 `ScanIPRotationPolicyEvents`（`received_at: +1, event_id: +1`），`internal/grafanawebhook` 保持零修改。要点：

- **组合游标**：位置是 `(received_at, event_id)`，严格「之后」。同一时间戳内的事件多于一批时，页尾停在时间戳中间也能从下一个 event id 续读——时间戳单键游标无法做到，会死循环或漏事件。
- **`seen` 过滤**比对**初始** `cursor.ReceivedAt`，而非循环内被改写的 `watermark`。组合游标下该过滤通常是冗余的第二道防线（扫描已严格「之后」），保留它是为了在扫描实现只按时间戳推进时仍不重复评估——有专门测试用「忽略位置」的扫描器验证这一点。
- **失败不越过**：单条评估失败时游标停在失败事件**之前**，下一轮重试。否则一次瞬时错误会永久丢事件——若丢的是 `resolved`，本应自动取消的 `pending` 审批单将一直可批。
- **毫秒精度**：MongoDB 日期精度为毫秒，位置在查询前截断到毫秒，否则同一毫秒内的事件会被误判为更早而跳过。
- `MaxPagesPerPass`（默认 20）限制单轮翻页数，积压跨多轮排空，不会让一轮扫描无界。

脱敏断言（`assertNoLeak`）在 MongoDB 半逐场景执行，扫描决策审计、审批单、操作记录、通知内容与 Webhook 审计日志，断言不含测试凭据、完整端点 URL、`Bearer` 头值或原始敏感头。
- **T3 新增（Connect API）**：全角色权限矩阵逐角色逐 RPC 实测（匿名 `401`、`viewer` `403`、三个 rotation 角色按能力放行/拒绝、`admin` 全权），且"被放行"的角色断言得到的是业务结果而非权限拒绝——防止映射过度收紧。18 个 RPC 映射完整性断言（新增 RPC 必须显式决定权限）。策略 CAS（重复创建/陈旧 revision 拒绝）。授权绑定实时配置 revision、配置变更后派生为 `revision_mismatch`。撤销幂等且不改动 mode/规则。审批：地址不一致拒绝且审批单保持 pending；过期/已裁决不可批；**全局暂停后审批被拒且审批单仍 pending、零操作**，解除暂停后同一审批单可批准。预演零写入且拒绝跨 Server 事件。审计：放行与被拒均落库，行内不含端点、`credential_ref` 或 URL。
- **T3 新增（MCP）**：未接线时 5 个工具全部不注册；无任何写工具（黑名单断言）；只读工具审计归入 `ip_rotation_policy` 而非 `ip_rotation`；预演零写入；未知审批状态过滤被拒。
- **T3 新增（DataService 回归）**：导出文档 schema 断言（递归遍历 JSON 字段名，不含任何策略/授权/暂停/审批字段），以及携带 `ip_rotation_policies` 的导入文档不会被静默接受、不产生任何策略写入。
- **T3 新增（运行时装配）**：`AutomationGuardSlot` 空槽 fail-closed、填充后双向透传；`WakeupSinkSlot` 在空槽、填充后、以及已取消 context 下均不返回错误，50 次突发投递合并而非排队；半配置的初始化被拒绝。

## 9. 回滚与应急关闭

按「止血速度」从快到慢排列。四级互相独立，可叠加；**先做第 1 级，再考虑后面几级**。

### 9.1 第 1 级：最快止血（无需重启，秒级生效）

三种手段，按影响面从小到大：

1. **撤销自动授权**（`RevokeIPRotationAutoAuthorization`，admin）：只停掉这一台 Server 的 `automatic` 执行，**不影响已配的匹配规则与模式**，事后重新授予即可恢复。适用「这一台不该自动换」。
2. **单机暂停**（`PauseIPRotationPolicy`，configure）：停掉这一台 Server 的全部自动化（含通知与审批单创建），同样不丢失 mode 与匹配规则。适用「这一台先别动，但保留配置」。
3. **全局紧急暂停**（`SetIPRotationGlobalPause`，admin）：一次停掉**所有** Server 的自动化。

   该接口的 `expected_revision` 可选；不指定时写入是**无条件 `$inc` upsert**，因此多名操作者同时按下停止一定全部成功——紧急停止不会因并发编辑而失败。日常应急首选此项。

三者都是运行期生效，不需要重启，也不会影响手动换 IP 与告警接收。

### 9.2 第 2 级：配置级停用（需重启）

设置 `ip_rotation_policy.disabled: true` 并重启：

- 后台 `Consumer` 不启动；
- Connect 的 18 个 RPC 全部返回 `failed_precondition`；
- MCP 不注册 5 个只读策略工具。

适用「本部署要彻底关掉这个能力一段时间」。注意这是 opt-out 开关：**不写该段**时自动化面是**可用**的（默认关闭由策略层保证，见 §7.5）。

### 9.3 第 3 级：代码回退（`git revert`）

按阶段可独立回退，互不依赖：

| 回退目标 | 删除/回退内容 | 既有功能影响 |
| --- | --- | --- |
| T3（入口层） | `internal/connectapi/ip_rotation_policy_service.go`、`internal/mcpserver/ip_rotation_policy.go`，移除 `WithIPRotationPolicy` 接线 | 无。`IPRotationPolicyService` 仍挂载但全部 `failed_precondition`，已生成的前端客户端不会 404 |
| T2（引擎层） | `internal/iprotation/policy/automation`、`executor/automation.go` | 无。`executor.New` 的可选 `ServiceOption` 是变参，不传即行为完全不变；未安装 guard 时自动化操作 fail-closed 而不会误派发 |
| T1（契约层） | `internal/iprotation/policy`、`internal/store/ip_rotation_policy*.go`、`proto/neoline/v1/ip_rotation_policy.proto` 及生成物，移除 `main.go` 中的 `EnsureIPRotationPolicyIndexes` 调用 | 无。既有手动换 IP、告警接收、DDNS 追踪、CloudSigma 只读均不依赖任何新增代码 |

**枚举兼容**：`IP_ROTATION_TRIGGER_AUTOMATIC(2)` / `APPROVAL(3)` 只在策略引擎写入。回退后旧代码会把它们当作未知触发源**拒绝**，不会误执行。

**注意**：回退代码**不要**同时 `drop` 集合，除非确认不再需要历史。见下一节。

### 9.4 第 4 级：新增集合的处置

7 个新增集合与既有集合**完全独立**，无需迁移：

| 集合 | 保留（默认建议） | 清空的影响 |
| --- | --- | --- |
| `ip_rotation_policies` | 保留：回退后不可达，重新上线即恢复配置 | 全部策略丢失，需重新配置每台 Server |
| `ip_rotation_policy_global` | 保留 | 丢失暂停状态；**若回退前正处于紧急暂停，清空会在重新上线后解除暂停** |
| `ip_rotation_auto_authorizations` | 保留 | 丢失显式授权，`automatic` 全部 fail-closed（更安全） |
| `ip_rotation_approvals` | 保留：审批历史是审计证据 | 丢失人工裁决记录 |
| `ip_rotation_policy_episodes` | 保留 | 去重防线清空；**同一告警生命周期可能再次动作**，这是唯一有安全含义的清空 |
| `ip_rotation_policy_decisions` | 保留：脱敏审计证据 | 丢失「为什么没换 / 为什么换了」的唯一记录 |
| `ip_rotation_policy_consumer_cursor` | 可安全清空 | 只导致从保留窗口起点重扫；重复评估是 no-op，不会重复动作 |

**结论**：除游标集合外，默认全部保留。清空 `ip_rotation_policy_episodes` 前请确认没有任何在途告警生命周期。

### 9.5 范围外

本文档不涉及 `ZOO-17`（TW1 从旧 `air/auto` 迁移切换手册）与 `ZOO-18`（CloudSigma 写入流程），也不包含统一历史 UI；上述能力的上线/回滚请参阅各自的独立规格。
