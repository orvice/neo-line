# Server IP 轮换 — 契约、执行与运维

本文档描述 **手动更换 Server 公网 IPv4** 的完整实现：数据模型、状态机、Protobuf 契约、存储约束、脱敏规则、异步执行与恢复、Admin API、管理界面、MCP 工具与运维。

阶段划分（均已实现）：

- **T1** 数据模型、Provider 接口与 Protobuf 契约
- **T2** 共用 HTTP POST Provider 与凭据保护（见 [HTTP POST Provider 与凭据保护](#http-post-provider-与凭据保护t2)）
- **T3** 异步执行与恢复（见 [异步执行与恢复](#异步执行与恢复t3)）
- **T4** Admin API、权限与审计（见 [Admin API 与权限](#admin-api-权限与审计t4)）
- **T5** 管理界面（见 [管理界面](#管理界面t5)）
- **T6** MCP、回归与交付（见 [MCP 工具](#mcp-工具t6)）

## 范围与边界

- 首版只面向 `TW1`、`VN1` 两类 Server 的 **手动** 触发；二者共用同一种 HTTP POST Provider（`provider_kind: http_post`），但 **每台 Server 各有独立配置**，以 `server_id` 关联。
- **没有** 自动触发：`IPRotationTrigger` 只有 `MANUAL`，服务接口中也不存在定时或事件触发入口。
- 不接 Grafana、CloudSigma，不迁移或触碰旧脚本，不提供通用工作流引擎。
- 开发与测试只使用本地模拟服务和虚构地址（文档保留网段 `192.0.2.0/24`、`198.51.100.0/24`、`203.0.113.0/24`），禁止真实供应商请求。

## 领域模型

| 概念 | 说明 | MongoDB collection |
| --- | --- | --- |
| `IPRotationConfig` | 一台 Server 的轮换配置（不含内联秘密，凭据仅为 `credential_ref` 引用名） | `ip_rotation_configs` |
| `IPRotationCurrentIP` | 该 Server 当前记录的公网 IPv4 及其可信度 | `ip_rotation_states` |
| `IPRotationOperation` | 一次轮换尝试的脱敏历史，含授权快照、执行状态与逐项验证 | `ip_rotation_operations` |
| `IPRotationConfirmation` | 预检产生、提交消费的短期一次性确认（TTL 自动过期） | `ip_rotation_confirmations` |

四个 collection 都以 `server_id` 关联，**不** 写入通用 `servers` 文档；通用 `Server` 与配置导入导出（`DataService`）不包含任何轮换配置或 Secret。

### 配置字段（`ip_rotation_configs`）

| 字段 | 说明 |
| --- | --- |
| `server_id` | Server ID，唯一索引 |
| `enabled` | 是否允许提交轮换 |
| `provider_kind` | 首版仅 `http_post` |
| `endpoint_url` | Provider 端点（仅位置）：`http`/`https`，**不得携带授权**——userinfo、query、fragment、`;` 路径参数与形似 token 的 path 段都会被拒绝；读取接口不返回 |
| `endpoint_host` | 由 `endpoint_url` 派生的 `host[:port]`，仅用于展示 |
| `credential_ref` | 凭据 **引用名**（指向运行时 Secret 存储，非 Secret）。这是提供授权的 **唯一** 方式；没有内联凭据字段 |
| `timeout_seconds` | 单次请求超时，默认 **15**，范围 1–60 |
| `success_status_codes` | 视为受理成功的 HTTP 状态码，默认 `[200]`，仅允许 2xx |
| `response_ip_field` | Provider 响应中携带新 IPv4 的 JSON 字段名，可空 |
| `revision` | 每次变更（含仅更新 Secret）加一；操作在授权时记录所用 revision |
| `ddns_hostname` | 可空。换 IP 后必须解析到新地址的 DDNS 名；空表示不验证 DDNS |
| `rotation_group` | 可空。同一物理机的多个逻辑入口填同一值，共享一个轮换槽位；空表示 Server 自成一槽位 |
| `verify_https_url` | 只写。换 IP 后要校验的业务 HTTPS URL（必须 https、不带授权）；读取接口只返回 `verify_https_configured` 与 `verify_https_host` |
| `verification_timeout_seconds` | 换 IP 后验证窗口，默认 **300**，范围 30–3600 |
| `verification_interval_seconds` | 验证重试间隔，默认 **10**，范围 5–300 |

授权材料规则（[ADR-0006](./adr/0006-ip-rotation-no-authorization-in-mongodb.md)，对本能力修订 ADR-0001 的明文存储假设）：

- MongoDB 中 **不保存任何具授权能力的完整 URL 或内联秘密**。持久化文档只有合规的 `endpoint_url`（纯位置）与 `credential_ref`（引用名）；Secret 在执行时从受保护存储解析。
- 内联凭据一律拒绝：Protobuf 已移除 `credential` / `credential_configured`；存储层收到非空 `InlineCredential` 返回 `ErrIPRotationInlineSecret`（错误不回显值）。携带 userinfo、query、fragment 或 token 形 path 的端点返回 `ErrEndpointCarriesSecret`。需要把 token 放进 URL 的供应商不受支持。
- `endpoint_url` 只能通过 `UpsertIPRotationConfigRequest.secrets` 写入；**读取接口只返回** `endpoint_configured`、`endpoint_host`、`credential_ref`。`endpoint_url` 留空表示保留已存值；`credential_ref` 随每次写入整体设置，省略即清除。
- 端点与凭据不进入操作历史、审计日志、运行日志、S3 archive 或导入导出文件。`IPRotationConfig` 的 `fmt` / `slog` / JSON 视图不含端点；写审计日志时只用 `AuditMetadata()`（`server_id`、`provider_kind`、`enabled`、`revision`、`endpoint_host`、`credential_ref`）。
- **遗留数据**：启动时 `ScrubLegacyIPRotationSecrets` 删除旧文档中的 `credential` 与不合规 `endpoint_url`，把配置置为停用并递增 `revision`；需重新填写合规端点和 `credential_ref` 后才能再次启用。
- 配置并发更新以 `revision` 做 compare-and-set，失败返回 `ErrIPRotationConfigConflict`。

### 当前 IP（`ip_rotation_states`）

| `state` | 含义 |
| --- | --- |
| `unset` | 尚未记录（无文档时按此处理） |
| `confirmed` | 由管理员录入，或由操作结果（`changed` / `unchanged`）确认 |
| `unverified` | 操作结果不明或恢复失败后，地址可能已过期；必须由管理员重新确认后才能再次轮换 |

只有 `confirmed` 状态下才允许提交轮换，且请求的 `expected_current_ip` 必须与记录值一致。IP 校验由 `iprotation.ParsePublicIPv4` 完成：只接受点分十进制 IPv4，拒绝 IPv6、IPv4-mapped、带端口/掩码/空白/前导零的写法，以及私网、回环、链路本地、CGNAT、组播、保留地址；文档保留网段被明确允许，以便使用虚构数据测试。

### 操作状态机

区分「受理、已变更（成功）、未变化、明确失败、地址已变但服务未恢复、结果不明、恢复失败」七种状态：

```text
accepted        -> changed | unchanged | failed | service_unrecovered | outcome_unknown
outcome_unknown -> changed | unchanged | failed | service_unrecovered | recovery_failed
```

| 状态 | 含义 | 是否占用槽位 |
| --- | --- | --- |
| `accepted` | 请求已校验并落库，Provider 尚无最终答复（或正在做换 IP 后验证） | 是 |
| `changed` | **成功**：Provider 确认公网 IPv4 已变为 `result_ip`，且所有已配置验证（地址变化、DDNS、业务 HTTPS/TLS）全部通过 | 否（终态） |
| `unchanged` | Provider 确认地址未变化 | 否（终态） |
| `failed` | 明确失败：Provider 拒绝，或已证明请求未送达（未建立连接、TLS 校验失败、凭据不可用、发送前预检失败）。地址确定未变 | 否（终态） |
| `service_unrecovered` | 地址已变为 `result_ip`，但验证窗口内 DDNS 未收敛或业务 HTTPS 检查失败 | 否（终态） |
| `outcome_unknown` | 请求可能已生效也可能未生效（超时、响应丢失、5xx） | **是**，阻止新的轮换 |
| `recovery_failed` | 只读核查仍无法判定 | 否（终态），当前 IP 置为 `unverified` |

**HTTP 2xx 不是最终成功。** 只有 `changed` 代表成功；`service_unrecovered` 表示地址确实变了但业务没有恢复，需要人工介入。

终态不可再迁移。状态迁移规则与「占槽」集合只在 `internal/iprotation` 中定义一份，存储层的索引和过滤条件由同一份集合生成。

### 执行状态与逐项验证

`IPRotationOperation` 另有两个与状态正交的字段：

- `execution_state`：`pending_dispatch` → `dispatching` → `verifying` → `finished`。这是 **至多一次投递** 的标记：`pending_dispatch` 表示尚未发送；`dispatching` 表示 POST 可能已发出，永不重发。
- `verifications`：四类独立记录，顺序固定：

| 类别 | 含义 |
| --- | --- |
| `provider_accepted` | Provider 返回了配置的成功状态码（受理） |
| `public_ip_changed` | 观察到公网 IPv4 已变化 |
| `ddns_converged` | `ddns_hostname` 已解析到新地址 |
| `service_recovered` | 业务 HTTPS URL 完成了证书校验的 TLS 握手且返回 2xx |

每一项的 `state` 为 `pending` / `passed` / `failed` / `skipped` / `inconclusive`。**验证可以重试**（`failed` 与 `inconclusive` 都会在下一个间隔重试，直到 `verification_timeout_seconds`），**换 IP 请求永不重试**。

### 授权快照与脱敏历史

`IPRotationOperation.authorization` 在受理时冻结：操作人（`actor`）、授权时间、触发方式（仅 `manual`）、脱敏后的 `reason`（≤200 字符）、`provider_kind`、`config_revision`、`endpoint_host`、`server_host`、`expected_current_ip`，以及 `authorized_by`（确认的人类管理员）、`source`（`api` / `mcp`）、`confirmation_id`、`ddns_hostname`、`verify_https_host` 与该次操作适用的 `verification_timeout_seconds`。之后修改配置不会改写历史。

操作记录的其他字段：`previous_ip`、`result_ip`（地址变化时）、`observed_ip`（最近一次独立观测到的地址）、`provider_http_status`、稳定的 `error_code`（枚举，不含供应商文本）、脱敏 `summary`（≤256 字符）、`execution_state`、`verifications`、`created_at` / `updated_at` / `finished_at` / `dispatched_at` / `verification_deadline_at` / `next_verification_at`。**从不存储** 端点 URL、凭据、请求体或原始 Provider 响应。`summary`、`reason` 与每条验证的 `detail` 写入前经过 `iprotation.Redact`：移除 URL、`Bearer/Basic/Token` 值、`password/token/api_key/secret…=` 键值对、32 字符以上的不透明串以及调用方传入的已知 Secret，并折叠控制字符和空白。

错误码（`IPRotationErrorCode`）固定枚举：`provider_rejected`、`provider_timeout`、`provider_unreachable`、`invalid_provider_response`、`ip_not_changed`、`result_unverifiable`、`recovery_exhausted`、`execution_not_dispatched`、`ddns_not_converged`、`service_unhealthy`、`config_changed`、`confirmation_expired`、`confirmation_mismatch`、`current_ip_changed`、`credential_unavailable`。

## 存储约束

`ip_rotation_operations` 上的索引（`EnsureIPRotationIndexes`，应用启动时创建）：

| 索引 | 约束 |
| --- | --- |
| `uniq_id` | 操作 ID 唯一 |
| `uniq_server_idempotency_key` | `(server_id, idempotency_key)` 唯一：同一 Server 下同一幂等键永远只对应一个操作 |
| `uniq_inflight_per_slot` | `slot_key` 唯一，且仅对 `status ∈ {accepted, outcome_unknown}` 且 `slot_key` 非空生效（partial index）：**每个轮换槽位同时最多一个进行中的操作** |
| `server_created_desc` | 历史列表（最新优先） |
| `claimable` | `(execution_state, next_verification_at)`，供执行器领取待发送与待验证的操作 |

`slot_key` 由配置的 `rotation_group` 决定（`group:<rotation_group>`），未设置时为 `server:<server_id>`。同一物理机的多个逻辑入口共用 `rotation_group`，因此数据库层即可保证它们不会各自发起换 IP。启动时 `BackfillIPRotationSlotKeys` 为旧文档补齐 `slot_key`，之后才创建唯一索引。

`ip_rotation_configs` 与 `ip_rotation_states` 各有 `server_id` 唯一索引。`ip_rotation_confirmations` 有 `id` 唯一索引与 `expires_at` TTL 索引（过期自动删除）。

### 幂等与互斥语义

- 幂等键：8–128 个 `[A-Za-z0-9_-]` 字符，按 Server 作用域。相同键且参数一致（`server_id` + `expected_current_ip` + 脱敏后的 `reason`，以 SHA-256 指纹比较）→ 返回原操作并标记 `replayed=true`；相同键但参数不同 → `ErrIPRotationIdempotencyConflict`。即使原操作已结束、当前 IP 已变化，重放仍返回原操作。幂等检查在消费确认之前完成，所以重放不会消耗确认。
- 互斥：新键遇到槽位上进行中的操作 → `ErrIPRotationInFlight`。`outcome_unknown` 同样占槽，因此未解决的不明结果不会被新的尝试越过。
- 当前 IP 校验在插入 **之后**（已持有槽位）进行：状态非 `confirmed` → `ErrIPRotationCurrentIPUnverified`，与 `expected_current_ip` 不符 → `ErrIPRotationStaleCurrentIP`；两种情况都会删除这条从未交给 Provider 的操作，释放槽位。
- 状态迁移（`CompleteIPRotationOperation`）先对 `ip_rotation_operations` 以旧状态（以及调用方指定的 `expected_execution_state`）执行 compare-and-set，**仅 CAS 赢家** 才更新 `ip_rotation_states`；任何并发落败（返回 `ErrIPRotationTransition`）绝不会覆写或污染当前 IP 状态。
- 在线修改 `rotation_group` 时：`UpsertIPRotationConfig` 若检测到目标 Server 已有在途操作，会原子同步其 `slot_key` 到新槽位（与目标组内已有在途操作冲突则拒绝返回 `ErrIPRotationInFlight`）；若离开或变更已有的非空 `rotation_group` 且原组存在任意在途操作，一律拒绝返回 `ErrIPRotationInFlight`，无需重启即可保证跨入口互斥。

已知限制：`SetIPRotationCurrentIP` 与配置删除在有进行中操作时会被拒绝，但这是「检查后写入」；与同时到达的提交竞争时，由提交阶段的 `ErrIPRotationStaleCurrentIP` 校验兜底。Server 删除目前 **不会** 级联清理轮换配置与历史，留待后续阶段。

## Protobuf 契约

定义在 `proto/neoline/v1/ip_rotation.proto`，生成物位于 `pkg/proto/neoline/v1/`（Go + Connect）和 `front/src/gen/neoline/v1/`（TypeScript）。`IPRotationService`：

| RPC | 说明 |
| --- | --- |
| `GetIPRotationConfig` | 返回脱敏配置与当前 IP |
| `UpsertIPRotationConfig` | 写入配置；Secret 仅经 `secrets` 字段（`IPRotationConfigSecrets`）传入 |
| `DeleteIPRotationConfig` | 删除配置（进行中操作存在时拒绝），保留历史与当前 IP |
| `SetIPRotationCurrentIP` | 管理员录入/确认当前 IPv4，状态置为 `confirmed` |
| `PreflightIPRotation` | **预检**：仅依据已存状态返回 `eligible`、阻塞原因（`IPRotationPreflightIssue`）、当前 IP、目标端点、DDNS / 业务校验目标、影响说明，以及一个 **短期一次性确认** `confirmation_id`。不联系 Provider，不创建操作 |
| `SubmitIPRotation` | **提交**：`server_id` + `idempotency_key` + `expected_current_ip` + 可选 `reason` + **必填** `confirmation_id`，返回 `operation` 与 `replayed` |
| `GetIPRotationOperation` / `ListIPRotationOperations` | **查询**：单个操作 / 按 Server 的分页历史（最新优先） |
| `ResolveIPRotationOperation` | **人工核查**：对结果不明或服务未恢复的操作做只读核查（观察 `ddns_hostname`，或使用管理员给出的 `observed_ip`），据实解决；无法确认时可传 `mark_recovery_failed=true` 将 `outcome_unknown`（或租约已过期的无可观测 `dispatching`）置为 `recovery_failed` 以释放槽位（当前 IP 保持 `unverified`）。**绝不** 再次发送 POST |

预检阻塞原因：`CONFIG_MISSING`、`CONFIG_DISABLED`、`CONFIG_INCOMPLETE`、`SERVER_DISABLED`、`CURRENT_IP_UNSET`、`CURRENT_IP_UNVERIFIED`、`OPERATION_IN_FLIGHT`（按槽位判断，会带上进行中操作的 ID）、`CREDENTIAL_UNAVAILABLE`。

Provider 的 Go 契约在 `internal/iprotation/provider.go`：`Submit` 与 `Query`（用于解决 `outcome_unknown`）。Provider 按 Server 的配置构造，请求中不带端点或凭据；预期内的失败通过 `Result`（`changed` / `unchanged` / `unknown` + 稳定错误码）返回，`error` 仅用于编程或配置错误。

兼容性：新增文件只引入新的 message / enum / service 与新增字段，`buf breaking --against '.git#branch=main'` 通过；所有 enum 的 0 值均为 `*_UNSPECIFIED`。`internal/iprotation/protomap.go` 是持久化字符串与 proto enum 之间唯一的转换点，测试保证两侧枚举一一对应。

## HTTP POST Provider 与凭据保护（T2）

实现位于 `internal/iprotation/httppost`，实现 `iprotation.Provider`。`TW1`、`VN1` 共用同一份代码，但每台 Server 通过自己的 `Binding` 构造独立的 `Provider`。

### 只接受预配置绑定

- `Factory.ProviderFor(ctx, serverID, wantRevision)` 是唯一的构造入口：从 `ip_rotation_configs` 读取该 Server 的配置，要求 `enabled`、`provider_kind=http_post` 且已配置端点；`wantRevision` 非 0 时还要求配置仍是授权快照记录的 revision（否则 `ErrConfigRevisionChanged`）。
- `Submit` / `Query` 的请求只含 `operation_id`、`server_id`、`idempotency_key`、`previous_ip`，**没有** URL、Host、Header 或 Body 字段；`server_id` 与 Provider 绑定的 Server 不一致时直接返回 `ErrServerMismatch`，不发送任何请求。
- 配置里的 `success_status_codes`、`response_ip_field`、`timeout_seconds` 经过与存储层相同的校验。

### 凭据保护

- `credential_ref` 是 **唯一** 的授权来源：Secret 保存在部署环境，不进 MongoDB。`EnvCredentialResolver` 把引用名映射到环境变量，例如 `tw1-token` → `NEOLINE_IP_ROTATION_CREDENTIAL_TW1_TOKEN`；未设置或为空返回 `ErrCredentialUnavailable`，错误中不含引用名或变量名。
- 不存在内联凭据：`Factory` 不读取文档中的任何秘密；未设置 `credential_ref` 时请求不带 `Authorization` 头；引用无法解析时返回 `ErrCredentialUnavailable` 且不发送请求，不会回退到别的 Server 的凭据。
- 存储端点必须合规：`Factory` 对已存端点再次执行 `ValidateStoredEndpoint`，含 userinfo / query / fragment / token 形 path 的遗留端点返回 `ErrEndpointCarriesSecret`，不会被使用。
- 端点 URL 与凭据在内存中使用 `Secret` 类型：`fmt`（`%v %+v %#v %s`）、`log/slog`、JSON、文本序列化一律输出 `[redacted]`；`Binding` 与 `Provider` 只输出 `server_id` 与端点 host（含 `%+v` / `%#v`）。凭据通过 `Authorization: Bearer <凭据>` 发送，含空白或控制字符的凭据在构造时被拒绝。
- 结果的 `Summary` 全部是固定文案（只可能带 HTTP 状态码），**从不** 拼接供应商响应、URL、`error.Error()`；写入前仍会再经过 `iprotation.RedactSummary`。供应商在响应体中回显端点或凭据也不会进入历史。
- Provider 使用独立的 `http.Transport`，未接入 OpenTelemetry HTTP 插桩，因此 URL 不会进入追踪 span；日志只记录 `server_id`、`operation_id`、端点 host、结果与状态码。

### 网络与资源限制

默认 `Policy`（代码级，不能由配置或请求修改）：

| 项目 | 行为 |
| --- | --- |
| 协议 | 仅 `https`；`http` 返回 `ErrInsecureEndpoint` |
| TLS | TLS 1.2+，始终校验证书与主机名；证书错误视为「请求未发送」 |
| 目的地址 | 拨号时检查实际连接的 IP，拒绝回环、RFC 1918 / ULA、链路本地（含云元数据 `169.254.169.254`）、CGNAT、组播、未指定、保留、NAT64 / 6to4 / Teredo 等；可防止 DNS 重绑定。字面量内网 IP 端点在构造绑定时即被拒绝 |
| 重定向 | 一律不跟随；`3xx` 视为被拒绝 |
| 代理 | 不使用环境代理 |
| 超时 | 配置的 `timeout_seconds`（默认 15、范围 1–60），覆盖连接、握手、响应头与读取响应体 |
| 响应大小 | 最多读取 64 KiB（`Policy.MaxResponseBytes`），超限视为响应无效 |
| 重试 | 每次 `Submit` 只发一次 POST：关闭 keep-alive、请求体不可回放、不带 `Idempotency-Key` 头（`net/http` 会把带该头的 POST 当作可重试），应用层没有重试循环 |

`Policy.AllowInsecureHTTP`、`AllowPrivateDestinations`、`RootCAs` 仅供本地模拟服务测试使用，不会从配置读取；证书校验在任何情况下都不会被关闭。

### 结果分类

Provider 把传输与 HTTP 结果翻译为 T1 定义的 `Outcome`。**连接建立之前** 的失败说明请求没有送达；**连接建立之后** 无法确认是否已生效，一律不明。

| 场景 | Outcome | ErrorCode |
| --- | --- | --- |
| 响应状态在 `success_status_codes` 内，且 `response_ip_field` 给出不同于旧 IP 的公网 IPv4 | `changed` | — |
| 同上但给出的 IP 与旧 IP 相同 | `unchanged` | `ip_not_changed` |
| 成功状态码，但未配置 `response_ip_field` | `unknown` | `result_unverifiable`（HTTP 200 不等于已换 IP，需后续独立验证） |
| 成功状态码，但响应不是 JSON、缺字段、字段非公网 IPv4 或响应超限 | `unknown` | `invalid_provider_response` |
| `4xx` | `unchanged` | `provider_rejected` |
| `3xx`（不跟随） | `unchanged` | `provider_rejected` |
| `5xx`，或未列入配置的 `2xx` | `unknown` | `result_unverifiable` |
| DNS / 拨号失败、目的地址被拒、TLS 校验失败（请求未发送） | `unchanged` | `provider_unreachable`（拨号超时为 `provider_timeout`） |
| 连接后超时 | `unknown` | `provider_timeout` |
| 连接后断开（含读取响应体中途断开） | `unknown` | `provider_unreachable` |

`response_ip_field` 先按字面量顶层键查找，再按 `.` 分隔的路径逐层查找（如 `data.ip`）；值必须是规范的公网 IPv4 字符串。

`Query` **不发送任何请求**：此 Provider 没有只读查询端点，而唯一的 HTTP 调用是有副作用的 POST，不得为了「核查」而重发。`Query` 恒返回 `unknown` / `result_unverifiable`，恢复需由 T3 的独立 IP / DDNS / TLS 验证完成。

### 测试

测试只使用本地 `httptest` 模拟服务与文档保留网段的虚构地址，覆盖：成功受理、拒绝、5xx、超时、断连（含响应体中途断开）、重定向、响应超限、TLS 校验失败、连接被拒、内网目的地址、仅 https、错误与日志脱敏、两台 Server 隔离、单次 POST（命中次数断言）。

```bash
go test ./internal/iprotation/... -race
```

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

凭据保护的端到端集成测试（`internal/store/ip_rotation_e2e_integration_test.go`）同样使用一次性数据库和本地 httptest 模拟服务、虚构数据，覆盖：拒绝内联秘密与带授权能力的完整 URL（错误不回显、库中无残留）；`credential_ref` 持久化、执行时解析并随请求发送；Mongo 文档、普通查询、导出 JSON、fmt/slog 日志、审计与操作记录均不含秘密；TW1/VN1 跨节点隔离；引用缺失或悬空时 fail-closed 且不发请求；遗留敏感数据清理。运行时必须设置 `NEOLINE_TEST_MONGO_URI`，否则这些测试会被跳过而不算验证通过。

## 异步执行与恢复（T3）

实现位于 `internal/iprotation/executor`，由 `cmd/server/main.go` 随应用启动（`ip_rotation.disabled: true` 可关闭；关闭时 API 返回 `failed_precondition`，不会静默什么都不做）。

### 预检与确认

`Preflight` 只读已存状态，不联系 Provider、不创建操作。当来自真实人类管理员认证会话（`source = api`）且满足条件时，它创建一个 `IPRotationConfirmation`：

- 绑定 `server_id`、`expected_ip`（当前记录的 IPv4）、`config_revision`、`slot_key`、确认人（`confirmed_by`）与来源（`source = api`）；
- 默认有效期 120 秒（`ip_rotation.confirmation_ttl_seconds`），MongoDB TTL 索引自动清理；
- **一次性**：`ConsumeIPRotationConfirmation` 强制要求 `source = api` 且 `confirmed_by` 匹配并以 compare-and-set 标记 `consumed_at`，第二次使用失败。MCP `preflight_ip_rotation` 只做只读检查，**不签发** 可执行 `confirmation_id`，避免 token 自签自用绕过人工授权。

`Submit` 必须在消费确认 **之前** 完成幂等检查，所以重放不消耗确认；消费成功后若创建操作失败，会释放确认，允许用同一份批准重试。

### 执行前的再检查

即使已经确认，执行器在发送前仍重新核对：操作仍是 `accepted` / `pending_dispatch`、配置仍存在且启用、`revision` 未变、确认未过有效期（`confirmation_expires_at`）、当前 IP 仍是 `confirmed` 且等于 `previous_ip`。任一项不满足就 **不发送 POST**，并带 `expected_execution_state = pending_dispatch` CAS 守卫以 `failed` 结束（绝不中断已被其他副本认领进入 `dispatching` 的操作），错误码为 `config_changed` / `confirmation_expired` / `current_ip_changed` / `result_unverifiable`。

### 至多一次投递

`ClaimIPRotationDispatch` 把 `accepted` + `pending_dispatch` 以 compare-and-set 改为 `dispatching`。只有赢得这次比较的副本会发送 POST；多副本、并发点击、重启与租约接管都只会有一个赢家。这个标记在 POST 之前落库，因此：

- 进程在标记之后、POST 之前崩溃 → 标记 `dispatching`，操作仍占槽；
- 进程在 POST 之后、记录结果之前崩溃 → 标记 `dispatching`，结果不确定。

两种情况下执行器都 **不会重发**。`dispatching` 标记超过租约（默认 120 秒，`ip_rotation.dispatch_lease_seconds`）后，`unresolvedPass` 只做只读核查：有 `ddns_hostname` 时通过 CAS 转入 `verifying` 在完整验证窗口内持续只读观测——首次查到旧地址不会误判 `unchanged` 释放槽位，若超窗仍未确认地址变化则转为 `outcome_unknown`（继续占槽、当前 IP 置 `unverified`）；观测到新地址后继续在验证窗口内重试 DDNS 与业务 HTTPS 校验。没有可观测目标时操作保持 `accepted` 继续占槽，等待管理员用 `ResolveIPRotationOperation` 人工核查或标记 `recovery_failed`。

### 验证与终态

Provider 返回后：

| Provider 结果 | 动作 |
| --- | --- |
| `changed`（给出新 IP） | 进入 `verifying`（`provider_accepted = passed`），记录 `result_ip`，在验证窗口内重试 DDNS 与业务 HTTPS 检查；全部通过 → `changed`；超时仍有未通过 → `service_unrecovered` |
| 配置内 2xx 受理但 `response_ip_field` 为空，且配置了 `ddns_hostname` | 进入 `verifying`（`provider_accepted = passed`），在验证窗口内只读观测地址变化、DDNS 与业务 HTTPS；全部通过 → `changed`；地址已变但服务未恢复 → `service_unrecovered`；超窗未确认地址变化 → `outcome_unknown` |
| `unchanged` + `ip_not_changed` | `unchanged`（`provider_accepted = passed`、`public_ip_changed = failed`，当前 IP 保持 `confirmed`） |
| `unchanged` + 其它（3xx/4xx 拒绝 / 未建连 / TLS 失败） | `failed`（`provider_accepted = failed`、`public_ip_changed = failed`，地址确定未变） |
| `unknown`（5xx / 未配置 2xx / 建连后超时或断连 / 响应无效且无可观测路径） | `outcome_unknown`（5xx/超时/未配置 2xx 记 `provider_accepted = inconclusive`；调用异常记 `failed`；当前 IP 置 `unverified`，继续占槽） |
| Provider 构造失败（凭据不可用 / 配置变更 / 端点违反传输策略） | `failed` + 区分错误码（`credential_unavailable` / `config_changed` / `provider_unreachable`），未发送 |

验证窗口与间隔来自配置（默认 300 秒 / 10 秒）。`failed` 与 `inconclusive` 都会重试，只有到窗口结束仍不通过才判定 `service_unrecovered`（地址已变）或 `outcome_unknown`（地址变化未确认）。观察器（`executor.NetObserver`）只做 DNS 查询与 HTTPS GET，生产策略下复用公网地址拨号守卫（拒绝回环/私网/链路本地/云元数据地址）且不跟随重定向。

### 人工核查

`ResolveIPRotationOperation` 只读：观察 `ddns_hostname`，或使用管理员给出的 `observed_ip`。它 **不会** 发送任何 POST，也不会因为核查而隐式再次换 IP。

两种情况会被拒绝，因为它们会破坏「至多一次」或产生假的成功：

- **POST 可能仍在进行**（`execution_state = dispatching` 且未超出租约）：此时另一个进程可能正处在唯一允许的 POST 中。若现在把操作判为终态，槽位会被释放，同一台机器可能被再次换 IP。必须先等租约过期（或等执行器记录结果）。
- **从未发送过 POST**（`execution_state = pending_dispatch`）：`dispatching` 标记证明请求没发出，因此地址不可能已变化。此时只能用「观察到旧地址」把它判为 `unchanged`（错误码 `execution_not_dispatched`）；若观察到的是新地址，说明这个地址变化不是本次操作造成的，核查会拒绝，需先核实真实地址再 `SetIPRotationCurrentIP`。

其余情况下：观察结果与 `previous_ip` 相同 → `unchanged`；不同 → 记录新地址并按业务 HTTPS 检查决定 `changed` 或 `service_unrecovered`。`provider_accepted` 在人工核查路径上记为 `inconclusive`（或未发送时 `skipped`），因为投递本身从未被确认；这不会掩盖「地址已变」这一事实。

## Admin API、权限与审计（T4）

`IPRotationService` 全部 RPC 挂在 `/api/grpc`，由 Connect 拦截器处理：

- **权限**：服务端在 `authInterceptor` 按查看 / 配置 / 执行三档权限边界鉴权（`ipRotationRequiredPermission`）：
  - **查看（view）**：`GetIPRotationConfig`、`GetIPRotationOperation`、`ListIPRotationOperations`（允许 `admin`、`ip_rotation_viewer`、`ip_rotation_configurator`、`ip_rotation_operator`）
  - **配置（configure）**：`UpsertIPRotationConfig`、`DeleteIPRotationConfig`、`SetIPRotationCurrentIP`（允许 `admin`、`ip_rotation_configurator`）
  - **执行（execute）**：`PreflightIPRotation`、`SubmitIPRotation`、`ResolveIPRotationOperation`（允许 `admin`、`ip_rotation_operator`）
  - 普通 `viewer`、匿名访问与公开状态页（`StatusService.GetStatusOverview`）均不授予任何 IP 轮换权限，调用任何 RPC 一律返回 `permission_denied` / `unauthenticated`。
- **生产传输策略**：写入配置（`UpsertIPRotationConfig`）与预检（`PreflightIPRotation`）在默认生产策略下拒绝 `http://` 端点以及指向回环/私网/云元数据字面量 IP 的端点或 `verify_https_url`。
- **审计**：`auditInterceptor` 记录每次调用（含被拒绝的），`resource_type = ip_rotation`，`resource_id` 优先取 `operation_id`。动作映射：`PreflightIPRotation` → `preflight`，`SubmitIPRotation` / `ResolveIPRotationOperation` → `execute`，`UpsertIPRotationConfig` / `SetIPRotationCurrentIP` → `configure`，其余 `read`。
- **不泄露**：审计与日志只使用 `IPRotationConfig.AuditMetadata()`（`server_id`、`provider_kind`、`enabled`、`revision`、`endpoint_host`、`credential_ref`、`ddns_hostname`、`rotation_group`、`verify_https_host`），不含端点 URL、业务校验 URL 或任何 Secret。
- 操作记录本身即审计：`authorization` 冻结操作者、确认人、来源、时间、操作 ID、目标与前后 IP。

## 管理界面（T5）

`front/src/components/ip-rotation-panel.tsx`，挂在 Server 详情页的「IP Rotation」页签：

- **权限与无权限态**：前端按用户角色与后端三档权限严格对齐（`canView` / `canConfigure` / `canExecute`）。无查看权限时不发起任何 `IPRotationService` 查询（避免必败报错）并直接展示与后端一致的无权限提示；仅有查看权限时展示状态与历史并隐藏配置/执行控件。
- **状态**：配置状态（未配置 / 停用 / 缺端点 / 已启用）、当前公网 IPv4 与可信度、服务商端点 host、超时、成功码、DDNS、业务 HTTPS host、验证窗口、互斥组与配置版本。
- **配置**：具配置权限的用户可编辑端点 URL、`credential_ref`、超时、成功码、`response_ip_field`、DDNS、`rotation_group`、业务 HTTPS URL（支持显式清除）、验证窗口与间隔。两个 URL 均为只写，保存后只显示 host。
- **当前 IP 确认**：具配置权限的用户录入/重新确认公网 IPv4；有进行中操作时按钮禁用。
- **发起换 IP**：先预检，展示旧 IP、目标端点、DDNS / 业务校验目标、影响说明、`confirmation_id` 与确认有效期；确认后才提交，并带 `confirmation_id`。
- **进度与历史**：进行中操作显示状态、逐项验证与「只读核查」/「标记为恢复失败」入口；历史表显示时间、状态、地址变化、逐项验证徽标、操作者 / 来源与脱敏摘要。
- **覆盖的异常**：无权限、未配置、重复提交（进行中占槽）、确认失效（提示重新预检）、结果未知（显示只读核查与标记恢复失败脱困入口）、服务未恢复（状态徽标为 destructive）。
- 敏感内容不回显：面板只使用读取接口返回的 `endpoint_host` / `verify_https_host`，从不持有 URL 或凭据。

## MCP 工具（T6）

`internal/mcpserver/ip_rotation.go`，与 Admin API 共用同一个 `executor.Service`，因此授权、验证与至多一次投递完全一致：

| 工具 | 说明 |
| --- | --- |
| `get_ip_rotation` | 脱敏配置与当前 IP |
| `list_ip_rotation_operations` | 脱敏历史 |
| `preflight_ip_rotation` | 只读预检，返回是否合格、当前 IP、验证目标与影响说明；**绝不签发** `confirmation_id` |
| `submit_ip_rotation` | 提交；**必须** 传由真实人类管理员认证会话（`source = api`）签发的 `confirmation_id` 与匹配的 `confirmed_by`，`actor` 记录为 `mcp:<token 前缀>` |
| `get_ip_rotation_operation` | 单个操作与逐项验证 |
| `resolve_ip_rotation_operation` | 只读核查，或传 `mark_recovery_failed = true` 将无法确认的 `outcome_unknown` 置为 `recovery_failed` 以释放槽位 |

**缺少有效人工授权时拒绝执行**：MCP token 不能自行授权换 IP——`preflight_ip_rotation` 不签发可执行确认，`submit_ip_rotation` 在 `confirmed_by` 为空时直接报错，且存储层 `ConsumeIPRotationConfirmation` 强制校验确认必须来自 `source = api`（真实人类管理员会话）并与 `confirmed_by` 一致。MCP 调用同样写入审计（`source = mcp`，`resource_type = ip_rotation`，操作类工具 `resource_id` 提取 `operation_id`）。

## 配置与运维

应用配置（`config.sample.yaml` 的 `ip_rotation` 段，全部可选）：

| 字段 | 默认 | 说明 |
| --- | --- | --- |
| `disabled` | `false` | 关闭执行器；API 返回 `failed_precondition` |
| `poll_interval_seconds` | 5 | 执行器轮询间隔 |
| `confirmation_ttl_seconds` | 120 | 预检确认有效期 |
| `dispatch_lease_seconds` | 120 | `dispatching` 标记的信任时长，超过后由只读核查接管 |
| `allow_insecure_http` | `false` | 仅本地模拟：允许 `http://` 端点 |
| `allow_private_destinations` | `false` | 仅本地模拟：允许回环/内网端点 |

凭据来自环境变量：`credential_ref: tw1-token` → `NEOLINE_IP_ROTATION_CREDENTIAL_TW1_TOKEN`。未设置时预检报告 `credential_unavailable`，执行时以 `failed` + `credential_unavailable` 结束且不发请求。

### 上线检查

1. 同一服务器只有一个执行入口。若一台物理机在 neo-line 里配了多个逻辑入口（例如 TW1 与 VN1 指向同一台机器），必须给它们配置 **相同的 `rotation_group`**，否则数据库层的槽位互斥不会覆盖它们。上线前须另行确认这一点。
2. `credential_ref` 对应的环境变量已在部署环境中设置。
3. 端点 URL 合规（https、不带 userinfo / query / fragment / token 形 path）；不合规的遗留配置在启动时会被清理并停用。
4. 需要区分「地址已变」与「业务已恢复」时，配置 `ddns_hostname` 与 `verify_https_url`；两者都不配置时，验证只剩「地址变化」，成功判定会相应变宽。

### 故障恢复

| 现象 | 处置 |
| --- | --- |
| 操作停在 `accepted` / `dispatching` 很久 | 执行器会按租约转入 `verifying` 持续只读观测；若仍未确认变化则超窗转 `outcome_unknown`；无 `ddns_hostname` 时用 `ResolveIPRotationOperation` 给出 `observed_ip` 或传 `mark_recovery_failed=true` |
| `outcome_unknown` 长期未解决 | 先人工确认服务器真实公网 IPv4，再用 `ResolveIPRotationOperation` 填入 `observed_ip` 核查；若实在无法确认本次是否生效，先调用 `ResolveIPRotationOperation(mark_recovery_failed=true)`（或在界面点击「标记为恢复失败」）将操作置为 `recovery_failed` 以释放槽位（当前 IP 保持 `unverified`），再核实服务器真实公网地址并调用 `SetIPRotationCurrentIP` 重新确认后方可发起新操作 |
| `service_unrecovered` | 地址已变、业务未恢复；修复 DDNS 或证书后，用 `SetIPRotationCurrentIP` 确认新地址，再发起新的换 IP（如仍需要） |
| 当前 IP 为 `unverified` | 任何新换 IP 都会被拒绝；先核实并 `SetIPRotationCurrentIP` |
| 预检报 `credential_unavailable` | 检查环境变量是否设置、引用名是否拼写正确 |
| 预检报 `operation_in_flight` | 同槽位（含同 `rotation_group` 的其他入口）有进行中操作，等它结束或先解决它 |

## 测试与验证

```bash
# 单元测试（不需要数据库）
go test ./internal/iprotation/... -race

# 集成测试（需要一次性 MongoDB；未设置时跳过）
NEOLINE_TEST_MONGO_URI=mongodb://127.0.0.1:27017 go test ./internal/store -run IPRotation -race -count=1
NEOLINE_TEST_MONGO_URI=mongodb://127.0.0.1:27017 go test ./internal/store -run TestRotation -race -count=1

# 全量
go test ./... -race
go build ./...
go vet ./...
gofmt -l .
buf lint
buf generate            # 重新生成后工作区应无差异
buf breaking --against '.git#branch=main'

# 前端
cd front && pnpm install --frozen-lockfile && pnpm build
```

覆盖范围：

- `internal/iprotation/executor`（内存 fake，无网络）：确认必需、确认一次性、配置版本变更拒绝、幂等重放与冲突、**并发 8 个副本只发一次 POST**、执行前预检变化（版本/启用/地址/不可读）全部拒发、Provider 未变化不算成功、结果不明占槽且不重发、DDNS 延迟后成功、DDNS 永不收敛 → `service_unrecovered`、业务 HTTPS 失败 → `service_unrecovered`、**崩溃后的 `dispatching` 由观测解决且不重发**、无可观测目标时保持阻塞、人工核查不重发、跨 Server 隔离、摘要不含 Secret、MCP 记录确认人、影响说明完整。
- `internal/store` 集成（真实 MongoDB + 本地 `httptest` 模拟供应商 + 虚构地址）：端到端一次 POST 与 `changed`、多副本并发只发一次、结果不明阻塞、Secret 不落库、跨节点隔离与 `rotation_group` 互斥、DDNS 延迟后成功、业务 HTTPS 失败 → `service_unrecovered`、崩溃恢复不重发、配置版本变更使确认失效、**运行中补加 `rotation_group` 后同机另一个入口被阻止**。
- 回归用例（针对评审发现的边界）：`dispatching` 期间拒绝人工核查（防止槽位在 POST 仍在进行时被释放）、从未发送的操作不能判为 `changed`、失败的 `provider_accepted` 不会被提升为通过、缺失验证截止时间仍会终止、提交时的确认人必须与预检确认人一致。
- `internal/connectapi`：整个 `IPRotationService` 对 viewer 返回 `permission_denied`、匿名返回 `unauthenticated`；未接执行器时 `failed_precondition`；配置读取消息不含只写 URL；配置写入忽略只读字段。

**限制**：集成测试需要外部 MongoDB，CI 的 `go test ./...` 未设置 `NEOLINE_TEST_MONGO_URI` 时会跳过，因此交付验收时须显式运行上面的集成命令并确认输出为 `ok`（不是 `SKIP`）。所有测试只使用本地模拟供应商与文档保留网段，不访问真实供应商或生产节点。
