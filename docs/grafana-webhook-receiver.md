# Grafana 告警 Webhook 接收与只读查询

本文档说明 neo-line 接收 Grafana 告警生命周期事件、去重落库并提供只读查询的完整契约与运维方式（Plane `ZOO-13` / `KON-299`）。

该能力的边界是**只接收、只存储、只查询**：接收端绝不触发换 IP、绝不调用任何 Provider、绝不连接生产 Grafana，也不执行任何服务器操作。下游策略（`ZOO-16`）通过本文档冻结的事件契约与只读查询接口消费数据。

## 能力边界

| 能力 | 入口 | 是否需要鉴权 |
| --- | --- | --- |
| 接收告警事件 | `POST /api/webhooks/grafana` | 独立 Bearer Token（可选强制 HMAC 签名） |
| 查询事件与周期 | `GrafanaAlertService`（Connect RPC，`/api/grpc`） | **admin** 会话 |
| 查询事件与周期 | 4 个 MCP 只读工具（`/api/mcp`） | MCP Token |

明确**不在**范围内：

- 任何写入 / 修改 / 删除 / 映射管理 / 重放 / 换 IP 的 RPC 或 MCP 工具。
- 前端页面、组件或路由（`front/src/gen/` 下的纯协议生成文件除外）。
- 自动创建 Server、按名称或主机名推断映射、自动合并重复规则。

## 事件契约（冻结，供 ZOO-16 消费）

契约定义在 `internal/grafanawebhook`（`contract.go`、`doc.go`），是本功能的唯一形状来源。

### 两个正交字段：`signal_kind` 与 `state`

任何消费方**必须同时判断**这两个字段，只看其一必然误判。

`signal_kind` 描述载荷表达的观测结果：

| 值 | 含义 |
| --- | --- |
| `metric_alert` | Grafana 指标规则判定超阈值 |
| `no_data` | 数据源无数据（`DatasourceNoData` 等），代表**观测缺口** |
| `collection_error` | 采集或求值失败（`DatasourceError` 等），同样代表**观测缺口** |

`state` 描述告警周期当前状态：

| 值 | 含义 |
| --- | --- |
| `firing` | 指标告警正在触发。**只可能**由 `signal_kind=metric_alert` 的原始 `firing` 载荷产生 |
| `resolved` | 告警周期结束 |
| `no_data` | 该周期当前处于无数据状态 |
| `collection_error` | 该周期当前处于采集错误状态 |

**核心不变量：无数据与采集错误绝不当作低流量。** 分类顺序刻意固定——先识别信号类型，再依据原始状态决定生命周期，因此即使 Grafana 把 `DatasourceNoData` 的 `status` 写成 `"firing"`，它也只会落到 `state=no_data`，结构上不可能进入 `firing`。

内置识别规则（默认始终生效，扩展白名单只能追加、不能移除）：

- 告警名 `DatasourceNoData` → `no_data`；`DatasourceError` → `collection_error`（大小写不敏感）。
- 标签 `grafana_state_reason=nodata` → `no_data`；`=error` → `collection_error`。
- 标签或注解中出现 `[no value]` 占位符 → `no_data`。
- 原始状态 `no_data` / `nodata` → `no_data`；`error` → `collection_error`。

`resolved` 保留原信号类型：无数据告警结束时是 `(no_data, resolved)`，而不是 `(metric_alert, resolved)`，避免下游把它当成服务恢复。

### 唯一允许触发自动化的判定

```go
IsActionableAlert() == (state == "firing" && signal_kind == "metric_alert" && mapping_status == "resolved" && server_id != "")
```

这是唯一允许触发自动化动作的入口。`no_data` 与 `collection_error` 无论载荷如何都不可能满足。

通知判定在其之上更保守（`ShouldNotify()`）：还要求 `disposition == "created"`，且只对**指标告警**的 `firing` / `resolved` 返回 `true`——无数据与采集错误即使结束也不通知，因为观测缺口不等于服务恢复。

### 确定性标识

| 字段 | 生成规则 | 用途 |
| --- | --- | --- |
| `fingerprint` | 优先 Grafana 提供的 `fingerprint`；缺失时为 `syn_<sha256(排序后 labels, rule_uid)[:24]>` | 告警序列身份 |
| `episode_id` | `gaep_<sha256(source_id, fingerprint, starts_at_utc)[:24]>` | **生命周期主键**；同一周期的 firing 与 resolved 共享 |
| `dedup_key` | `gadk_<sha256(episode_id, state)[:24]>` | **语义级幂等键**，唯一索引 |
| `event_id` | `gaev_<sha256(episode_id, state[, ends_at])[:24]>` | **状态迁移主键**，唯一索引 |

`fingerprint_synthetic` 为 `true` 表示使用了本地兜底指纹（上游未提供）。

> **注意（已写入代码注释）**：`resolved` 的 `event_id` 关联 `ends_at`，因此同一周期以不同 `endsAt` 重复投递 `resolved` 会得到不同 `event_id`。存储层因此必须额外按 `dedup_key`（即 `(episode_id, state)`）判定重复。下游消费方若需去重，应以 `dedup_key` 为准，不要依赖 `event_id`。

指纹兜底依赖标签集合稳定：上游规则若频繁改动标签，会被视为新周期。生产环境建议让 Grafana 显式提供 `fingerprint`。

### 事件字段表

