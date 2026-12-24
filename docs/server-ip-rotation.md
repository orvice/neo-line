# Server IP 轮换 — 数据模型与契约

本文档描述 **手动更换 Server 公网 IPv4** 能力的基础契约（T1）：数据模型、状态机、Protobuf 接口、存储约束与脱敏规则。本阶段 **只定义并验证契约**，不包含 Provider 的 HTTP 实现、`IPRotationService` 的服务端处理器、前端页面，也不连接任何真实供应商。

## 范围与边界

- 首版只面向 `TW1`、`VN1` 两类 Server 的 **手动** 触发；二者共用同一种 HTTP POST Provider（`provider_kind: http_post`），但 **每台 Server 各有独立配置**，以 `server_id` 关联。
- **没有** 自动触发：`IPRotationTrigger` 只有 `MANUAL`，服务接口中也不存在定时或事件触发入口。
- 不接 Grafana、CloudSigma，不迁移或触碰旧脚本，不提供通用工作流引擎。
- 开发与测试只使用本地模拟服务和虚构地址（文档保留网段 `192.0.2.0/24`、`198.51.100.0/24`、`203.0.113.0/24`），禁止真实供应商请求。

## 领域模型

| 概念 | 说明 | MongoDB collection |
| --- | --- | --- |
| `IPRotationConfig` | 一台 Server 的轮换配置（含写入型 Secret） | `ip_rotation_configs` |
| `IPRotationCurrentIP` | 该 Server 当前记录的公网 IPv4 及其可信度 | `ip_rotation_states` |
| `IPRotationOperation` | 一次轮换尝试的脱敏历史，含授权快照 | `ip_rotation_operations` |

三个 collection 都以 `server_id` 关联，**不** 写入通用 `servers` 文档；通用 `Server` 与配置导入导出（`DataService`）不包含任何轮换配置或 Secret。

### 配置字段（`ip_rotation_configs`）

| 字段 | 说明 |
| --- | --- |
| `server_id` | Server ID，唯一索引 |
| `enabled` | 是否允许提交轮换 |
| `provider_kind` | 首版仅 `http_post` |
| `endpoint_url` | **写入型 Secret**：Provider 端点，可能在 path/query 中带 token；仅 `http`/`https`，不允许 userinfo |
| `endpoint_host` | 由 `endpoint_url` 派生的 `host[:port]`，仅用于展示 |
| `credential` | **写入型 Secret**：内联凭据 |
| `credential_ref` | 凭据 **引用名**（指向运行时 Secret 存储，非 Secret）；与 `credential` 互斥 |
| `timeout_seconds` | 单次请求超时，默认 **15**，范围 1–60 |
| `success_status_codes` | 视为受理成功的 HTTP 状态码，默认 `[200]`，仅允许 2xx |
| `response_ip_field` | Provider 响应中携带新 IPv4 的 JSON 字段名，可空 |
| `revision` | 每次变更（含仅更新 Secret）加一；操作在授权时记录所用 revision |

Secret 规则（沿用 [ADR-0001](./adr/0001-plaintext-secrets-in-mongodb.md) 的明文存储假设）：

- `endpoint_url` 与 `credential` 只能通过 `UpsertIPRotationConfigRequest.secrets` 写入；**读取接口只返回** `endpoint_configured`、`endpoint_host`、`credential_configured`、`credential_ref`。
- 写入时 Secret 留空表示 **保留已存值**；提供 `credential_ref` 会清除内联 `credential`，提供新的 `credential` 会清除 `credential_ref`。
- Secret 不进入操作历史、审计日志、运行日志、S3 archive 或导入导出文件。
- 配置并发更新以 `revision` 做 compare-and-set，失败返回 `ErrIPRotationConfigConflict`。

### 当前 IP（`ip_rotation_states`）

| `state` | 含义 |
| --- | --- |
| `unset` | 尚未记录（无文档时按此处理） |
| `confirmed` | 由管理员录入，或由操作结果（`changed` / `unchanged`）确认 |
| `unverified` | 操作结果不明或恢复失败后，地址可能已过期；必须由管理员重新确认后才能再次轮换 |

