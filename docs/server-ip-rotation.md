# Server IP 轮换 — 数据模型与契约

本文档描述 **手动更换 Server 公网 IPv4** 能力的基础契约（T1）：数据模型、状态机、Protobuf 接口、存储约束与脱敏规则。T1 只定义并验证契约；T2 在此基础上增加共用的 HTTP POST Provider 与凭据保护（见 [HTTP POST Provider](#http-post-provider-与凭据保护t2)）。仍不包含 `IPRotationService` 的服务端处理器、异步执行与恢复、前端页面，也不连接任何真实供应商。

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
| `IPRotationOperation` | 一次轮换尝试的脱敏历史，含授权快照 | `ip_rotation_operations` |

三个 collection 都以 `server_id` 关联，**不** 写入通用 `servers` 文档；通用 `Server` 与配置导入导出（`DataService`）不包含任何轮换配置或 Secret。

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

## 后续阶段

后续阶段（`IPRotationService` 处理器与审计、异步执行与结果不明的恢复、前端界面）都应复用本阶段的类型与约束，而不是另建状态定义。