`NormalizedAlertEvent`（落库到 `grafana_alert_events`，经 `GrafanaAlertEvent` proto 对外只读暴露）：

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `event_id` | string | 状态迁移的确定性 ID，唯一索引 |
| `dedup_key` | string | `(episode_id, state)` 的幂等键，唯一索引 |
| `episode_id` | string | 所属告警周期 |
| `source_id` | string | 接收端稳定来源标识（固定 `grafana`），参与 `episode_id` 计算 |
| `fingerprint` | string | 告警指纹 |
| `fingerprint_synthetic` | bool | 是否为本地兜底指纹 |
| `group_key` / `receiver` | string | Grafana 分组键与接收器名 |
| `rule_uid` / `rule_name` / `alert_name` / `severity` | string | 规则与告警标识（均经脱敏） |
| `signal_kind` | string | 见上表 |
| `state` | string | 见上表 |
| `signal_reason` | string | 脱敏后的分类依据，例如 `alertname=DatasourceNoData` |
| `starts_at` | timestamp | 周期开始时间，恒为 UTC |
| `ends_at` | timestamp | 周期结束时间；活动态为空 |
| `received_at` | timestamp | 首次处理该投递的时间 |
| `last_seen_at` | timestamp | 同一事件最近一次重复投递的时间 |
| `delivery_count` | uint32 | 该事件被投递的次数 |
| `server_id` | string | **仅** `mapping_status=resolved` 时非空，且必然实查过 `servers` |
| `monitor_id` | string | 同上 |
| `mapping_status` | string | `resolved` / `unmapped` / `missing_server` / `ambiguous` |
| `mapping_source` | string | `label:server_id` 或 `mapping_table` |
| `mapping_label_key` / `mapping_label_value` | string | 命中的白名单标签（值经二次脱敏） |
| `matched_labels` | map | 白名单过滤后的标签，已脱敏 |
| `summary` | string | 截断并脱敏后的摘要，上限 512 字符 |
| `values` | map<string,double> | 只保留纯数值，键为 Grafana `refId`，上限 32 条 |
| `payload_sha256` | string | 原始投递的摘要，用于追溯而不保存原文 |

`AlertEpisode`（落库到 `grafana_alert_episodes`，经 `GrafanaAlertEpisode` proto 对外只读暴露）是周期的当前快照，字段与上表重叠，另有 `first_seen_at`、`last_seen_at`、`delivery_count`、`last_event_id`。

### `disposition`：投递裁决结论

`disposition` 是存储层对**单次投递**的裁决结论，用于指标与处理结果，**不落库、不通过只读接口返回**：

| 值 | 含义 |
| --- | --- |
| `created` | 新状态迁移，可进入通知判定 |
| `deduplicated` | 同一 `(episode_id, state)` 的重复投递，只递增计数，不重复通知 |
| `stale_out_of_order` | 同周期内已到终态后又收到活动态，属乱序迟到，不得让状态倒退 |
| `stale_episode` | 该事件属于已被更新周期取代的旧周期，不得回退指纹水位线 |

它出现在 `neoline_grafana_webhook_events_total{disposition}` 指标标签与审计 `metadata` 计数里。

### 单调状态机

状态等级（`StateRank`）：活动态（`firing` / `no_data` / `collection_error`）为 1，终态（`resolved`）为 2。

判定顺序固定，每一步都有明确的安全理由：

```text
收到事件
  │
  ├─ 同周期已存在且 new_rank < 当前 rank ──────────→ stale_out_of_order（不通知）
  │
  ├─ 同周期已接受过该 state ──────────────────────→ deduplicated（不通知）
  │
  ├─ starts_at < 该 fingerprint 的水位线 ─────────→ stale_episode
  │      └─ 若事件为 resolved 且周期仍活动 ────────→ 允许关闭该旧周期
  │                                                   （否则 list_active_alerts
  │                                                    会永久残留幽灵告警）
  └─ 其余 ────────────────────────────────────────→ created（推进周期与水位线）
```

两条单调性保证：

- **同周期**：`resolved` 一旦落库，迟到的 `firing` / `no_data` / `collection_error` 都不可能让它倒退。
- **跨周期**（`grafana_alert_series` 水位线）：`starts_at` 早于最新周期起点的事件被判为 `stale_episode`，绝不回退水位线。

活动态之间可以互相推进：数据恢复后从 `no_data` 转为 `firing` 是真实的状态变化，必须允许并通知。

「被接受」等价于「可查」：乱序与旧周期事件同样会先落事件文档再做裁决，因此处理器计入 `accepted` 的每一条都能被只读接口查到。

## 可信 `server_id` 映射

映射是安全边界。只允许两条白名单路径，**两条都必须实查 `servers` 集合**确认目标存在：

1. **`labels.server_id` 直连**（`mapping_source=label:server_id`）：值必须形如 `servers.id`（`srv_<uuid>`）且确实存在。
2. **`grafana_server_mappings` 显式别名表**（`mapping_source=mapping_table`）：按固定键序 `node` → `instance` → `monitor_id` 尝试，先命中者优先。例如 `labels.node=tw1` 映射到某台 Server。

明确禁止：