只有 `confirmed` 状态下才允许提交轮换，且请求的 `expected_current_ip` 必须与记录值一致。IP 校验由 `iprotation.ParsePublicIPv4` 完成：只接受点分十进制 IPv4，拒绝 IPv6、IPv4-mapped、带端口/掩码/空白/前导零的写法，以及私网、回环、链路本地、CGNAT、组播、保留地址；文档保留网段被明确允许，以便使用虚构数据测试。

### 操作状态机

区分「受理、已变更、未变化、结果不明、恢复失败」五种状态：

```text
accepted        -> changed | unchanged | outcome_unknown
outcome_unknown -> changed | unchanged | recovery_failed
```

| 状态 | 含义 | 是否占用 Server 槽位 |
| --- | --- | --- |
| `accepted` | 请求已校验并落库，Provider 尚无最终答复 | 是 |
| `changed` | Provider 确认公网 IPv4 已变为 `result_ip`（≠ `previous_ip`） | 否（终态） |
| `unchanged` | Provider 确认地址未变化 | 否（终态） |
| `outcome_unknown` | 请求可能已生效也可能未生效（超时、响应丢失） | **是**，阻止新的轮换 |
| `recovery_failed` | 查询/恢复仍无法判定 | 否（终态），当前 IP 置为 `unverified` |

终态不可再迁移。状态迁移规则与「占槽」集合只在 `internal/iprotation` 中定义一份，存储层的索引和过滤条件由同一份集合生成。

### 授权快照与脱敏历史

`IPRotationOperation.authorization` 在受理时冻结：操作人（`actor`）、授权时间、触发方式（仅 `manual`）、脱敏后的 `reason`（≤200 字符）、`provider_kind`、`config_revision`、`endpoint_host`、`server_host`、`expected_current_ip`。之后修改配置不会改写历史。

操作记录的其他字段：`previous_ip`、`result_ip`（仅 `changed`）、`provider_http_status`、稳定的 `error_code`（枚举，不含供应商文本）、脱敏 `summary`（≤256 字符）、`created_at` / `updated_at` / `finished_at`。**从不存储** 端点 URL、凭据、请求体或原始 Provider 响应。`summary` 与 `reason` 写入前经过 `iprotation.Redact`：移除 URL、`Bearer/Basic/Token` 值、`password/token/api_key/secret…=` 键值对、32 字符以上的不透明串以及调用方传入的已知 Secret，并折叠控制字符和空白。

## 存储约束

`ip_rotation_operations` 上的索引（`EnsureIPRotationIndexes`，应用启动时创建）：

| 索引 | 约束 |
| --- | --- |
| `uniq_id` | 操作 ID 唯一 |
| `uniq_server_idempotency_key` | `(server_id, idempotency_key)` 唯一：同一 Server 下同一幂等键永远只对应一个操作 |
| `uniq_inflight_per_server` | `server_id` 唯一，且仅对 `status ∈ {accepted, outcome_unknown}` 生效（partial index）：**每台 Server 同时最多一个进行中的操作** |
| `server_created_desc` | 历史列表（最新优先） |

`ip_rotation_configs` 与 `ip_rotation_states` 各有 `server_id` 唯一索引。

### 幂等与互斥语义

- 幂等键：8–128 个 `[A-Za-z0-9_-]` 字符，按 Server 作用域。相同键且参数一致（`server_id` + `expected_current_ip` + 脱敏后的 `reason`，以 SHA-256 指纹比较）→ 返回原操作并标记 `replayed=true`；相同键但参数不同 → `ErrIPRotationIdempotencyConflict`。即使原操作已结束、当前 IP 已变化，重放仍返回原操作。
- 互斥：新键遇到进行中的操作 → `ErrIPRotationInFlight`。`outcome_unknown` 同样占槽，因此未解决的不明结果不会被新的尝试越过。
- 当前 IP 校验在插入 **之后**（已持有槽位）进行：状态非 `confirmed` → `ErrIPRotationCurrentIPUnverified`，与 `expected_current_ip` 不符 → `ErrIPRotationStaleCurrentIP`；两种情况都会删除这条从未交给 Provider 的操作，释放槽位。
- 状态迁移（`CompleteIPRotationOperation`）先写当前 IP，再以旧状态为条件更新操作（compare-and-set）并释放槽位，所以抢到槽位的请求总能看到上一次操作的最终 IP。若进程在两步之间中断，IP 记录会领先于仍在进行中的操作，由负责解决该操作的 worker 幂等重放。

