# 自动化策略与审批 — 领域模型、存储与契约

本文档描述 **ZOO-16（KON-324）** 第一阶段（`KON-329`）冻结的自动化策略与审批契约：领域模型、MongoDB 集合与索引、Protobuf 契约、以及它们与既有手动 IP Rotation 的关系。

本阶段**只交付契约**，不接线后台消费循环、不新增 Connect/MCP 路由、不发送任何 Provider 请求。策略评估引擎（T2）、Admin API 与 MCP 对齐（T3）、端到端验收（T4）、运维文档与 ADR（T5）都在后续阶段基于本契约实现。

## 1. 范围与红线

- 只定义领域模型、状态机、MongoDB 持久化（含唯一索引与 CAS 语义）与向后兼容的 Protobuf 契约。
- **不**新增前端业务页面；仅同步 `buf generate` 产出的 `front/src/gen/neoline/v1/`。
- **不**涉及统一历史 UI、`ZOO-17`（TW1 迁移）、`ZOO-18`（CloudSigma PH1 写入）。
- **不**修改 `servers`、`monitors`、`grafana_alert_*` 等既有集合结构。
- 严格遵守 [ADR-0006](./adr/0006-ip-rotation-no-authorization-in-mongodb.md)：任何策略、授权、审批、决策文档都**不保存**内联凭据或完整授权 URL。
- **TW1 / VN1 / PH1 默认关闭**：无策略文档即 `disabled`，禁止硬编码启用。
- 至多一次执行仍由既有 `executor.Service` 的槽位互斥与 `uniq_inflight_per_slot` 保证；本阶段不新增执行路径。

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

`EnsureIPRotationPolicyIndexes` 幂等，已在 `cmd/server/main.go` 启动时与既有 `EnsureIPRotationIndexes` 一并调用。

> 全局暂停文档不额外建 `_id` 唯一索引：MongoDB 的 `_id` 天然唯一，显式声明 `unique` 会被服务端拒绝。

### 4.1 CAS 语义

| 操作 | CAS 条件 | 失败错误 |
| --- | --- | --- |
| 策略更新 | `(server_id, revision=expected)` | `ErrIPRotationPolicyConflict` |
| 审批裁决 | `(id, status=pending, expires_at>now)` | `ErrIPRotationApprovalConflict` |
| 审批执行占用 | `(id, status=approved, operation_id 空)` | `ErrIPRotationApprovalConflict` |
| 周期占坑 | 唯一索引 `(server_id, episode_id)` | `ErrIPRotationEpisodeClaimed` |
| 全局暂停 | 可选 `revision=expected` | `ErrIPRotationGlobalPauseConflict` |

## 5. Protobuf 契约

新增 `proto/neoline/v1/ip_rotation_policy.proto`，全部为**新增**（`buf breaking --against '.git#branch=main'` 通过）：

- 枚举：`IPRotationPolicyMode`、`IPRotationPolicyOutcome`、`IPRotationPolicyReasonCode`、`IPRotationApprovalStatus`、`IPRotationAutoAuthorizationState`。
- 消息：`IPRotationPolicy`、`IPRotationPolicyMatchRules`、`IPRotationAutoAuthorization`、`IPRotationGlobalPause`、`IPRotationApprovalRequest`、`IPRotationPolicyEpisodeClaim`、`IPRotationPolicyDecision` 及请求/响应。
- 服务：`IPRotationPolicyService`（18 个 RPC），含 **只读预演** `DryRunIPRotationPolicy`。

服务刻意**不**包含任何发送 Provider 请求的方法，也不包含可绕过审批的入口；审批裁决（`ApproveIPRotationApproval` / `RejectIPRotationApproval`）独立成对，便于 T3 用 `execute` 权限单独鉴权。

生成物：`pkg/proto/neoline/v1/ip_rotation_policy.pb.go`、`pkg/proto/neoline/v1/neolinev1connect/ip_rotation_policy.connect.go`、`front/src/gen/neoline/v1/ip_rotation_policy_pb.ts`（不手改）。

## 6. 权限与入口边界（已定稿，T3 落地）

| 能力 | 权限 |
| --- | --- |
| 读策略 / 读审批 / 读决策 / 只读预演 | `view` |
| 配置策略 / 单机暂停 | `configure` |
| 审批通过 / 拒绝 | `execute` |
| 授予 / 撤销自动授权 / 全局紧急暂停 | `admin` |

- **MCP 只保留只读查询与只读预演**，绝不允许自批、授予或撤销自动授权。
- 审批通过/拒绝只走 Connect Admin RPC，且必须是人类管理员会话。

## 7. 验收与测试

离线单元测试（`internal/iprotation/policy`、`internal/store`）：

- 策略默认值恒为 `disabled`；空匹配规则 fail-closed；模式与两个窗口的边界校验；非法枚举拒绝。
- 自动授权在未授权 / 已撤销 / 已过期 / 配置版本失配四种情况下均判定无效，且撤销不影响策略的 mode 与匹配规则。
- 审批单非法跃迁拒绝；到期审批不可批准。
- 决策与暂停原因脱敏断言（注入 URL、Bearer、`api_key` 后输出零残留）。
- Proto 枚举与持久化字符串双向映射完整覆盖，且枚举编号冻结。
- 触发源闸门：手动路径不携带溯源、自动化必须带溯源且来源为 `policy`、`api`/`mcp` 不得声明自动化。

真实 MongoDB 集成测试（`NEOLINE_TEST_MONGO_URI`，一次性临时库）：

- 全部新增集合索引幂等创建，三处唯一约束真实存在。
- `ClaimEpisode` 8 goroutine 竞争同一 `(server_id, episode_id)`，严格 1 个赢家。
- 审批执行占用 8 goroutine 竞争同一 `approved` 审批单，严格 1 个赢家；已裁决/已过期审批被拒。
- 策略更新 `policy_revision` CAS：8 个并发写同一 revision，严格 1 个赢家、7 个冲突。
- 自动授权随配置变更即时失配、撤销即时 fail-closed、过期如实上报。
- 删除 `NotifyGroup` 级联 `$pull` 策略引用且不损坏策略其余字段。
- 所有策略/授权/审批/决策文档的 BSON 中不含端点、凭据或原始载荷。

## 8. 回滚

本阶段只新增集合、索引与 Protobuf 定义，并追加两个 `Trigger` 枚举值：

- 代码回滚：删除 `internal/iprotation/policy`、`internal/store/ip_rotation_policy*.go`、`proto/neoline/v1/ip_rotation_policy.proto` 及其生成物，并移除 `main.go` 中 `EnsureIPRotationPolicyIndexes` 调用即可；既有手动路径不依赖任何新增代码。
- 数据回滚：新增集合与既有集合完全独立，可直接 `drop` 而无需迁移；既有 `ip_rotation_*` 集合不受影响。
- 枚举兼容：`IP_ROTATION_TRIGGER_AUTOMATIC(2)` / `APPROVAL(3)` 只在策略引擎写入；回滚后旧代码会把它们当作未知触发源拒绝，不会误执行。
- 运行期兜底：如需立即停止一切自动化，先调用全局紧急暂停（`SetIPRotationGlobalPause`），它独立于任何单机配置。