- 按 `Server.Name` / `Server.Host` 模糊匹配或推断。`name` 与 `host` 均非唯一且可变（换 IP 后 `host` 会变化），**不可作为可信映射兜底**。
- 按标签值猜测，或自动创建 Server。
- 缓存映射目标：映射表只表达「标签值 → server_id」的登记关系，目标是否存在每次都实查，避免「映射有效但 Server 已删」的陈旧副本。

失败结论（`mapping_status`）与稳定原因码：

| `mapping_status` | 原因码 | 含义 |
| --- | --- | --- |
| `unmapped` | `no_whitelist_label` | 没有命中任何白名单路径 |
| `unmapped` | `mapping_not_found` | 别名未登记 |
| `unmapped` | `mapping_lookup_error` | 别名表查询出错 |
| `missing_server` | `server_not_found` | 映射目标在 `servers` 中不存在 |
| `missing_server` | `server_lookup_error` | `servers` 查询出错 |
| `ambiguous` | `conflicting_candidates` | 多条白名单路径指向不同 Server |

除 `resolved` 外，`server_id` 与 `monitor_id` 一律为空，事件仍**脱敏落库供追溯**，但 `IsActionableAlert()` 恒为 `false`，绝不作为自动化输入。映射命中的 `label_value` 经脱敏器 `SafeLabelValue`（`Sanitizer` 方法，应用同一套敏感词与长度规则）二次脱敏后才落库。

## 只读查询接口

两个入口共用同一份冻结的 `EventQuery` 契约，因此行为不可能漂移：Connect RPC 与 MCP 工具的过滤、分页、脱敏完全一致。

### Admin Connect RPC：`GrafanaAlertService`

定义在独立文件 `proto/neoline/v1/grafana_alert.proto`，挂载于 `/api/grpc`。**四个 RPC 全部要求 admin 会话**（在 `requiresAdmin` 中按服务名强制，而非依赖方法名前缀——这四个都是 `List*` / `Get*` 读方法，仅靠前缀规则会让任意 viewer 读到告警历史与各服务器故障时间）。

| RPC | 对应 MCP 工具 | 说明 |
| --- | --- | --- |
| `ListAlertEvents` | `list_alert_events` | 按条件分页查询状态迁移，按 `received_at` 倒序 |
| `GetAlertEvent` | `get_alert_event` | 按 `event_id` 取单条；不存在返回 `NotFound` |
| `ListActiveAlerts` | `list_active_alerts` | 列出**非 resolved** 的活动态周期，按 `starts_at` 倒序 |
| `ListServerAlerts` | `list_server_alerts` | 按 `server_id` 列出该服务器的周期（含已结束），按 `starts_at` 倒序 |

过滤条件：

| RPC | 支持字段 |
| --- | --- |
| `ListAlertEvents` | `server_id`、`episode_id`、`fingerprint`、`alert_name`、`state`、`signal_kind`、`mapping_status`、`start_time`、`end_time` |
| `ListActiveAlerts` | `server_id`、`alert_name`、`severity`、`signal_kind`、`start_time`、`end_time` |
| `ListServerAlerts` | `server_id`（必填语义）、`state`、`signal_kind`、`severity`、`start_time`、`end_time` |

时间区间语义：

- `ListAlertEvents` 的 `start_time` / `end_time` 为左闭右开 `[start, end)`，作用在 **`received_at`** 上。
- `ListActiveAlerts` 与 `ListServerAlerts` 的时间区间同样左闭右开，作用在 **`starts_at`** 上。

**枚举值校验**：`state`、`signal_kind`、`mapping_status` 的未知取值返回 `InvalidArgument`，绝不静默匹配为空——否则一个拼写错误会与「没有任何告警」无法区分。

**空 `server_id` 的 `ListServerAlerts` 显式返回空集合**，不退化为全表扫描：未映射事件不带 `server_id`，若退化为全表就会泄露所有服务器的告警。

### 分页契约

与 `internal/store` 一致：

- `page_size` 未指定按 **50**，上限 **200**，超出按上限截断（在窄化到 `int32` 之前截断，因此 `page_size=2^31` 不会因溢出变成「使用默认值」）。
- `page_token` 为不透明游标，来自上一页响应的 `next_page_token`；空值表示第一页。
- `next_page_token` 为空表示没有下一页。
- 非法 `page_token` 返回 `InvalidArgument`（Connect）/ 工具错误（MCP）。

### MCP 只读工具

挂载于 `/api/mcp`，复用现有 MCP Token 鉴权中间件：

| 工具 | 关键入参 |
| --- | --- |
| `list_alert_events` | `server_id`、`episode_id`、`fingerprint`、`alert_name`、`state`、`signal_kind`、`mapping_status`、`start_time`、`end_time`、`page_size`、`page_token` |
| `get_alert_event` | `event_id` |
| `list_active_alerts` | `server_id`、`alert_name`、`severity`、`signal_kind`、`start_time`、`end_time`、`page_size`、`page_token` |
| `list_server_alerts` | `server_id`、`state`、`signal_kind`、`severity`、`start_time`、`end_time`、`page_size`、`page_token` |

- `start_time` / `end_time` 为 RFC3339 字符串；格式非法时拒绝（不会静默忽略该边界而放宽查询）。
- 未认证或 token 错误一律 `401`，且 401 响应体不回显任何告警数据。
- **未注入查询后端时这 4 个工具不注册**，而不是注册成必然失败的工具——一个只能报错的工具会让客户端误以为告警历史可查。
- 所有响应只含脱敏字段，并写入 `audit_logs`（`source=mcp`、`resource_type=grafana_alert_event`）。