已知限制：`SetIPRotationCurrentIP` 与配置删除在有进行中操作时会被拒绝，但这是「检查后写入」；与同时到达的提交竞争时，由提交阶段的 `ErrIPRotationStaleCurrentIP` 校验兜底。Server 删除目前 **不会** 级联清理轮换配置与历史，留待后续阶段。

## Protobuf 契约

定义在 `proto/neoline/v1/ip_rotation.proto`，生成物位于 `pkg/proto/neoline/v1/`（Go + Connect）和 `front/src/gen/neoline/v1/`（TypeScript）。`IPRotationService`：

| RPC | 说明 |
| --- | --- |
| `GetIPRotationConfig` | 返回脱敏配置与当前 IP |
| `UpsertIPRotationConfig` | 写入配置；Secret 仅经 `secrets` 字段（`IPRotationConfigSecrets`）传入 |
| `DeleteIPRotationConfig` | 删除配置（进行中操作存在时拒绝），保留历史与当前 IP |
| `SetIPRotationCurrentIP` | 管理员录入/确认当前 IPv4，状态置为 `confirmed` |
| `PreflightIPRotation` | **预检**：仅依据已存状态返回 `eligible` 与阻塞原因（`IPRotationPreflightIssue`），不联系 Provider，不创建操作 |
| `SubmitIPRotation` | **提交**：`server_id` + `idempotency_key` + `expected_current_ip` + 可选 `reason`，返回 `operation` 与 `replayed` |
| `GetIPRotationOperation` / `ListIPRotationOperations` | **查询**：单个操作 / 按 Server 的分页历史（最新优先） |

预检阻塞原因：`CONFIG_MISSING`、`CONFIG_DISABLED`、`CONFIG_INCOMPLETE`、`SERVER_DISABLED`、`CURRENT_IP_UNSET`、`CURRENT_IP_UNVERIFIED`、`OPERATION_IN_FLIGHT`。

Provider 的 Go 契约在 `internal/iprotation/provider.go`：`Submit` 与 `Query`（用于解决 `outcome_unknown`）。Provider 按 Server 的配置构造，请求中不带端点或凭据；预期内的失败通过 `Result`（`changed` / `unchanged` / `unknown` + 稳定错误码）返回，`error` 仅用于编程或配置错误。

兼容性：新增文件只引入新的 message / enum / service，`buf breaking --against '.git#branch=main'` 通过；所有 enum 的 0 值均为 `*_UNSPECIFIED`。`internal/iprotation/protomap.go` 是持久化字符串与 proto enum 之间唯一的转换点，测试保证两侧枚举一一对应。

## 验证

```bash
buf lint
buf generate            # 重新生成后工作区应无差异
buf breaking --against '.git#branch=main'
go test ./...
# 可选：对真实 MongoDB 验证索引与并发约束（默认跳过）
NEOLINE_TEST_MONGO_URI=mongodb://127.0.0.1:27017 go test ./internal/store -run IPRotation -race
```

集成测试使用一次性数据库（测试结束后删除），覆盖：唯一索引与 partial index 行为、幂等重放与冲突、并发提交只产生一个操作、状态迁移与当前 IP 联动、跨 Server 隔离、操作文档中不含 Secret 字段。

## 后续阶段

后续阶段（Provider 实现、`IPRotationService` 处理器与审计、结果不明的查询/恢复、前端界面）都应复用本阶段的类型与约束，而不是另建状态定义。