> **暂不做前端 UI。** 本功能不提供任何页面、组件或前端路由。

## MongoDB 集合与索引

4 个独立集合，均为本功能独占，**不改动**既有 `servers` / `monitors` / `monitor_results` 等集合结构。集合名是运维契约的一部分（`internal/grafanawebhook/store.go` 中的常量），不得随意更改。

### `grafana_alert_episodes` — 周期快照

| 索引 | 键 | 唯一 | 用途 |
| --- | --- | --- | --- |
| `by_episode_id` | `episode_id` ASC | 是 | 周期主键 |
| `by_fingerprint_starts_at` | `fingerprint` ASC, `starts_at` ASC | 是 | 同周期唯一性 |
| `by_state_starts_at` | `state` ASC, `starts_at` DESC | 否 | 活动态查询 |
| `by_server_starts_at` | `server_id` ASC, `starts_at` DESC | 否 | 按 Server 查询 |

存储层私有字段（**不对外暴露**）：`applied_states`（已接受过的状态集合，是「同一 `(episode_id, state)` 只通知一次」的原子依据）、`state_rank`（当前状态单调等级）。

### `grafana_alert_events` — 状态迁移记录

| 索引 | 键 | 唯一 | 用途 |
| --- | --- | --- | --- |
| `by_event_id` | `event_id` ASC | 是 | 事件主键 |
| `by_dedup_key` | `dedup_key` ASC | 是 | 语义级幂等 |
| `by_received_at` | `received_at` DESC | 否 | 默认分页排序 |
| `by_episode_received_at` | `episode_id` ASC, `received_at` DESC | 否 | 按周期查事件 |
| `by_server_received_at` | `server_id` ASC, `received_at` DESC | 否 | 按 Server 查事件 |

> **运维要点**：events 集合有**两个**唯一索引。同一周期不同 `endsAt` 的重复 `resolved` 会有不同 `event_id` 但相同 `dedup_key`，冲突发生在 `dedup_key` 上，因此实现按 `event_id` → `dedup_key` 依次回查既有文档。

### `grafana_alert_series` — 指纹水位线

| 索引 | 键 | 唯一 | 用途 |
| --- | --- | --- | --- |
| `by_fingerprint` | `fingerprint` ASC | 是 | 跨周期乱序判定 |

记录 `(latest_starts_at, latest_state_rank)`，只用于判断「该事件是否属于已被取代的旧周期」。

### `grafana_server_mappings` — 显式标签映射

| 索引 | 键 | 唯一 | 用途 |
| --- | --- | --- | --- |
| `by_label` | `label_key` ASC, `label_value` ASC | 是 | 映射唯一键 |
| `by_id` | `id` ASC | 是 | 映射主键 |
| `by_server_id` | `server_id` ASC | 否 | 按目标 Server 查映射 |

文档形状：

```json
{
  "id": "gsm_<24-hex>",
  "label_key": "node",
  "label_value": "tw1",
  "server_id": "srv_11111111-1111-1111-1111-111111111111",
  "note": "可选运维备注，不参与解析",
  "created_at": "2026-12-24T10:00:00Z",
  "updated_at": "2026-12-24T10:00:00Z"
}
```

唯一键是 `(label_key, label_value)`：已存在时更新 `server_id` / `note` 并保留原 `id` 与 `created_at`，避免映射 ID 在轮换目标 Server 时漂移。`label_key` 落库前归一化为小写。

`EnsureIndexes` 幂等，可重复调用。它由 `initGrafanaWebhook` 在**接收端启用时**执行——因此只有在配置了 `bearer_token` 或 `hmac_secret` 的实例上才会自动建索引。

若实例只提供只读查询而从未启用接收端（例如单独的查询副本），集合与索引不会被自动创建：查询会返回空结果（集合不存在等价于「没有告警」），但**没有**索引可用。此时应手工执行一次建索引，或先短暂启用接收端完成初始化。写入路径（唯一索引承担去重）只在接收端启用时存在，因此该场景不影响数据正确性。

> **映射目前没有管理 API 或 MCP 工具**，需直接维护该集合（见下文「运维操作」）。

## 安全与故障语义

### 入口与认证

路由 `POST /api/webhooks/grafana` 落在既有 `front/nginx.conf.template` 的 `^/(api|ping)` 代理规则内，**无需修改 Nginx 或前端**。

密钥只通过运行时配置或环境变量注入，**不入 MongoDB、不进配置导入导出**。环境变量优先级高于配置文件：

| 环境变量 | 对应配置项 |
| --- | --- |
| `GRAFANA_WEBHOOK_BEARER_TOKEN` | `grafana_webhook.bearer_token` |
| `GRAFANA_WEBHOOK_HMAC_SECRET` | `grafana_webhook.hmac_secret` |

`config.sample.yaml` 中只有占位符 `REPLACE_WITH_RANDOM_SECRET`；**严禁在版本库写入真实凭据**。

安全不变量（fail-closed，不可降级）：

1. **未配置密钥时入口不挂载。** 挂载一个必然拒绝一切请求的入口只会让运维误以为功能已开启。这与 fail-closed 不矛盾：fail-closed 保证的是「一旦挂载就绝不匿名放行」。
2. **未配置时拒绝一切请求**：`auth_not_configured`，不存在匿名放行路径。
3. **Bearer Token 常量时间比对**（`subtle.ConstantTimeCompare`），接受 `Authorization: Bearer <token>` 与 `X-Webhook-Token: <token>` 两种形式。
4. **配置 `hmac_secret` 后签名与时间窗强制**：缺少 `X-Webhook-Timestamp` 或 `X-Webhook-Signature`、时间戳超窗、签名不匹配均 `401`，**绝不降级为仅校验 Bearer**。
5. **只配 HMAC 时仍强制 Bearer**：Bearer 比对值由签名密钥派生（域分隔前缀 + SHA-256），因此不会退化为「仅凭签名即可写库」。
6. **本入口只认自己的密钥**：Admin session、MCP token 与 `nlct_*` 证书 token 在结构上无法通过，因为它们不是这里的 Bearer Token。

签名算法：`HMAC-SHA256(key, timestamp + "." + body)`，输出小写 hex。签名头接受 `sha256=<hex>` 与裸 hex 两种格式；其他算法前缀一律视为不匹配。时间戳纳入签名范围，因此攻击者无法只改时间戳绕过窗口校验；body 纳入范围，因此无法篡改载荷。

### 防线顺序

处理器按固定顺序执行，任一步失败即短路返回，且绝不在失败后继续读取或写入：

| 顺序 | 检查 | 失败响应 | 失败指标 `stage` |
| --- | --- | --- | --- |
| 1 | 方法校验（仅 POST） | `405` | `parse` |
| 2 | 认证第一段（Bearer 与签名头是否齐全，不读 body） | `401` | `auth` / `signature` / `timestamp` |
| 3 | 请求体上限读取（`MaxBytesReader`） | `413` | `body_limit` |
| 4 | 认证第二段（时间窗与签名值，覆盖 body） | `401` | `timestamp` / `signature` |
| 5 | 传输级防重放（**仅启用 HMAC 时**） | `401`；Redis 故障 `503` | `replay` / `replay_redis` |
| 6 | 限流（Redis 固定窗口） | 超限 `429`；Redis 故障 `503` | `ratelimit`（429） / `ratelimit_redis`（503） |
| 7 | 批量上限（解析前的廉价检查） | `413` | `body_limit` |
| 8 | 解析与落库 | `400` / `503` | `parse` / `mongo` |

顺序理由：认证放在最前，避免未授权请求消耗读取与 Redis 配额；签名在读取完整请求体之后（签名覆盖 body），但在任何 Redis 写入之前（不让无效签名污染重放键）；防重放在限流之前，使同一请求的重放优先被判为重放而不是简单超限。

成功响应为 `202 Accepted`：

```json
{
  "status": "accepted",
  "accepted": 1,
  "created": 1,
  "deduplicated": 0,
  "rejected": 0
}
```

### 传输防重放只在启用 HMAC 时执行

这是有意的设计权衡：没有受信任的时间戳时，无法区分「重放」与「Grafana 因我们返回 5xx 而做的合法重投」——后者请求体与首次完全相同，若按摘要判重会把合法重投误杀成 `401`，反而破坏上游的恢复路径。

仅 Bearer 模式下，重复投递由存储层的 `(episode_id, state)` 语义去重保证不重复通知。

### Redis 不可用 → `503`，不降级本地内存

- 限流与防重放统一返回 `ErrRedisUnavailable`，HTTP 层映射为 `503 Service Unavailable`，让上游按其重试策略重投。
- **未注入 Redis 客户端同样视为不可用**，而不是「跳过检查」。
- 限流键过期设置失败也如实报错，不会悄悄留下永久计数器把上游锁死。
- 键命名空间与既有业务完全隔离，避免互相覆盖计数：

| 键前缀 | 用途 |
| --- | --- |
| `neo-line:grafana-webhook:replay:` | 传输级防重放 |
| `neo-line:grafana-webhook:rl:` | 入站限流 |

与 `neo-line:cache:`（状态页缓存）和 `neo-line:cert-dist:`（证书分发限流，fail-open）刻意分离：本入口要求 fail-closed。

### MongoDB 失败绝不误报成功

- 任何存储层失败都会让处理器返回 `ErrStoreUnavailable`，且在返回 error 之前**绝不会**调用 `EventSink`。
- 因此「没有 error」等价于「已持久化」，「有 error」等价于「未接收，请重投」。
- 重投会因语义级幂等而不会重复通知。
- 存储错误文本经 `sanitizeFailureReason` 压缩后才进入失败记录，避免把连接串或集合名写进面向运维的字段。

### 脱敏

落库与审计只保留白名单字段，**绝不**保存请求头密钥或原始请求体：

- **标签白名单**（`defaultLabelAllowlist`）：`alertname`、`severity`、`rule_uid`、`rule_name`、`grafana_state_reason`、`server_id`、`node`、`instance`、`job`、`service`、`env`、`environment`、`region`、`cluster`、`namespace`、`team`、`monitor_id`。
- **敏感词整条丢弃**：键或值命中 `authorization`、`bearer `、`cookie`、`secret`、`password`、`passwd`、`api_key`、`apikey`、`api-key`、`token`、`private_key`、`privatekey`、`credential`、`signature`、`hmac`、`session` 时，该条标签直接丢弃（大小写不敏感）。
- **URL 剥离**：`summary` 中的 URL 移除 userinfo 与 query。
- **长度上限**：`summary` ≤ 512 字符（按 rune 边界截断，绝不产生非法 UTF-8）、标签值 ≤ 256 字符、`values` ≤ 32 条且只保留纯数值。
- **原始载荷永不落库**：只保留 `payload_sha256`。

### 审计日志

写入 `audit_logs` 集合，字段约定：

| 字段 | 值 |
| --- | --- |
| `source` | `grafana_webhook` |
| `resource_type` | `grafana_webhook` |
| `action` | `webhook.accepted` / `webhook.rejected` / `webhook.store_failed` |
| `method` / `path` | `POST` / `/api/webhooks/grafana` |
| `token_prefix` | **派生的**短前缀（密钥 SHA-256 前 8 位），绝不放密钥本身 |
| `error` | 只写稳定原因码，绝不写原始错误文本 |
| `metadata` | `outcome`、`event_count`、`accepted`、`created`、`deduplicated`、`body_bytes`，以及按需出现的 `stage`、`reason`、`payload_sha256`、`rejected`、`notified`、`stale_out_of_order`、`stale_episode` |

审计写入失败**不影响请求结论**（`TestHTTPAuditFailureIsNonFatal`）。

## 失败监控指标

指标注册在 Butterfly 全局 Prometheus registry（默认 `:2223/metrics`）。`NewMetrics` 对 `AlreadyRegisteredError` 复用既有实例，避免重复注册 panic。

| 指标 | 标签 | 含义 |
| --- | --- | --- |
| `neoline_grafana_webhook_requests_total` | `outcome` | 按最终结果统计请求数 |
| `neoline_grafana_webhook_failures_total` | `stage` | 按失败阶段统计失败数 |
| `neoline_grafana_webhook_events_total` | `state`、`signal_kind`、`disposition` | 按状态、信号类型与裁决结论统计已落库事件 |

`outcome` 取值：`accepted`、`unauthorized`、`replay_rejected`、`rate_limited`、`body_too_large`、`bad_request`、`redis_unavailable`、`store_error`。

`stage` 取值：`auth`、`signature`、`timestamp`、`replay`、`replay_redis`、`ratelimit`、`ratelimit_redis`、`body_limit`、`parse`、`mongo`。

> 注意区分：`ratelimit` 表示正常超限（`429`，业务预期内）；`ratelimit_redis` 表示限流所用 Redis 不可用（`503`，基础设施故障）。两者不可混用，否则 Redis 故障告警会在正常限流时误报。

### 排查用 PromQL

```promql
# 有请求被拒？按结果与阶段定位是哪道防线
sum by (outcome) (rate(neoline_grafana_webhook_requests_total[5m]))
sum by (stage)   (rate(neoline_grafana_webhook_failures_total[5m]))

# Redis 故障（应为 0；非 0 表示限流/防重放正在 fail-closed 拒绝上游）
sum(rate(neoline_grafana_webhook_failures_total{stage=~"replay_redis|ratelimit_redis"}[5m]))

# 正常限流（业务预期内，按需调大 rate_limit_per_minute；不属于故障）
sum(rate(neoline_grafana_webhook_failures_total{stage="ratelimit"}[5m]))

# MongoDB 落库失败（应为 0；非 0 表示事件未接收，上游会重投）
sum(rate(neoline_grafana_webhook_failures_total{stage="mongo"}[5m]))

# 观测缺口是否被正确隔离：no_data / collection_error 的 firing 计数应恒为 0
sum by (state, signal_kind) (rate(neoline_grafana_webhook_events_total[15m]))
```

建议告警规则：`failures_total{stage="mongo"}` 与 `{stage=~"replay_redis|ratelimit_redis"}` 任一在 5 分钟内非零即告警；`requests_total{outcome="unauthorized"}` 突增提示密钥配置错误或探测攻击。`stage="ratelimit"` 属正常超限，**不应**纳入故障告警（如需关注可单独设容量预警）。

## 配置项与默认值

`config.sample.yaml` 的 `grafana_webhook` 段：

```yaml
grafana_webhook:
  bearer_token: "REPLACE_WITH_RANDOM_SECRET"   # 上游 Grafana 出示的共享密钥
  hmac_secret: ""                              # 可选；非空即启用强制签名校验
  timestamp_window_seconds: 300                # 签名时间窗，默认 300 秒（±5 分钟）
  rate_limit_per_minute: 120                   # 每来源 IP 每分钟配额，默认 120
  max_body_bytes: 1048576                      # 请求体上限，默认 1 MiB（超限 413）
  max_alerts_per_batch: 100                    # 单批告警上限，默认 100
```

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| `bearer_token` | 空（入口不挂载） | 共享密钥；空且 `hmac_secret` 也为空时不挂载。**启用 `hmac_secret` 时必须显式配置**（见下） |
| `hmac_secret` | 空（不启用签名） | 非空即启用强制签名与时间窗 |
| `timestamp_window_seconds` | `300`（±5 分钟） | 允许的时钟偏移 |
| `rate_limit_per_minute` | `120` | 每来源 IP 每分钟配额；`<=0` 用默认 |
| `max_body_bytes` | `1048576`（1 MiB） | `<=0` 用默认 |
| `max_alerts_per_batch` | `100` | `<=0` 用默认；另有一条硬上限 256 条（超出直接拒绝解析） |
| 防重放键 TTL | 时间窗 × 2（默认 600 秒） | 应不小于时间窗，否则窗口尾部的重放会漏过 |

配置 Grafana 侧时：告警规则 → Contact point 选 Webhook → URL 填 `https://<neo-line-host>/api/webhooks/grafana`，Authorization Header 填 `Bearer <bearer_token>`；启用 HMAC 时还需自行加签 `X-Webhook-Timestamp` 与 `X-Webhook-Signature`（通常由前置代理完成）。

**启用 HMAC 时必须同时显式配置 `bearer_token`。** 两道防线始终同时生效：认证先校验 Bearer，再校验签名。若只配 `hmac_secret` 而留空 `bearer_token`，服务会回退到一个**派生** Bearer 值（`sha256("neo-line/grafana-webhook/bearer\x00" + hmac_secret)` 的 hex），上游几乎不可能猜到，结果是全量 `401`。因此请把 `bearer_token` 当作启用 HMAC 的必填项，不要依赖派生值。

签名算法（代理侧实现）：`X-Webhook-Signature = "sha256=" + hex(HMAC-SHA256(hmac_secret, X-Webhook-Timestamp + "." + rawBody))`。校验时签名头的写法是宽容的（裸 hex、大写、`=` 两侧空白均可），但**防重放键基于归一化后的签名**——等价写法共享同一 Redis key，改写签名格式无法绕过防重放。

## 运维操作

### 启用接收端

1. 生成高熵随机密钥（例如 `openssl rand -hex 32`）。
2. 通过环境变量注入（推荐）或写入 `config.yaml` 的 `grafana_webhook.bearer_token`。
3. 启动/重启服务。日志出现 `grafana webhook receiver enabled at /api/webhooks/grafana` 表示已挂载。
4. 未配置时日志为 `grafana webhook receiver disabled: no bearer_token or hmac_secret configured`，此时路由不存在（`404`）。

### 登记标签映射

当前无管理 API，直接维护 `grafana_server_mappings` 集合：

```javascript
db.grafana_server_mappings.insertOne({
  id: "gsm_<24-hex>",
  label_key: "node",
  label_value: "tw1",
  server_id: "srv_11111111-1111-1111-1111-111111111111",
  note: "tw1 节点别名",
  created_at: new Date(),
  updated_at: new Date()
})
```

插入后无需重启：映射每次解析都实查。目标 `server_id` 必须真实存在于 `servers`，否则事件会被判为 `missing_server`（可查但不可自动化）。

### 验证事件是否被正确隔离

```javascript
// 最近 20 条事件的状态与信号类型分布
db.grafana_alert_events.aggregate([
  { $sort: { received_at: -1 } },
  { $limit: 20 },
  { $group: { _id: { state: "$state", signal_kind: "$signal_kind" }, n: { $sum: 1 } } }
])

// 确认没有任何 no_data / collection_error 被记成 firing
db.grafana_alert_events.countDocuments({
  signal_kind: { $in: ["no_data", "collection_error"] },
  state: "firing"
})   // 必须为 0
```

### 故障恢复

| 故障 | 表现 | 恢复动作 |
| --- | --- | --- |
| Redis 不可用 | 接收端返回 `503`，`failures_total{stage=~"replay_redis\|ratelimit_redis"}` 增长 | 恢复 Redis；Grafana 按重试策略重投，语义去重保证不重复通知。**不会**降级为本地计数 |
| MongoDB 不可用 | 接收端返回 `503`，`failures_total{stage="mongo"}` 增长，`accepted` 为 0 | 恢复 MongoDB；重投后精确补落库一次，二次重投命中去重 |
| 密钥配置错误 | 接收端返回 `401`，`outcome="unauthorized"` 突增 | 核对 `GRAFANA_WEBHOOK_BEARER_TOKEN` 与 Grafana Contact point 的 Authorization Header |
| 时间戳偏移 | `401` 且 `reason="timestamp_out_of_window"` | 校准上游时钟，或按需调大 `timestamp_window_seconds` |
| 映射未登记 | 事件 `mapping_status=unmapped`，可查但不通知 | 按上文登记 `grafana_server_mappings`；后续同标签事件自动解析 |

故障恢复后**不需要**手工补偿：重投会完整重放，重复投递只递增 `delivery_count` 与 `last_seen_at`，不会重复通知。

## 模拟测试样例

`internal/grafanawebhook/testdata/` 提供 12 份模拟载荷，全部使用虚构 ID 与 `example.com` 域，**零生产凭据、零外部网络调用**。它们被单元测试直接 `os.ReadFile` 加载。

| 文件 | 场景 |
| --- | --- |
| `firing_server_id.json` | `labels.server_id` 直连映射命中 |
| `firing_node_alias.json` | `labels.node=tw1` 经映射表解析 |
| `resolved_same_episode.json` | 与 firing 共享 `episode_id` 的结束事件 |
| `no_data_datasource.json` | `DatasourceNoData`（原始 status 为 firing，必须落到 `no_data`） |
| `collection_error_datasource.json` | `DatasourceError` → `collection_error` |
| `no_data_variants.json` | `grafana_state_reason=nodata` 与 `[no value]` 两条变体 |
| `group_batch_multi_node.json` | 3 条告警的分组批量投递 |
| `unknown_node.json` | 无任何可用标签 → `unmapped` |
| `missing_server_deleted.json` | 映射目标已删 → `missing_server` |
| `ambiguous_conflict.json` | `server_id` 与 `node` 指向不同 Server → `ambiguous` |
| `sensitive_headers.json` | 携带敏感标签与带凭据的 URL，用于验证脱敏 |
| `synthetic_fingerprint.json` | 无 `fingerprint`，验证确定性兜底指纹 |

本地联调（不需要 Grafana）：

```bash
# 离线单元测试（无需 MongoDB）
go test -race -v ./internal/grafanawebhook/...

# 含真实 MongoDB 的集成测试（含唯一索引、CAS、故障注入）
TEST_MONGO_URI=mongodb://127.0.0.1:27017 \
  go test -race -v ./internal/grafanawebhook/...
```

手工投递（需已启用接收端，使用本地生成的测试密钥）：

```bash
export TOKEN="$(openssl rand -hex 32)"
curl -sS -i -X POST http://localhost:8080/api/webhooks/grafana \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  --data @internal/grafanawebhook/testdata/firing_server_id.json
# 期望 202，body 中 accepted=1、created=1

# 重投同一载荷：期望 202，deduplicated=1、created=0（不重复通知）
```

## 回滚与应急关闭

### 1. 立即停用接收（最快，无需回退代码）

移除 `grafana_webhook.bearer_token` 与 `grafana_webhook.hmac_secret`（或清空对应环境变量 `GRAFANA_WEBHOOK_BEARER_TOKEN` / `GRAFANA_WEBHOOK_HMAC_SECRET`）后重启。入口**不会挂载**，所有请求 `404`，等于彻底关闭。这是 fail-closed 的配置关闭路径。

若要保留入口但阻断上游，可改为轮换密钥：更新环境变量并同步 Grafana Contact point，旧密钥立即失效（无缓存）。

### 2. 停用只读查询

只读查询面独立于接收端：`main.go` 在 MongoDB 可用时总会注入 `EventQuery`。若需临时关闭，可回退对应代码（见下）或在下游不调用；查询面本身无写入能力，风险仅为信息暴露，已由 admin / MCP Token 鉴权覆盖。

### 3. 回退代码

本功能全部增量提交在 `feat/grafana-webhook-receiver` 分支上，按 Stage 顺序提交：

```bash
git log --oneline origin/main..origin/feat/grafana-webhook-receiver
```

- **整体回退**：在 GitHub 上 revert 该 PR，或在合并前直接关闭 PR 不合并。
- **逐 Stage 回退**：每个 Stage 是独立 commit，`git revert <sha>` 即可。回退顺序应为 Stage 5 → 1（文档 → 契约）。
- **只回退入口接线**：`cmd/server/main.go` 中的 `initGrafanaWebhook` 与 `connectapi.Register` / `mcpserver.Register` 的 option 参数是唯一的生产接线点；回退该文件即回到「功能代码在库里但不被调用」的状态。

回退后运行中的服务不受影响：未启用配置时接收端本就不挂载，`internal/grafanawebhook` 与 `internal/store` 之间只有 `Database()` / `RedisClient()` 两个只读 accessor。

### 4. 新增集合的处理

4 个集合（`grafana_alert_episodes`、`grafana_alert_events`、`grafana_alert_series`、`grafana_server_mappings`）由本功能独占，对既有 `servers` / `monitors` / `monitor_results` / `audit_logs` 等集合**零影响**。

| 操作 | 影响 |
| --- | --- |
| 保留集合、回退代码 | 无影响；旧数据留在库中，未来重新启用可继续查询 |
| 清空事件历史 | `db.grafana_alert_episodes.drop()`、`db.grafana_alert_events.drop()`、`db.grafana_alert_series.drop()`；不可恢复 |
| 删除映射表 | `db.grafana_server_mappings.drop()`；此后所有 `labels.node` 事件将变为 `unmapped`（`labels.server_id` 直连路径不受影响） |
| 审计记录 | `audit_logs` 中 `source=grafana_webhook` 的记录**不随本功能回退删除**，按既有审计保留策略处理 |

**回滚不需要**修改 `servers`、`monitors` 或任何既有集合；也不需要在 Grafana 侧做数据清理（仅需停用或改回 Contact point）。

## 已知限制与残余风险

- **传输防重放仅在启用 HMAC 时执行**（见上文设计权衡）。仅 Bearer 模式下依赖存储层语义去重保证不重复通知。
- **`resolved` 的 `event_id` 关联 `ends_at`**：同一周期以不同 `endsAt` 重复投递 `resolved` 会产生不同 `event_id`，必须以 `dedup_key` 去重。
- **指纹兜底依赖标签稳定性**：上游频繁改标签会被视为新周期。
- **多副本部署未做端到端实测**：并发正确性由单实例并发测试 + MongoDB 唯一索引与 CAS 语义保证，逻辑成立但未经多实例实测。
- **生产 Redis 集群未验证**：测试使用 `miniredis`（真实 Redis 协议服务）覆盖 `SETNX`、`INCR`、键过期、命名空间隔离与故障返回 503，但不是对生产 Redis 版本或集群模式的验证。
- **`internal/alert` 存在 `main` 基线既有的 data race**：`go test -race ./...` 在该包失败，与本功能无关且未被本功能修改。
- **映射表无管理界面**：需直接维护 MongoDB 集合。
- **不提供前端 UI**。
