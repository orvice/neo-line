# 功能说明

neo-line 是一个面向 server 状态监控的项目。核心关注点是：

- 记录 server 是否可用、是否异常、异常原因是什么。
- 对 server 暴露的端口进行探测。
- 支持基础 TCP 端口探测、URL 探测，以及 TLS Port 探测。
- 根据探测结果聚合出 server 的整体健康状态。

本文档用于记录当前已实现功能、规划功能以及后续开发方向。

## 状态说明

- **已实现** — 当前代码中已经可用
- **规划中** — 已明确为目标功能，但尚未实现
- **未来增强** — 可能在后续版本中支持

## 已实现功能

### 应用骨架

**状态：** 已实现

项目已经初始化为一个基于 Butterfly 应用框架的 Go 服务。

当前信息：

- Module：`github.com/orvice/neo-line`
- 应用框架：`butterfly.orx.me/core/app`
- HTTP Router：`github.com/gin-gonic/gin`
- 入口文件：`cmd/server/main.go`

### Ping 测试接口

**状态：** 已实现

项目提供了一个基础接口，用于验证 HTTP 服务是否正常运行。

```http
GET /ping
```

示例响应：

```json
{
  "message": "pong"
}
```

该接口可用于本地开发、部署后 smoke test 或基础存活检查。

### Butterfly Runtime 基础能力

**状态：** 通过框架基础能力已具备

当调用 `application.Run()` 时，Butterfly runtime 会提供以下基础能力：

- 应用配置加载
- 日志初始化
- Prometheus metrics 初始化
- OpenTelemetry tracing 初始化
- HTTP 服务生命周期管理
- 初始化和退出清理 hooks

这些能力由框架提供。neo-line 自身的 server 状态监控和端口探测逻辑后续将在此基础上实现。

## 配置来源

### MongoDB 配置中心

**状态：** 已实现（初始 API 读写能力）

neo-line 的监控业务配置统一从 MongoDB 读取。Server、monitor、探测参数、阈值、启用状态和告警策略都以 MongoDB 中的数据为准。

当前实现：

- 服务启动时由 Butterfly 读取 `store.mongo.<key>.uri` 并初始化 MongoDB client；应用默认使用 `store.mongo.primary`。
- 通过应用配置 `mongo.database` 指定数据库，默认 `neo_line`。
- Server API 会读写 `servers` collection，并支持 `sort_order` 排序字段。
- Monitor API 会读写 `monitors` collection。
- Monitor group API 会读写 `monitor_groups` collection。
- Check result 查询会读取 `monitor_results` collection。
- Server event 查询和状态聚合事件会读写 `server_events` collection。
- Connect API 与 MCP tool 调用会写入 `audit_logs` collection，用于操作审计。
- 审计日志查询通过 `AuditLogService.ListAuditLogs` 和 Web 控制台「审计」页面读取 `audit_logs` collection。

原则：

- MongoDB 是监控业务配置的唯一权威来源。
- 不使用本地 YAML、JSON 或静态文件作为 server / monitor 配置来源。
- API 创建、更新或删除配置时，应写入 MongoDB。
- 调度器和探测 worker 应从 MongoDB 读取已启用的 server 和 monitor。
- 配置变更后，运行中的探测任务需要能够刷新配置。
- 只有连接 MongoDB 所需的最小 bootstrap 信息可以来自运行环境或 Butterfly 应用配置。

### 操作审计日志

**状态：** 已实现

neo-line 会为 Connect API 和 MCP tool 调用记录操作日志：

- 运行日志：通过 `slog` 输出，包含来源、动作、资源类型、资源 ID、状态、耗时等字段。
- 持久化日志：写入 MongoDB `audit_logs` collection。审计写入失败只记录错误日志，不阻塞原 API 或 MCP 操作。
- Connect API：统一挂载在 `/api/grpc`，覆盖公开读接口与 Admin 写接口。已登录 Admin 请求会记录 `actor_id` 与 `actor_email`。审计拦截器位于鉴权拦截器外层，因此被鉴权拒绝（401/403）的请求同样会留下审计记录。
- MCP：覆盖所有 MCP tools，记录 tool 名、token 前缀、token 来源、资源类型、资源 ID（异步 SSH 任务工具优先记录 `job_id`）、成功/失败与耗时。`ssh_exec`、`ssh_exec_start` 等带命令的工具会把命令内容（截断至 500 字符）记录到 `metadata.command`，SSH 工具的 `resource_type` 为 `ssh`。
- 敏感信息：不会记录 Authorization header、MCP token 明文、登录密码、MCP token 创建接口返回的一次性 secret、通知通道 secret 等完整请求/响应体。
- 查询入口：Admin 可通过 Connect API `AuditLogService.ListAuditLogs` 或 Web 控制台「审计」页面查询日志，支持 `source`、`action`、`resource_type`、`resource_id`、`actor_email`、`token_prefix`、`success`、`start_time`、`end_time`、`page_size`、`page_token` 过滤与分页。

`audit_logs` 字段：

- `id`：审计记录 ID，格式 `aud_<uuid>`。
- `source`：来源，`api` 或 `mcp`。
- `actor_id` / `actor_email`：API 登录用户信息；公开接口和 MCP 可能为空。
- `token_prefix`：MCP token 前缀，仅用于识别调用方，不含完整 token。
- `action`：API 为 `read` / `create` / `update` / `delete`，MCP 为 tool 名。
- `resource_type` / `resource_id`：被操作资源类型与 ID。
- `method` / `path` / `status_code`：Connect API 请求信息。
- `success` / `error`：操作是否成功及错误摘要。
- `duration_ms`：操作耗时。
- `remote_ip` / `user_agent`：Connect API 请求来源信息。
- `metadata`：扩展字段，例如 MCP token 来源。
- `occurred_at`：操作发生时间。

初始需要从 MongoDB 读取的配置：

- Server metadata
- Monitor 配置
- Monitor 启用 / 禁用状态
- 探测间隔
- 超时时间
- 重试次数
- URL 探测参数
- TLS Port 探测参数
- TLS 校验模式
- SNI name
- Warning / Critical 阈值

## 核心目标

### Server 状态监控

**状态：** 已实现（调度器周期探测并聚合健康状态）

Server 是 neo-line 的主要被监控对象。系统需要持续回答以下问题：

- 这台 server 当前是否可用？
- 哪些端口或 endpoint 正常？
- 哪些端口或 endpoint 异常？
- 异常发生在哪一层：DNS、TCP、TLS 还是 HTTP？
- 最近一次探测是什么时间，结果是什么，耗时是多少？

Server 可能状态：

- `Healthy`：所有启用的探测项均正常。
- `Warning`：存在需要关注的问题，例如 TLS 证书即将过期。
- `Critical`：存在严重风险，例如证书临近过期或探测连续失败但尚未确认 down。
- `Down`：关键端口不可达、URL 不可用，或 TLS Port 握手失败。
- `Unknown`：尚无有效探测结果，或 server 未启用任何探测项。

Server 状态应由其启用的 monitors 聚合得出。默认聚合规则建议使用最严重状态作为 server 状态：

```text
Down > Critical > Warning > Unknown > Healthy
```

### Server 管理

**状态：** 已实现（基础 CRUD 与健康查询 API）

支持添加和管理需要被监控的 server。Server 配置存储在 MongoDB 中，运行时从 MongoDB 读取。

规划字段：

- Server ID
- 显示名称
- Hostname 或 IP 地址
- 环境，例如 production、staging
- 区域或数据中心
- Tags
- 启用 / 禁用状态
- 当前健康状态
- 最近一次状态变化时间
- 最近一次探测时间

每台 server 可以关联多个 monitor。一个 monitor 对应一个具体端口或 endpoint 探测。

## Server IP 轮换

**状态：** 已实现（T1–T6）：数据模型与契约、HTTP POST Provider、异步执行与恢复、Admin API、管理界面、MCP 工具与文档

支持对单台 Server 手动更换公网 IPv4（首版仅 TW1、VN1，共用 HTTP POST Provider，各自独立配置）。**不** 支持自动触发，也不接 Grafana、CloudSigma 或通用工作流。

用户目标：管理员在 Server 详情页发起一次 **经确认** 的换 IP，查看真实进度、结果和脱敏历史，并且能区分「服务商已受理」「公网 IP 已变化」「业务已恢复」。同一台物理服务器的多个逻辑入口不会重复触发。

已落地：

- `IPRotationService` Protobuf 契约（配置、预检、提交、进度、历史、人工核查）与 Go / TypeScript 绑定；全部 RPC 仅 Admin 可调用
- MongoDB collection：`ip_rotation_configs`（只存合规端点与 `credential_ref`）、`ip_rotation_states`（当前 IP 及可信度）、`ip_rotation_operations`（脱敏历史、授权快照与逐项验证）、`ip_rotation_confirmations`（短期、一次性确认，TTL 索引自动过期）
- 操作状态：`accepted`、`changed`、`unchanged`、`failed`、`service_unrecovered`、`outcome_unknown`、`recovery_failed`。只有 `changed` 表示 **成功**；HTTP 2xx 仅是「服务商已受理」
- 存储约束：幂等键按 Server 唯一；每个 **轮换槽位**（Server，或同一 `rotation_group` 的全部逻辑入口）同时最多一个进行中操作
- 异步执行（`internal/iprotation/executor`）：发送前以 compare-and-set 持久化执行意图（`pending_dispatch → dispatching`），因此并发提交、重复点击、多副本与租约接管都不会产生第二次 POST；崩溃或超时后只做只读核查，禁止重发，未解除不确定状态前阻止新操作
- 验证可重试、换 IP 请求不可重试：分别记录「服务商受理」「公网 IP 变化」「DDNS 收敛」「业务 HTTPS/TLS 恢复」，全部通过才报告 `changed`；地址已变但验证未通过则为 `service_unrecovered`
- 脱敏：读取接口不返回端点 URL 或业务校验 URL；MongoDB 不保存内联凭据或带授权的 URL（[ADR-0006](./adr/0006-ip-rotation-no-authorization-in-mongodb.md)）；操作历史、审计元数据不含端点、凭据、请求体或原始响应
- HTTP POST Provider（`internal/iprotation/httppost`）：两台 Server 共用实现、各自独立绑定；只按已存配置构造，调用方不能传入 URL
  - 默认策略：仅 `https`、TLS 1.2+ 且始终校验证书；拒绝回环、内网、链路本地、CGNAT 等目的地址（在拨号时按解析后的 IP 检查）；不跟随重定向；不使用代理
  - 超时默认 15 秒（1–60 秒）、响应最多读取 64 KiB；每次 `Submit` 只发送 **一次** POST，不重试，连接建立后的任何失败一律视为 `outcome_unknown`
  - 凭据 **只** 能以 `credential_ref`（环境变量 `NEOLINE_IP_ROTATION_CREDENTIAL_<REF>`）引用；内联凭据被拒绝，含 userinfo / query / fragment / token 形 path 的端点被拒绝；启动时清理遗留的内联凭据与带授权的端点；端点与凭据在日志、错误、JSON、`fmt` 输出中一律显示为 `[redacted]`
- 管理界面：Server 详情页新增「IP Rotation」页签，展示配置状态、当前 IP、进度、逐项验证与历史；提交前展示目标端点、旧 IP 与验证要求；覆盖无权限、未配置、重复提交、确认失效、结果未知与服务未恢复
- MCP 工具：`get_ip_rotation`、`list_ip_rotation_operations`、`preflight_ip_rotation`、`submit_ip_rotation`、`get_ip_rotation_operation`、`resolve_ip_rotation_operation`。与 Admin API 共用同一授权与验证逻辑；`preflight_ip_rotation` / `submit_ip_rotation` 必须给出确认换 IP 的 **人类管理员**（`confirmed_by`），MCP token 不能自行授权

详见 [Server IP 轮换 — 契约、执行与运维](./server-ip-rotation.md)。

## 自动化策略与审批（Grafana 告警驱动）

**状态：** 进行中：T1（领域模型、MongoDB 持久化与 Protobuf 契约）、T2（策略评估引擎、护栏校验、预演与解耦异步消费管道）、T3（Admin Connect API、审批操作、权限审计、MCP 只读对齐与运行时装配）与 T4（端到端验收矩阵）已实现；中文运维文档与 ADR 在 T5 交付

目标是把可信的 Grafana 告警事件关联到按 Server 配置的策略，并复用既有 IP Rotation 执行入口，使「收到告警」到「换 IP」之间有可审计、可暂停、可人工拦截的显式路径。Webhook 接收器保持与执行解耦：接收链路只落库，任何动作都由独立的后台消费者发起，绝不在 HTTP 请求里调用 Provider。

已落地（T1 契约层）：

- 领域包 `internal/iprotation/policy`：四种模式 `disabled`（默认）/ `notify_only` / `require_approval` / `automatic`；**无策略文档等价于 disabled**，TW1 / VN1 / PH1 默认关闭
- 告警白名单匹配（`alert_names` / `rule_uids` / `match_labels`）：**空规则集永不匹配**（fail-closed），已配置类别必须全部命中
- 护栏默认值：`max_event_age_seconds` 默认 **300**（60–3600）、`approval_ttl_seconds` 默认 **900**（60–86400）；可选 `require_ip_tracker_healthy` 默认关闭
- 暂停：单机暂停是策略字段（暂停不丢失 mode 与匹配规则，恢复后行为完全一致）+ 独立单文档 **全局紧急暂停**
- 显式自动授权（`AutoAuthorization`）：独立存储、绑定 `IPRotationConfig.revision`、可选过期时间，与 `mode=automatic` **正交**；撤销后立即 fail-closed 阻断执行，且不影响已配告警匹配规则；状态为派生值，配置变更即失配
- 审批单状态机 `pending → approved | rejected | expired | cancelled`，终态不可逆；创建时冻结配置版本、期望 IP 与脱敏摘要；到期未裁决在读取时 CAS 落为 `expired`
- 周期去重键 **`(server_id, episode_id)`**，以唯一索引作为数据库层权威防线，保证同一告警生命周期至多一次决策/审批/执行
- 脱敏决策审计：只存白名单字段，摘要与原因强制经 `iprotation.RedactSummary`，绝不保存原始告警体、凭据或端点 URL
- `IPRotationTrigger` 追加 `AUTOMATIC`(2) / `APPROVAL`(3) 与授权快照的只追加溯源字段；手动路径语义完全不变，自动化共享同一槽位互斥、幂等与当前 IP 检查
- MongoDB 新增 6 个独立集合与索引（策略、全局暂停、自动授权、审批、周期占坑、决策），启动时幂等创建；删除 `NotifyGroup` 级联 `$pull` 策略引用
- Protobuf：`proto/neoline/v1/ip_rotation_policy.proto` 与 `IPRotationPolicyService`（含只读预演 `DryRunIPRotationPolicy`），受 `buf breaking` 约束全部为新增

已落地（T2 评估引擎，`internal/iprotation/policy/automation`）：

- **与 Webhook 接收器彻底解耦**：接收器（`internal/grafanawebhook`）未被修改，落库后即返回；独立后台 `Consumer` 按游标扫描已落库事件。`WakeupSink` 仅发送非阻塞 wakeup 信号，永不返回错误、永不执行动作；信号合并，突发投递不堆积。游标是性能提示，权威防线是周期唯一占坑，因此游标争用/回退只会重复扫描（no-op），绝不重复动作
- **统一护栏管道**：固定顺序六段（事件可操作性 → 周期仍 firing 且同机无断采 → 事件未超期 → 策略启用/暂停/白名单命中 → 轮换基础设施就绪含槽位互斥与 `outcome_unknown` 锁 → 模式授权），任一项失败即 fail-closed 并写入稳定 `reason_code` 的脱敏决策
- **预演（Dry-Run）**：与实时评估**完全相同**的管道，零副作用（不占坑、不建审批单/操作、不发通知、不写决策、不触达 Provider）
- **至多一次**：所有 acting 路径先占坑再动作；重复评估返回 `deduplicated`；动作失败退还占坑，避免瞬时故障永久消耗生命周期唯一动作
- **已恢复告警自动清理**：`resolved` 到达时把该周期的 `pending` 审批单 CAS 置为 `cancelled` 并记录 `episode_resolved` 审计，绝不覆盖已发生的人工裁决
- **审批执行服务**：`Approve` 依次「重查全部护栏 → CAS 消费审批单 → 写操作」，失败用专用退回把审批单还原为 pending，杜绝「已批准但从未执行」的孤儿状态；`Reject` 不做重查（拒绝永远安全）
- **发前二次重查（TOCTOU 闭合）**：`executor` 新增可选 `AutomationGuard`，在领取 dispatch 标记之前重查暂停/授权/策略版本/周期活动/断采/事件超期；拦截时以 `automation_blocked` 结束且从未进入 `DISPATCHING`（槽位释放）。**nil guard 为 fail-closed**；手动路径完全不经过该护栏
- **通知**：复用 `NotifyGroup` + `notify.Notifier`，载荷仅含标识与脱敏摘要；投递尽力而为，失败不回滚决策
- 新增 `IP_ROTATION_ERROR_CODE_AUTOMATION_BLOCKED(16)`、`IP_ROTATION_POLICY_REASON_CODE_AUTOMATION_ABORTED(25)` 与消费器游标集合 `ip_rotation_policy_consumer_cursor`

已落地（T3 Admin API、审批操作与 MCP 对齐）：

- **Connect Admin RPC**（`internal/connectapi/ip_rotation_policy_service.go`）：按冻结 Proto 实现全部 18 个 RPC。审批通过/拒绝只做鉴权与地址一致性校验，随后**委托** `automation.ApprovalService.Approve/Reject`，因此护栏重查顺序与 CAS 消费只有一处实现
- **D5 权限矩阵**（`interceptors.go`，fail-closed 默认 `admin`）：`view` 读策略/全局暂停/审批/决策与只读预演；`configure` 策略 Upsert/Delete 与单机暂停；`execute` 审批通过/拒绝；**`admin` 专属**授予/撤销自动授权与全局紧急暂停。匿名 `401`、普通 `viewer` `403`、公开状态页零暴露；放行与被拒调用全部落审计且脱敏，动作词区分 `grant`/`revoke`/`pause`/`execute`/`preflight`
- **MCP 只读与零绕过**：新增 `get_ip_rotation_policy`、`get_ip_rotation_auto_authorization`、`list_ip_rotation_approvals`、`list_ip_rotation_policy_decisions`、`simulate_ip_rotation_policy`（均走 `addAuditedTool`，未接线时不注册）。工具拿到的是**没有任何写方法**的只读投影类型，写策略/授授权/批审批在类型上不可达。**回归断言**：即便某 Server 已配 `mode=automatic` 且存在有效自动授权，旧 `submit_ip_rotation` 缺少人类 `confirmed_by` 时依然被拒绝且零操作，旧 `preflight_ip_rotation` 依然不签发 `confirmation_id`
- **运行时装配**（`cmd/server/main.go`、`config.sample.yaml`）：启动补齐 `EnsureIPRotationPolicyCursorIndexes`；用晚绑定 `AutomationGuardSlot` 把 T2 的发前重查注入执行器（未填充前 fail-closed）；用晚绑定 `WakeupSinkSlot` 给 Grafana 接收端挂非阻塞唤醒信号（永不返回错误、未填充为 no-op）；新增 `ip_rotation_policy.disabled` 开关（关闭时 Connect 全部 `failed_precondition`、MCP 不注册、不启消费器）；停机顺序为**先停消费器 → 再等执行器在途 POST → 最后关 MongoDB**
- **`DataService` 回归**：导出文档 schema 无任何策略/授权/暂停/审批字段（递归字段名断言），携带自动化键的导入文档不会被静默接受

详见 [自动化策略与审批 — 领域模型、存储与契约](./ip-rotation-automation-policy.md)。

## CloudSigma Clark 只读接入与 PH1 预检

**状态：** 已实现：只读客户端、PH1 预检引擎、受控本地绑定配置、Admin API 与 MCP 工具

在不改动实例的前提下识别 CloudSigma Clark 公网 IPv4 的分配模式、绑定、订阅与可恢复条件，为后续换 IP 流程提供 **只读** 前置结论。**不** 购买、不停机、不改网卡、不释放 IP、不自动换 IP，也 **不** 修改 V1 换 IP 契约。

已落地：

- 受保护凭据引用（D2）：绑定只保存命名 `credential_ref`，运行时从 `NEOLINE_CLOUDSIGMA_<REF>_EMAIL` / `_PASSWORD` 解析；未注册、空引用、明文凭据与任意 URL 一律拒绝；凭据不进入 JSON、日志或错误
- 区域与端点白名单（D3）：仅 Clark（`crk` → `https://crk.cloudsigma.com/api/2.0/`）。基础只读 `servers/{uuid}/`、`ips/detail/`、按需 `ips/{ip}/`；`drives/{uuid}/` 与 `subscriptions/{id}/` 仅在资源归属目标实例时按需只读，无法确认标 `unknown` 且不扩大权限
- 双层防写护栏：构造层只生成白名单 `GET`，传输层 `RoundTripper` 独立复核；拒绝重定向、请求体、非白名单查询参数与外站主机
- PH1 预检结论（D4）：**唯一** 允许 `change_allowed = true` 的是「身份与归属完整核实 + 确认无临时盘依赖 + `ip_v4_conf.conf == dhcp` + 无订阅冲突」的候选。`static`（含经 DHCP 下发）、`manual`、`unbound`、身份不符、存在或无法排除临时盘、`unauthorized`、不完整或未知一律 `false`，并输出 **「候选不是执行授权，也不保证获得新 IP」**
- 分配模式只取云端 `ip_v4_conf.conf`，**禁止** 从来宾系统 DHCP 迹象推断；本地介质（`local_nvme` 等）优先于 `is_ephemeral` 标志，避免把自相矛盾的数据读成「可安全停机」
- 受控本地绑定配置：`config.yaml` 的 `cloudsigma.bindings_path`，**默认关闭**，不写入 MongoDB；严格解码拒绝明文凭据字段、自定义 URL、重复 `server_id`、非 `crk` 区域、空/未注册 `credential_ref`
- Admin API（仅管理员，严格 `GET`）：`/api/admin/cloudsigma/servers/:server_id`、`.../ip`、`.../precheck`。未认证 401、非管理员 403、非 GET 405、未绑定 404（均不触发上游请求）
- MCP 工具：`get_cloudsigma_server`、`get_cloudsigma_ip_info`、`precheck_cloudsigma_ip_rotation`。入参仅 `server_id`；handler 层显式拒绝匿名上下文，即使 `MCP_ALLOW_ANONYMOUS=true` 也不能绕过
- 脱敏与审计：响应丢弃 `vnc_password`、`meta`、`owner` 等字段；审计 `resource_type: "cloudsigma"`，不含凭据或上游原始响应

详见 [CloudSigma Clark 只读接入与 PH1 预检](./cloudsigma-readonly-preflight.md)。

## 端口探测

### Monitor 通用模型

**状态：** 已实现（基础 CRUD 与结果查询 API）

Monitor 用于描述 neo-line 需要探测的目标，以及如何判断探测结果。Monitor 配置存储在 MongoDB 中，运行时从 MongoDB 读取。

通用字段：

- Monitor ID
- Server ID
- 监控名称
- 监控类型：`tcp`、`url`、`tls_port`
- 目标地址：host / IP / URL
- 目标端口，URL 探测可从 URL scheme 推导默认端口
- 检查间隔
- 超时时间
- 重试次数
- 启用 / 禁用状态
- Warning / Critical 阈值

TCP 和 TLS Port monitor 的 `host` 可以留空。运行时探测会使用所属 server 的 `host` 作为目标地址；如果 monitor 自己配置了 `host`，则以 monitor 的值为准。

TLS Port 的规范类型是 `tls_port`。运行时兼容历史 MongoDB 文档中的 `tls` 和 `tls_certificate`，并按 TLS Port 探测读取证书；新建配置仍应写入 `tls_port`。

每次探测都应该生成一条检查结果。结果字段建议包括：

- Server ID
- Monitor ID
- 状态：`Healthy`、`Warning`、`Critical`、`Down`、`Unknown`
- 开始时间
- 结束时间
- 探测耗时
- 错误阶段：`none`、`dns`、`tcp`、`tls`、`http`、`timeout`（`none` 表示探测成功）
- 错误信息
- 远端地址
- 端口

### TCP 端口探测

**状态：** 已实现

TCP 端口探测用于判断 server 上的某个端口是否可以建立 TCP 连接。

预期行为：

- 对配置的 host 和 port 发起 TCP 连接。
- 如果 monitor 未配置 host，则使用所属 server 的 host。
- 在超时时间内连接成功，则 monitor 为 `Healthy`。
- 连接失败、连接超时、连接被拒绝或网络不可达，则 monitor 为 `Down`。
- 记录连接耗时和错误原因。

典型目标端口：

- SSH：`22`
- HTTP：`80`
- HTTPS：`443`
- 自定义业务服务端口

TCP 探测只判断端口连通性，不判断应用协议响应是否正确。HTTP 和 HTTPS endpoint 应统一使用 URL 探测；只需要验证 TLS 握手和证书状态时使用 TLS Port 探测。

### URL 探测

**状态：** 已实现

URL 探测用于检查 HTTP 或 HTTPS endpoint 是否可访问，并判断响应是否符合预期。

预期行为：

- 向配置的 URL 发起请求，URL scheme 可以是 `http` 或 `https`。
- 支持配置 method、path、headers、期望状态码。
- 对 `https` URL 执行 TLS 握手和证书校验。
- 记录 DNS 解析耗时、TCP 连接耗时、TLS 握手耗时、总请求耗时、响应状态码和错误信息。
- 当 endpoint 不可访问、请求超时或返回非预期状态码时，monitor 标记为 `Down`。

MongoDB 配置字段：

- URL，例如 `http://example.com/health` 或 `https://example.com/health`
- Method，默认 `GET`
- Headers
- 期望状态码表达式，字符串类型，支持逗号分隔的单个状态码与闭区间范围，例如 `"200-299,301,302"`，默认 `200`
- Timeout
- TLS 校验模式，仅适用于 `https` URL
- 自定义 SNI name，仅适用于 `https` URL

健康条件：

- DNS 解析成功。
- TCP 连接成功。
- 如果 URL scheme 是 `https`，TLS 握手成功。
- 如果 URL scheme 是 `https` 且 TLS 校验开启，证书校验成功。
- 请求在超时时间内完成。
- HTTP 状态码匹配期望状态码。

异常条件：

- DNS 解析失败。
- TCP 连接失败。
- TLS 握手失败。
- 证书校验失败。
- 请求超时。
- HTTP 状态码不符合预期。
- 响应无效。

### TLS Port 探测

**状态：** 已实现

TLS Port 探测用于检查 server 的某个 TLS 端口是否可以完成 TLS 握手，并记录证书状态。

该探测不发送 HTTP 请求，也不判断 HTTP 状态码。它适用于只需要验证 TLS 层是否正常的服务，例如 HTTPS 端口、TLS 代理、LDAPS、SMTPS 或其他基于 TLS 的自定义服务。

预期行为：

- 对配置的 host 和 port 发起 TCP 连接。
- 如果 monitor 未配置 host，则使用所属 server 的 host。
- 建立 TCP 连接后执行 TLS 握手。
- 支持证书校验。
- 支持自定义 SNI name。
- 读取 peer certificate。
- 记录 DNS、TCP、TLS 各阶段结果和耗时。
- 当 DNS、TCP、TLS 或证书校验失败时，monitor 标记为 `Down`。

MongoDB 配置字段：

- Host 或 IP
- Port，默认 `443`
- Timeout
- TLS 校验模式
- 自定义 SNI name
- 证书过期 Warning 阈值
- 证书过期 Critical 阈值

健康条件：

- DNS 解析成功。
- TCP 连接成功。
- TLS 握手成功。
- 当 TLS 校验开启时，证书校验成功。
- 证书未过期，且不在 Warning / Critical 阈值内。

异常条件：

- DNS 解析失败。
- TCP 连接失败。
- TLS 握手失败。
- 证书校验失败。
- 证书已经过期或尚未生效。
- 证书临近过期。

### 自定义 SNI Name

**状态：** 已实现

URL 探测和 TLS Port 探测都支持设置自定义 SNI name，并在 TLS 握手阶段使用该名称。

该能力适用于以下场景：

- 通过 IP 地址探测 TLS 服务，但证书签发给域名。
- 探测 ingress 或 load balancer，并且后端路由依赖 SNI。
- 探测内部 TLS 服务，该服务要求指定 TLS server name。

预期行为：

- 如果配置了 `sni_name`，则使用它作为 TLS `ServerName`。
- 如果没有配置 `sni_name`，且 host 是域名，则默认使用 host 作为 TLS `ServerName`。
- 如果没有配置 `sni_name`，且 host 是 IP，则证书 hostname 校验可能失败，除非证书包含该 IP 或关闭 TLS 校验。
- 检查结果中需要记录 SNI 相关 TLS 错误。

### TLS 证书状态

**状态：** 已实现

TLS Port 探测需要记录证书状态。HTTPS URL 探测也可以记录证书状态，但证书状态的主模型应归属于 TLS Port 探测。

预期行为：

- 在 TLS 握手阶段获取 peer certificate。
- 记录证书 subject、issuer、DNS names、serial number、`not_before`、`not_after`。
- 计算证书剩余有效天数。
- 将最近一次证书信息写回 monitor 的 `certificate` 字段作为当前快照，前端在服务器的监控项列表和监控详情页展示证书到期时间与剩余天数。
- 证书临近过期时进入 `Warning` 或 `Critical` 状态。
- 证书已过期、尚未生效或 TLS 握手失败时，monitor 标记为 `Down`。

初始阈值建议：

- Warning：证书将在 21 天内过期。
- Critical：证书将在 7 天内过期。
- Down：证书已经过期、尚未生效，或 TLS 握手失败。

证书检查必须遵循配置的自定义 SNI name，因为同一个 IP 和端口可能会根据 SNI 返回不同证书。

## 探测调度

**状态：** 已实现

调度器负责周期性地执行已启用的 monitor，并将结果写回 MongoDB。

运行行为：

- 调度器每 `5s` 进行一次 reconcile，从 MongoDB 重新读取 `enabled = true` 的 server 及其 `enabled = true` 的 monitor，因此配置变更无需重启即可生效。
- 每个 monitor 按各自的 `interval_seconds` 判断是否到期，到期才会触发探测。
- 同一时刻最多并发执行 `32` 个探测，且同一个 monitor 不会重叠执行。
- 单次探测在 `timeout_seconds` 内完成；失败（`Down`）时会在一次探测调用内最多重试 `retries` 次，任意一次成功或得到 `Warning` / `Critical` 这类确定结果即提前结束。
- 探测完成后写入 `monitor_results`，更新 monitor 的当前状态与 `last_check_at`，并重新聚合所属 server 的健康状态，状态变化时写入 `server_events`。

调度器在应用启动时通过 Butterfly `InitFunc` 拉起，在退出时通过 `TeardownFunc` 停止。停止时调度器先停止派发新探测，再等待所有 in-flight 探测 goroutine 结束（`TeardownFunc` 中以 15s 为上限）后才关闭 MongoDB 连接，避免探测在写入过程中被强制截断或写到已关闭的连接。

## Prometheus 监控指标

**状态：** 已实现

neo-line 在 Butterfly 框架自动暴露的 Prometheus registry 上注册自身业务指标。框架默认在专用端口 `2223` 上暴露 `/metrics`，可通过 `curl http://localhost:2223/metrics` 抓取。

调度器在每次 reconcile 和每次探测完成时更新以下指标：

- `neoline_probe_total{kind,status}`：探测执行总数，按 monitor 类型和结果状态计数。
- `neoline_probe_duration_seconds{kind}`：探测耗时直方图（秒），按 monitor 类型区分。
- `neoline_probe_errors_total{kind,stage}`：探测失败计数，按类型和失败阶段（`dns` / `tcp` / `tls` / `http` / `timeout`）区分。
- `neoline_monitor_status_changes_total{kind,previous_status,status}`：monitor 状态切换计数。
- `neoline_monitor_status{monitor_id,server_id,kind}`：每个 monitor 的当前健康状态（数值编码：`0=Unknown`、`1=Healthy`、`2=Warning`、`3=Critical`、`4=Down`）。
- `neoline_certificate_days_remaining{monitor_id,server_id}`：观测到 TLS 证书时，距离过期的剩余天数。
- `neoline_monitor_info{server_id,monitor_id,server_name,monitor_name,server_environment,server_region,kind}`：monitor 与所属 server 的显示名称及描述属性元数据，样本值恒为 `1`（详见下文「名称元数据指标」）。
- `neoline_server_tag_info{server_id,tag}`：Server 配置的 tag 元数据，每个 Server 和 tag 一条，样本值恒为 `1`（详见下文「Server tag 与 MonitorGroup 筛选」）。
- `neoline_monitor_group_member_info{server_id,monitor_id,group_id,group_name}`：Monitor 的 MonitorGroup 归属元数据，每个 Monitor 和 Group 一条，样本值恒为 `1`（同上）。
- `neoline_enabled_monitors`：当前已启用的 monitor 数量。
- `neoline_scheduler_reconcile_total`：调度器 reconcile tick 总数。
- `neoline_managed_cert_validity{validity}`：ManagedCertificate 按 active validity 状态的数量（Missing / Valid / RenewalDue / Expired / Revoked）。
- `neoline_cert_operation_total{op_type,result}`：证书 operation 计数（issue/renew/revoke × succeeded/failed/retry_scheduled）。
- `neoline_cert_renew_failures_total`：Renew operation 失败尝试累计。
- `neoline_server_cert_list_total`：Server `ListCertificates` 成功次数。
- `neoline_server_cert_bundle_download_total`：Server `GetCertificateBundle` 成功次数。

证书指标 **不使用** certificate ID 作为 label，避免高基数。Monitor 探测指标 `neoline_certificate_days_remaining` 仍按 monitor/server 标注，与 ManagedCertificate 生命周期独立。

指标定义集中在 `internal/metric`，由该包 `init()` 注册到 `otel.PrometheusRegistry()`。

### 名称元数据指标 `neoline_monitor_info`

**状态：** 已实现

Grafana 的 Monitor 健康状态、证书剩余天数表格与筛选器原本只能显示 ID。`neoline_monitor_info` 把 server / monitor 的显示名称放到独立的元数据指标里，现有 `neoline_monitor_status`、`neoline_certificate_days_remaining` 以及其他探测指标的标签和值**保持不变**，不会因此产生新的时间序列。

- 标签：`server_id`、`monitor_id`、`server_name`、`monitor_name`、`server_environment`、`server_region`、`kind`；样本值恒为 `1`。
- 数据来源：MongoDB 中 `servers.name` / `servers.environment` / `servers.region` 与 `monitors.name` / `monitors.kind`（`server_environment`、`server_region` 来自 Server，`kind` 来自 Monitor）。Server 的 `environment`、`region` 为可选字段，旧配置没有时对应标签为空字符串（Prometheus 视为标签不存在）；旧 monitor 文档没有 `kind` 时 `kind` 同样为空。读取使用 MongoDB 投影，只取 ID、名称及这三个属性字段。调度器每个 reconcile tick（5s）整体重建一次快照，并覆盖已禁用的 server / monitor，使仍保留历史序列的 monitor 也能解析出名称。
- 一对 `(server_id, monitor_id)` 在单个抓取目标上最多只有一条元数据。server / monitor 改名，或 `environment`、`region`、`kind` 变更后，旧标签组合在下一个 tick 即从导出中消失（快照整体替换，不会同时保留新旧两条）；删除后整条序列消失；同名资源仍按 ID 区分。没有对应 server 的孤儿 monitor 不导出。
- 读取 MongoDB 失败时沿用上一次快照，不会让仪表盘名称瞬间清空。
- 仅暴露 ID、配置的显示名称与 environment / region / kind，不包含目标 URL、host、地址、请求头或凭据。指标仍只在内部 Prometheus 端点（默认 `:2223/metrics`）暴露，公开状态页的数据与可见性语义不受影响。
- 值为 `1` 的元数据指标在新实例滚动上线后约 5s（首个 reconcile tick）内可能缺失，Grafana 查询应按下面的方式回退到 ID 显示。

#### PromQL 示例

按 `server_id, monitor_id` 关联健康状态并带上名称（`* on(...) group_left(...)` 保持原值，因为元数据值为 1）：

```promql
neoline_monitor_status
  * on (server_id, monitor_id) group_left (server_name, monitor_name)
    neoline_monitor_info
```

证书剩余天数同理：

```promql
neoline_certificate_days_remaining
  * on (server_id, monitor_id) group_left (server_name, monitor_name)
    neoline_monitor_info
```

需要环境 / 区域维度时，把它们加入 `group_left`（`kind` 在健康指标上已有同名标签，无需也不应复制；要按元数据里的 `kind` 过滤时直接用 `neoline_monitor_info{kind="https"}` 作为右侧）：

```promql
neoline_monitor_status
  * on (server_id, monitor_id) group_left (server_name, monitor_name, server_environment, server_region)
    neoline_monitor_info{server_environment="prod", server_region=~"$region"}
```

元数据缺失（滚动部署、抓取间隙）时回退到 ID 显示：已关联的序列与「没有元数据」的序列合并，后者把 ID 复制到名称标签：

```promql
(
  neoline_monitor_status
    * on (server_id, monitor_id) group_left (server_name, monitor_name)
      neoline_monitor_info
)
or
label_replace(
  label_replace(
    neoline_monitor_status unless on (server_id, monitor_id) neoline_monitor_info,
    "server_name", "$1", "server_id", "(.*)"
  ),
  "monitor_name", "$1", "monitor_id", "(.*)"
)
```

如果同一个 neo-line 被多个实例（多副本）抓取，请在 `on(...)` 里加上 `instance`（`on (instance, server_id, monitor_id)`），避免不同副本的元数据互相匹配。

#### Grafana 接入示例

- 表格 / 状态面板：使用上面的「回退到 ID」查询，Format 选 `Table`；用 `Organize fields` / `Hide` 隐藏 `server_id`、`monitor_id`，展示 `server_name`、`monitor_name`、`Value`（用 Value mappings 把 `0..4` 映射为 `Unknown/Healthy/Warning/Critical/Down`）。
- 名称显示、ID 筛选的变量（Query 类型，Prometheus 数据源，Query type 选 `Query result`）：

  ```
  # $monitor：下拉显示 monitor 名称，变量值为 monitor_id
  query_result(neoline_monitor_info)
  Regex: /.*monitor_id="(?<value>[^"]+)".*monitor_name="(?<text>[^"]+)".*/
  ```

  Prometheus 序列文本中标签按字母序排列（`monitor_id`、`monitor_name`、`server_id`、`server_name`），所以 Regex 里 `monitor_id` 在前。需要按 server 筛选时，同理把 `server_id` / `server_name` 映射为 `$server`；环境 / 区域筛选变量可直接用 `label_values(neoline_monitor_info, server_environment)` 与 `label_values(neoline_monitor_info, server_region)`（空值表示旧配置未设置）。注意加入新标签后序列文本中的标签顺序为 `kind`、`monitor_id`、`monitor_name`、`server_environment`、`server_id`、`server_name`、`server_region`，`monitor_id` 仍在 `monitor_name` 之前，上面的 Regex 依然有效。面板查询按 ID 过滤，因此同名 monitor 不会混淆；变量缺失元数据时仍可通过 `label_values(neoline_monitor_status, monitor_id)` 回退到 ID 列表：

  ```promql
  neoline_monitor_status{server_id=~"$server", monitor_id=~"$monitor"}
    * on (server_id, monitor_id) group_left (server_name, monitor_name)
      neoline_monitor_info
  ```

- 实际线上 Dashboard（`neoline-monitoring`）的接入在该指标上线并确认 Prometheus 已抓到后再进行。

### Server tag 与 MonitorGroup 筛选

**状态：** 已实现（指标与示例 Dashboard）；线上 `neoline-monitoring` 的应用待指标上线并被抓取后进行

为了让 Grafana 的健康状态、证书剩余天数表格按 Server tag 与 MonitorGroup 筛选，新增两个独立的元数据指标，和 `neoline_monitor_info` 一样不改动现有指标的标签与值：

- `neoline_server_tag_info{server_id,tag}`：每个 Server 和 tag 一条。没有 tag 的 Server 没有该序列；同一 Server 重复的 tag 只导出一次，空 tag 不导出。
- `neoline_monitor_group_member_info{server_id,monitor_id,group_id,group_name}`：每个 Monitor 和它所属的 MonitorGroup 一条。MonitorGroup 的归属保存在 Monitor 上（`monitors.group_ids`），一个 Monitor 可属于零个、一个或多个组：未分组的 Monitor 没有序列，多组 Monitor 每个组一条。**同一个 Server 的不同 Monitor 可以分属不同的组**，所以组成员关系必须用 `(server_id, monitor_id)` 关联，不能只用 `server_id`。
- 关联使用稳定 ID（`server_id`、`monitor_id`、`group_id`），`tag` 是 Server 配置的原始值，`group_name` 仅用于展示；筛选请按 `group_id`，这样分组改名后已有的选择不会失效。样本值均为 `1`。
- 数据来源与刷新：和 `neoline_monitor_info` 共用同一次元数据读取与每个 reconcile tick（5s）的整体快照替换。每次读取只访问 `servers`、`monitors`、`monitor_groups` 三个集合各一次（投影只取 ID、名称、`tags`、`group_ids`），不会逐 Monitor 查询组配置。快照整体替换，因此移除的 tag、改名前的旧 `group_name`、已删除的分组、被移出分组的 Monitor 在下一个 tick 就从导出中消失；已不存在的 `group_id` 不会导出。没有对应 Server 的孤儿 Monitor 不导出。读取 MongoDB 失败时三个指标都沿用上一次快照。三个指标依次替换，两次替换之间极短的窗口内被抓取可能看到新旧混合，下一次抓取即恢复一致。
- 单个 Monitor 的 `neoline_monitor_info` 仍然保证每个 `(server_id, monitor_id)` 唯一，**不**加入 tag 或组标签（否则会出现一对多）。
- 只暴露 ID、配置的 tag 与分组显示名称，不含目标 URL、host、地址、请求头或凭据。指标仍只在内部 Prometheus 端点（默认 `:2223/metrics`）暴露，公开状态页的数据与可见性语义不受影响。

#### 筛选语义

- 变量 `$server_tag`（多选）：多个 tag 取并集；一个 Server 只算一次。`All` 展开为所有 tag 加上 `__untagged__`（没有 tag 的 Server），所以选择全部包含无 tag 的 Server。
- 变量 `$group`（多选，值为 `group_id`）：多个组取并集；同一个 Monitor 属于多个被选中的组时只显示一次。`All` 展开为所有组加上 `__ungrouped__`（未分组的 Monitor），所以选择全部包含未分组的 Monitor。
- `$server_tag` 与 `$group` 之间为交集（Server 命中 tag 且 Monitor 命中组）。
- 选中某个组时，只有**属于该组的 Monitor** 命中；同一个 Server 上不属于该组的 Monitor 不会因为 Server 相同而被带出。

#### PromQL 示例

以下为 Grafana 把变量展开后（单选为 `g1`，多选为 `(g1|g2)`）的形式。筛选部分对健康状态与证书剩余天数通用，把 `neoline_monitor_status` 换成 `neoline_certificate_days_remaining` 即可。

健康状态表格（`Format: Table`、`Type: Instant`）：

```promql
(
  neoline_monitor_status
  * on (server_id, monitor_id) group_left (server_name, monitor_name)
    neoline_monitor_info
)
and on (server_id)
(
  max by (server_id) (neoline_server_tag_info{tag=~"$server_tag"})
  or
  (
    label_replace(max by (server_id) (neoline_monitor_info) unless on (server_id) neoline_server_tag_info, "flag", "1", "", "")
    and on (flag)
    label_replace(label_replace(vector(1), "t", "__untagged__", "", ""), "flag", "1", "t", "$server_tag")
  )
)
and on (server_id, monitor_id)
(
  max by (server_id, monitor_id) (neoline_monitor_group_member_info{group_id=~"$group"})
  or
  (
    label_replace(neoline_monitor_info unless on (server_id, monitor_id) neoline_monitor_group_member_info, "flag", "1", "", "")
    and on (flag)
    label_replace(label_replace(vector(1), "g", "__ungrouped__", "", ""), "flag", "1", "g", "$group")
  )
)
```

写法说明：

- `max by (...) (...)` 把多组、多 tag 折叠成每个 Server / Monitor 一行，再用 `and on (...)` 只作为过滤，**不改变左侧序列的值与标签**，所以多组 Monitor 只出现一次。
- `__untagged__` / `__ungrouped__` 分支：`label_replace(vector(1), "t", "__untagged__", "", "")` 造出一条常量序列，再用变量值作为正则去匹配这个常量（`label_replace` 的正则要求整串匹配）；只有变量包含 `__untagged__` / `__ungrouped__` 时才会产生 `flag="1"`，`and on (flag)` 才让「无 tag 的 Server」「未分组的 Monitor」通过。
- 多副本抓取时，在所有 `on (...)` 里同样加上 `instance`。
- 这里省略了 `neoline_monitor_info` 缺失时回退到 ID 的写法（过滤本身依赖元数据）；滚动上线后约 5s 内元数据缺失时表格会暂时为空。

单项示例：只按一个 Server tag 筛选，或只按一组筛选并去重：

```promql
neoline_monitor_status
  and on (server_id) neoline_server_tag_info{tag="edge"}

neoline_monitor_status
  and on (server_id, monitor_id)
    max by (server_id, monitor_id) (neoline_monitor_group_member_info{group_id=~"(grp_a|grp_b)"})
```

#### Grafana 配置

可直接导入的配置在 [`docs/grafana/neoline-filter-example.json`](grafana/neoline-filter-example.json)（Grafana → Dashboards → Import）。它包含：

- 变量 `datasource`、`server_tag`、`group`（Query 类型，`Query result`，多选 + `Include All option`，刷新方式为 Dashboard 加载与时间范围变化时）。`All` 不设自定义值，让 Grafana 展开为全部选项（含 `__untagged__` / `__ungrouped__`）。
- 「Monitor 健康状态」「证书剩余天数」两个表格，查询为上面的 PromQL。
- 探测量、P95、失败、状态切换 4 个时间序列面板，标题带「（全局，不受筛选影响）」。

应用到 Fish 文件夹现有的 `neoline-monitoring` Dashboard：

1. 在 Variables 中新增 `server_tag`、`group`（复制示例 JSON 的 `templating.list` 里对应两项）。
2. 把健康状态、证书剩余天数两个表格的查询替换为示例 JSON 中面板 1、2 的 `expr`（保留原有的 Organize fields / Value mappings）。
3. 探测量、P95、失败和状态切换面板**不要**加筛选：`neoline_probe_total`、`neoline_probe_duration_seconds`、`neoline_probe_errors_total`、`neoline_monitor_status_changes_total` 只带 `kind` / `status` / `stage` 标签，不含 `server_id` / `monitor_id`，保持全局统计；建议在面板标题或描述里注明「全局，不受筛选影响」。

验证用例：同一个 Server 的不同 Monitor 分属不同组（`s1/m1 ∈ {g1,g2}`、`s1/m2 ∈ {g2}`、`s1/m3` 未分组）。只选 `g1` 只出现 `m1`；选 `g1`+`g2` 时 `m1` 只出现一次，共 `m1`、`m2`；只选 `__ungrouped__` 只出现 `m3`；`All` 出现全部。该用例以及无 tag、多组、tag 与组交集、证书表格，均已用 Prometheus PromQL 引擎对示例 JSON 中的查询和变量查询验证。

> 线上 Dashboard 的应用依赖新指标已上线并被 InfraMetrics 抓取；合并发布后再在 Fish 文件夹的 `neoline-monitoring` 上应用并验证。

## 可用率与心跳

**状态：** 已实现

每个 monitor 会基于 `monitor_results` 中已持久化的探测历史，实时计算最近一段时间的可用率（uptime）和心跳序列，呈现方式与 Uptime Kuma 类似。

运行行为：

- 可用率按滚动时间窗计算，当前提供 `1h`（最近 1 小时）和 `24h`（最近 24 小时）两个窗口。
- 可用判定：状态为 `Down` 记为不可用，其余状态（`Healthy`、`Warning`、`Critical`）均视为目标有响应、记为可用。`Warning` / `Critical` 通常表示 TLS 证书临近过期，不影响可用率。
- 每个窗口返回总检查次数、可用次数、不可用次数、可用率（0–1）以及可用检查的平均耗时（平均耗时只统计可用检查，避免超时拉高数值）。
- 心跳序列返回最近最多 `50` 条检查（状态、开始时间、耗时），按时间从旧到新排序，便于从左到右渲染心跳条。
- 数据完全来自 `monitor_results`，不在 monitor 文档上做反规范化冗余；聚合读取最多回溯 `24h`。
- 可用率窗口通过 MongoDB `$facet` 聚合管线在数据库侧计算（按窗口统计总次数、不可用次数与可用检查耗时之和），不会把整段历史拉进内存；心跳序列单独查询且只取最近 `50` 条，因此高频探测（如 `5s` 间隔）下的内存占用也保持有界。

前端在 monitor 详情页展示：最近 1 小时 / 24 小时可用率，以及 Kuma 风格的心跳条（悬停显示该次检查的状态、时间与耗时）。

## 状态页（首页）

**状态：** 已实现

前端首页（`/`）是一个 Uptime Kuma 风格的状态页，无需登录即可查看公开内容；管理员可以把个别 server 或 monitor 设为「仅登录可见」，登录后在同一个首页即可看到全部项目。数据全部来自 `StatusService.GetStatusOverview`，可见性由服务端判定。

运行行为：

- 顶部展示整体状态横幅，按所有展示中 monitor 的当前状态聚合：存在 `Down` / `Critical` 时显示「部分系统发生中断」，存在 `Warning` 时显示「部分系统出现异常」，否则显示「所有系统正常运行」，并展示最近一次检查的相对时间。
- 内容按 monitor 分组（`MonitorGroup`）组织：每个分组渲染为一张卡片，列出该分组下已启用的 monitor。未加入任何分组的 monitor 不会出现在状态页。
- 仅展示所属 server 处于启用（`enabled = true`）状态的 monitor。当 server 被暂停 / 未启用时，其下所有 monitor 都不会出现在状态页（与调度器只探测已启用 server 的行为保持一致）。
- 可见性：游客只看到公开 server 下的公开 monitor；`login_required` 的 server 对其下所有 monitor 生效。登录后（普通用户与管理员均可）在同一个首页看到公开和受限项目，受限项目带「仅登录可见」标记。受限 server 只在 server 上显示标记，其下 monitor 不重复显示；仅 monitor 自身受限时在该 monitor 上显示标记。详见 `docs/monitoring-configuration.md` 的「状态页可见性」。
- 游客视图与登录视图在前端使用独立的查询缓存键，登录、退出和会话过期后立即切换并清除受限数据：退出登录或会话被服务端拒绝（401）时，前端清除登录态与所有仅登录可见的缓存数据，并按游客重新加载首页。
- 每个 monitor 行展示状态圆点、名称、最近 30 个心跳条以及最近 24 小时可用率，点击可进入 monitor 详情页。
- 数据每 60 秒自动刷新一次，也可点击横幅上的刷新按钮手动刷新。
- 支持「标准 / 紧凑」两种布局密度切换：标准布局每个 monitor 展示完整明细卡片（探测参数、证书环、心跳条等）；紧凑布局将服务器卡片排布为更多列（最多 3 列），并把每个 monitor 折叠为单行（状态圆点、名称、目标、迷你心跳条、24h 可用率与响应时间），从而在一屏内显示更多服务器。紧凑行的「仅登录可见」标记收为锁图标（完整文案保留为 `title` 与无障碍名称），避免挤占名称列导致名称被截断；迷你心跳条在 `md` 以下不显示，为窄屏的名称与可用率留出宽度。该偏好保存在浏览器 `localStorage`（键 `status-page-density`），按访问者本地记忆，不写入服务端。
- 原服务器管理列表移动到 `/servers`，顶部导航新增「状态」入口指向首页。

## Grafana 告警 Webhook 接收与只读查询

**状态：** 已实现（仅接收、存储与查询）

neo-line 可以接收 Grafana Unified Alerting 的告警生命周期事件，按生命周期幂等去重后落库，并通过 Admin Connect RPC 与 MCP 只读工具查询。**该能力只接收、存储与查询事件：绝不触发换 IP、不接入生产 Grafana、不调用任何 Provider、不执行任何服务器操作。**

完整契约与运维说明见 [`docs/grafana-webhook-receiver.md`](./grafana-webhook-receiver.md)。

### 入口与安全默认值

- 路由：`POST /api/webhooks/grafana`，落在既有 `^/(api|ping)` 代理规则内，无需修改 Nginx 或前端。
- 密钥只通过运行时配置或环境变量注入（`GRAFANA_WEBHOOK_BEARER_TOKEN` / `GRAFANA_WEBHOOK_HMAC_SECRET`），**不入 MongoDB、不进配置导入导出**。
- **未配置密钥时入口不挂载**；一旦挂载即 fail-closed，不存在匿名放行路径。
- 配置 `hmac_secret` 后，`X-Webhook-Timestamp` 时间窗与 `X-Webhook-Signature` 签名校验为**强制**，缺头 / 超窗 / 签名不匹配均 `401`，**绝不降级**为仅校验 Bearer。
- 本入口只认自己的密钥：Admin session、MCP token 与 `nlct_*` 证书 token 均无法通过。
- **Redis 不可用时返回 `503`，不降级为本地内存**；**MongoDB 落库失败返回 `5xx`，绝不误报接收成功**，也不会在未落库时触发下游通知。

### 事件契约

事件同时携带两个正交字段，消费方必须同时判断：

- `signal_kind`：`metric_alert` / `no_data` / `collection_error`
- `state`：`firing` / `resolved` / `no_data` / `collection_error`

**`state=firing` 只可能由 `signal_kind=metric_alert` 产生。** Grafana 的 `DatasourceNoData` / `DatasourceError` 会被归类为 `no_data` / `collection_error`，结构上不可能落入 `firing`，因此**无数据与采集错误绝不当作低流量**。

单调状态机保证状态不倒退：同周期内 `resolved` 之后任何活动态都不会覆盖它；跨周期旧事件被判为 `stale_episode` 且不回退水位线。重复投递按 `(episode_id, state)` 语义去重，只递增 `delivery_count`，不重复通知。

确定性标识：`episode_id=gaep_<hash>`、`dedup_key=gadk_<hash>`、`event_id=gaev_<hash>`。

### 可信 `server_id` 映射

只允许两条白名单路径，且都必须实查 `servers` 确认目标存在：`labels.server_id` 直连，或 `grafana_server_mappings` 显式别名表（如 `labels.node=tw1`）。**严禁按 Server 名称或主机名模糊匹配**，也严禁自动创建 Server。未命中、目标已删或多路径冲突时，事件仍脱敏落库供追溯，但 `server_id` 为空且**不可作为自动化输入**。

### 只读查询

Connect RPC `GrafanaAlertService`（`/api/grpc`，**全部要求 admin 会话**）：

```text
GrafanaAlertService.ListAlertEvents     # 按 server/episode/fingerprint/state/signal_kind/mapping_status/时间过滤
GrafanaAlertService.GetAlertEvent       # 按 event_id 取单条，未命中返回 not_found
GrafanaAlertService.ListActiveAlerts    # 仅非 resolved 的活动态周期
GrafanaAlertService.ListServerAlerts    # 按 server_id 查周期（含已结束）
```

MCP 只读工具（`/api/mcp`，复用 MCP Token 鉴权）：`list_alert_events`、`get_alert_event`、`list_active_alerts`、`list_server_alerts`。

两个入口共用同一份冻结契约，因此过滤、分页、脱敏行为完全一致：

- `page_size` 默认 `50`、上限 `200`（超出按上限截断）；`page_token` 为不透明游标；非法 token 返回 `invalid_argument`。
- 未知的 `state` / `signal_kind` / `mapping_status` 取值返回 `invalid_argument`，不静默匹配为空。
- 响应只含脱敏字段，不含原始载荷、认证头、URL query 或凭据。
- 全部调用写入 `audit_logs`（RPC：`source=api`；MCP：`source=mcp`；`resource_type=grafana_alert_event`）。

**暂不做前端 UI**（无页面、组件或路由）。

### 独立集合与指标

新增 4 个独立集合，对既有 `servers` / `monitors` / `monitor_results` 零影响：`grafana_alert_episodes`、`grafana_alert_events`、`grafana_alert_series`、`grafana_server_mappings`。

指标：`neoline_grafana_webhook_requests_total{outcome}`、`neoline_grafana_webhook_failures_total{stage}`、`neoline_grafana_webhook_events_total{state,signal_kind,disposition}`。

## 站点设置

**状态：** 已实现

支持配置站点的展示信息，用于状态页和管理面板的标题呈现。配置以单例文档形式存储在 MongoDB 中。

字段：

- `site_name`：网站名称，显示在顶部导航品牌位以及浏览器标签页标题（`document.title`）。默认 `neo-line`。
- `status_page_title`：状态页（首页）顶部的大标题。默认 `服务状态`。

运行行为：

- 设置存储在 `settings` collection 的单例文档（`_id: "site"`）中，写入时缺省字段会回落到默认值，保证状态页始终有可展示的名称。
- `SettingsService.GetSettings` 公开，无需登录，未配置时返回默认值。
- `SettingsService.UpdateSettings` 需鉴权，请求体包含 `settings.site_name` 与 `settings.status_page_title`。
- 前端在登录后通过顶部导航「设置」入口（`/settings`）编辑，保存后状态页标题与站点名称即时刷新。

## 状态计算

### Monitor 状态计算

**状态：** 已实现（基于最近一次探测结果，单次探测内按 `retries` 重试后判定 Down）

每个 monitor 需要根据最近一次或最近多次探测结果计算当前状态。

建议规则：

- 单次探测成功时，状态为 `Healthy`。
- 探测失败但未达到连续失败阈值时，状态可保持上一状态或进入 `Critical`。
- 连续失败达到阈值后，状态为 `Down`。
- TLS 证书进入过期阈值时，状态为 `Warning` 或 `Critical`。
- 没有探测结果时，状态为 `Unknown`。

### Server 状态计算

**状态：** 已实现（基于已启用 monitor 当前状态聚合）

Server 状态由其启用的 monitors 聚合得出。

建议规则：

- 没有启用 monitor 时，server 状态为 `Unknown`。
- 任一关键 monitor 为 `Down` 时，server 状态为 `Down`。
- 没有 `Down`，但存在 `Critical` 时，server 状态为 `Critical`。
- 没有 `Down` / `Critical`，但存在 `Warning` 时，server 状态为 `Warning`。
- 所有启用 monitor 均为 `Healthy` 时，server 状态为 `Healthy`。

Server 状态变化时需要记录状态事件，用于后续告警和历史查询。

## API 规划

### Server API

**状态：** 已实现

提供 API 用于管理 server 和查询 server 健康状态。Server 配置的写入、更新和删除都会落到 MongoDB。Server 列表按 `sort_order` 升序返回，值越小越靠前；排序值相同时按 `created_at` 倒序返回。管理面板的 server 列表在「排序」列提供上移 / 下移按钮，点击后会把整张列表重排为连续的 `sort_order`（从 `0` 起），并仅对发生变化的 server 调用更新接口持久化。搜索过滤生效时禁用该重排操作。

```text
ServerService.ListServers
ServerService.CreateServer
ServerService.GetServer
ServerService.UpdateServer
ServerService.DeleteServer
ServerService.GetServerHealth
ServerService.ListServerEvents
```

其中创建、更新、删除为 Admin 写操作，需携带 Bearer token；查询接口保持公开。删除 server 会级联清除其下所有 monitor、历史 `monitor_results` 与 `server_events`，避免遗留孤儿数据。

Server 带有 `visibility` 字段（`public` / `login_required`，默认公开），控制其在状态页上对游客是否可见；Web 控制台的新增 / 编辑服务器表单提供「状态页可见性」选择并回显已保存的值。创建时省略该字段按公开处理，更新时省略则保留现有设置（兼容旧客户端）。

创建 / 更新时，server 的计算字段（`health_status`、`last_status_change_at`、`last_check_at`、`created_at`、`updated_at`）不接受客户端赋值：这些值由服务端依据探测结果推导，请求体中携带也会被忽略，防止客户端伪造健康状态或改写历史时间。

支持的查询参数：

- `ListServersRequest`：`page_size`、`page_token`、`environment`、`tags`
- `ListServerEventsRequest`：`page_size`、`page_token`

### Monitor API

**状态：** 已实现

提供 API 用于管理 server 下的端口探测配置和查询探测结果。Monitor 配置的写入、更新和删除都会落到 MongoDB。删除 monitor 会级联清除其历史 `monitor_results`。

创建 / 更新时，monitor 的计算与探测托管字段（`status`、`last_check_at`、`last_status_change_at`、`certificate`、`created_at`、`updated_at`）不接受客户端赋值：状态与证书信息由调度器探测后写入，更新配置时会保留已观测到的证书，请求体中携带这些字段也会被忽略。

Monitor 同样带有 `visibility` 字段（`public` / `login_required`，默认公开）；所属 server 为 `login_required` 时，该 monitor 对游客不可见，与自身取值无关。Web 控制台的新增 / 编辑监控项表单提供「状态页可见性」选择并回显已保存的值。创建时省略按公开处理，更新时省略则保留现有设置。

```text
MonitorService.ListMonitors
MonitorService.CreateMonitor
MonitorService.GetMonitor
MonitorService.UpdateMonitor
MonitorService.DeleteMonitor
MonitorService.ListCheckResults
MonitorService.GetMonitorUptime
```

### Monitor Group API

**状态：** 已实现

提供 API 用于管理分组及查询分组下的 monitor。Monitor group 配置的写入、更新和删除都会落到 MongoDB。分组列表按 `sort_order` 升序返回，值越小越靠前；排序值相同时按 `created_at` 倒序返回。管理面板的分组列表在「排序」列提供上移 / 下移按钮，点击后会把整张列表重排为连续的 `sort_order`（从 `0` 起），并仅对发生变化的分组调用更新接口持久化。搜索过滤生效时禁用该重排操作。

```text
MonitorGroupService.ListMonitorGroups
MonitorGroupService.CreateMonitorGroup
MonitorGroupService.GetMonitorGroup
MonitorGroupService.UpdateMonitorGroup
MonitorGroupService.DeleteMonitorGroup
MonitorGroupService.ListMonitorsByGroup
```

其中创建、更新、删除为 Admin 写操作，需携带 Bearer token；查询接口保持公开。

支持的查询参数：

- 分组列表：`page_size`、`page_token`
- 分组下 monitor 列表：`page_size`、`page_token`

错误码：

- `409 Conflict`：分组名称已存在。
- `400 Bad Request`：写入 monitor 时 `group_ids` 中存在不可识别的 ID。

其中 `POST` / `PUT` / `DELETE` 为 Admin 写操作，需携带 Bearer token；`GET` 查询接口保持公开。

支持的查询参数：

- monitor 列表：`page_size`、`page_token`
- result 列表：`page_size`、`page_token`、`start_time`、`end_time`，时间格式为 RFC3339。
- uptime：无查询参数，返回 `1h` / `24h` 可用率窗口和最近最多 50 条心跳。

`GET .../uptime` 响应示例：

```json
{
  "uptime": {
    "windows": {
      "1h": { "window_seconds": 3600, "total": 60, "up": 59, "down": 1, "uptime": 0.9833, "avg_latency_ms": 42.5 },
      "24h": { "window_seconds": 86400, "total": 1440, "up": 1438, "down": 2, "uptime": 0.9986, "avg_latency_ms": 41.2 }
    },
    "heartbeats": [
      { "status": "Healthy", "started_at": "2026-05-29T01:00:00Z", "duration_ms": 40 }
    ]
  }
}
```

### 配置导入导出

**状态：** 已实现（Connect API，仅 Admin）

提供 API 用于把监控配置导出为单个 JSON 文件，或把该文件导入到另一个 neo-line 实例（备份、环境迁移、批量编辑）。配置仍以 MongoDB 为唯一权威来源，导入导出只是读写 MongoDB 的一种方式。

```text
DataService.ExportConfig
DataService.ImportConfig
```

两个接口都要求 `admin` 角色：导出文件包含通知渠道的明文密钥（`channels[].extra`，如 `bot_token`、`access_token`、webhook header），请当作敏感文件保管。审计日志记录 action `export` / `import`、`resource_type` 为 `config`，不记录文件内容。

范围：

- 包含：站点设置、通知组、monitor 分组、server 及其下的 monitor。
- 不包含：`monitor_results`、`server_events`、`users`、`mcp_tokens`、`audit_logs`。

`ImportConfig` 请求字段：

- `data`：由 `ExportConfig` 生成的 JSON 文件内容，解码后上限 `10 MiB`。
- `mode`：必填。`MERGE` 只新增，已存在（按 ID 匹配）的跳过；`UPSERT` 新增并覆盖已存在的。
- `dry_run`：为 `true` 时只校验并统计将发生的变化，不写库。

运行行为：

- server 与 monitor 的 `visibility` 随配置导出并可导入；旧文件缺省该字段时新建条目按公开处理、覆盖已有条目时保留库内设置，非法取值计入 `failed`。
- 导入保留文件中的原始 ID，因此 monitor 对分组、分组对通知组的引用在迁移后保持有效。
- 按依赖顺序写入：settings → 通知组 → monitor 分组 → server → monitor。
- 计算与运行时托管字段（健康状态、monitor 状态、证书快照、各类时间戳）不导出；导入文件中若携带则忽略、不写入库。`UPSERT` 覆盖已有 server / monitor 时保留库内已有的这些字段。
- `settings` 是单例：`MERGE` 视为已存在并跳过，`UPSERT` 覆盖。
- 同名但 ID 不同的通知组 / 分组：`MERGE` 跳过并在 `errors` 中报告，`UPSERT` 计入 `failed` 并报告；不会自动改名或合并。
- 引用了不存在的通知组 / 分组、缺少 `id` / `name`、文件内 ID 重复（通知组 / 分组 / server 全局唯一；monitor 仅在同一 server 内唯一）、monitor `kind` 不支持的条目计入 `failed`，其下依赖它的条目随之失败。
- 导入不是原子的：单项写入失败只记录并继续，不整体回滚。建议先用 `dry_run` 预检。
- 导入从不删除库内数据。
- 响应包含 `dry_run`、按资源类型的 `created` / `updated` / `skipped` / `failed` 计数，以及 `errors`（失败项和因名称冲突被跳过的项，含 `resource_type`、`id`、`name`、`message`）。底层存储错误细节只写服务端日志，不返回给客户端。

错误码：

- `invalid_argument`：JSON 非法、`version` 不是 `1`、存在未知或拼写错误字段（计算与运行时字段除外）、超过大小上限、`mode` 未指定。
- `unauthenticated` / `permission_denied`：未登录 / 非 admin。

## MCP Server

**状态：** 已实现

neo-line 基于官方 `github.com/modelcontextprotocol/go-sdk` 暴露一个 MCP（Model Context Protocol）server，方便 AI 客户端以工具调用方式读写监控配置和监控数据。

运行行为：

- 使用 streamable HTTP transport，挂载在 gin router 的 `/api/mcp` 路径上。
- 提供读和写工具，底层复用 MongoDB store，与现有 Connect API 行为一致。
- 工具的输入 / 输出 schema 由 Go struct 通过 `jsonschema` tag 自动推导。

只读工具：

- `list_servers`：列出 server，支持 `environment`、`tags`、`page_size`、`page_token`。
- `get_server`：按 `id` 查询单个 server。
- `get_server_health`：查询 server 聚合健康状态及各状态 monitor 数量。
- `list_server_events`：查询 server 状态变化事件。
- `list_monitors`：列出 server 下的 monitor。
- `get_monitor`：按 `server_id` + `monitor_id` 查询单个 monitor。
- `list_check_results`：查询 monitor 探测结果，支持 RFC3339 的 `start_time` / `end_time` 范围。
- `get_monitor_uptime`：按 `server_id` + `monitor_id` 查询 Kuma 风格的滚动可用率窗口。
- `get_status_overview`：查询与公开状态页一致的匿名、瘦身聚合视图，按 monitor group 组织 server 和 monitor，不返回 host、URL、headers 等内部配置。语义保持「游客视图」：仅返回公开 server 下的公开 monitor，`login_required` 的 server 和 monitor 即使 MCP 调用方已鉴权也不会出现。
- `list_monitor_groups`：列出所有 monitor 分组及其 alert policy。
- `get_monitor_group`：按 `group_id` 查询单个分组。
- `list_monitors_by_group`：列出指定分组下的 monitor（跨 server）。
- `list_notify_groups`：列出所有通知组及其通道。
- `get_notify_group`：按 `notify_group_id` 查询单个通知组。
- `get_server_ip`：查询 server 的 DDNS IP 追踪状态（追踪主机、最后有效 IPv4/IPv6、观测健康与失败次数、观测/成功时间、DNS TTL）。仅 DNS 观测值，不代表云端实际地址。未配置追踪时返回 `tracked=false` 而非报错。
- `list_server_ip_history`：分页列出 server 的 DDNS 地址集合变更历史（最新在前），支持可选 `operation_id` 过滤。仅在集合首次建立或实际变化时写行。

写入工具：

- `create_server` / `update_server` / `delete_server`：创建、更新、删除被监控的 server（删除 server 会级联清除其下 monitor、历史 `monitor_results` 与 `server_events`）。
- `create_monitor` / `update_monitor` / `delete_monitor`：在指定 server 下创建、更新、删除 monitor。
- `create_monitor_group` / `update_monitor_group` / `delete_monitor_group`：管理 monitor 分组及其 `alert_policy`（含 `notify_group_ids`）。
- `create_notify_group` / `update_notify_group` / `delete_notify_group`：管理可复用的通知组及其通道。
- `refresh_server_ip`：重新观测指定 server 已配置的 DDNS 主机一次（调度外）。**需要独立刷新授权**：只读 MCP token、通用 `MCP_AUTH_TOKEN` 与匿名调用者一律被拒绝。授权来源为 `server_ip_refresh_grants` 按 token 显式登记，或独立 `MCP_IP_REFRESH_TOKEN` + 请求头 `X-IP-Refresh-Token`（必须与 `MCP_AUTH_TOKEN` 取不同值）。解析失败保留最后有效地址，**绝不改变 server 的实际 IP**。详见 [公网 IP 追踪与历史](./server-ip-history.md)。

SSH MCP 工具（仅当配置了全局 `ssh.key_path` 时才注册）：

- `ssh_exec`：在指定 server 上通过 SSH 执行 shell 命令，入参 `server_id`、`command`、可选 `timeout_seconds`（默认 30），返回 `stdout`、`stderr`、`exit_code`。命令的非零退出码通过 `exit_code` 返回，不视为错误；连接或握手失败才返回错误。
- `ssh_test_connection`：对指定 server 建立 SSH 连接并执行一条 `echo` 命令，用于验证连通性与密钥认证。
- `ssh_exec_start` / `ssh_job_get` / `ssh_job_cancel` / `ssh_job_list`：异步长命令工具，在后台执行耗时数分钟的命令并按游标增量拉取输出，详见下文「异步 SSH 长命令」。

详见下文「SSH 远程执行」。

### MCP 鉴权

**状态：** 已实现

MCP 端点使用 header token 鉴权，支持多个持久化 token：

- 请求需在 `Authorization: Bearer <token>` 或 `X-MCP-Token: <token>` 头中携带 token，否则返回 `401`。
- token 来源有两类，二者均有效：
  - MongoDB `mcp_tokens` 集合中存储的 token，可通过 Admin API 或 Web 控制台「MCP 接入 → 访问 Token」生成与吊销。
  - 环境变量 `MCP_AUTH_TOKEN` 配置的静态 token（向后兼容，可选）。
- 匿名访问默认**拒绝**：未携带有效 token 时返回 `401`。仅当显式设置环境变量 `MCP_ALLOW_ANONYMOUS=true`、且 `MCP_AUTH_TOKEN` 为空、且 `mcp_tokens` 集合中没有任何 token 时，`/api/mcp` 才不做鉴权（仅适用于本地开发；MCP 端点可执行远程 SSH 命令，生产环境不要开启）。
- 写入工具与读取工具共用同一组 token，没有更细粒度的权限区分；在生产环境务必配置 token。
  - **唯一例外是 `refresh_server_ip`**：它要求独立刷新授权（`server_ip_refresh_grants` 按 token 显式登记，或独立 `MCP_IP_REFRESH_TOKEN` + `X-IP-Refresh-Token`），**默认 fail-closed 拒绝只读调用者与匿名调用者**，并在 `audit_logs` 中以 `ResourceType="server_ip_refresh"` 独立记录授权决策。反向代理部署必须透传 `X-IP-Refresh-Token`，且 `MCP_IP_REFRESH_TOKEN` 不得与 `MCP_AUTH_TOKEN` 相同（相同则凭据路径被主动禁用）。详见 [公网 IP 追踪与历史](./server-ip-history.md)。

`mcp_tokens` 集合的字段：

- `id`：token 记录 ID。
- `name`：便于识别的名称（如使用方或用途）。
- `token_hash`：token 明文的 SHA-256 哈希，建立唯一索引；明文不会落库。
- `prefix`：token 明文前缀，仅用于列表展示。
- `created_at` / `last_used_at`：创建时间与最近一次校验通过的时间。

Token 明文仅在创建时返回一次，之后无法再次获取，只能吊销后重新生成。

Admin API：

- `McpTokenService.ListMcpTokens`：列出所有 token（不含明文）。
- `McpTokenService.CreateMcpToken`：按 `name` 生成新 token，响应中包含一次性明文 `secret`。
- `McpTokenService.DeleteMcpToken`：吊销 token。

## SSH 远程执行

**状态：** 已实现（通过 Connect API 与 MCP 工具，无限制命令执行）

neo-line 支持通过本地 SSH 私钥连接被监控的 server，并通过 Connect API 与 MCP 工具提供远程命令执行能力。私钥本身**不入库**：全局只在运行时配置中指定一个本地私钥路径，MongoDB 中的 server 文档只保存连接目标（host / port / user）等可继承、可覆盖的字段。

运行行为：

- 全局 SSH 配置来自运行时配置 `ssh`（见 `docs/monitoring-configuration.md`），其中 `ssh.key_path` 是唯一的私钥来源。`key_path` 为空时，SSH 相关 API 调用会返回未配置错误，MCP 侧不会注册 SSH 工具。
- 启动时一次性读取并解析私钥；私钥不存在或解析失败会导致启动报错（fail fast）。
- 每台 server 通过 `ssh` 子文档启用并按需覆盖连接目标，缺省字段继承全局默认：
  - `ssh.enabled`：是否允许对该 server 执行 SSH 工具，默认 `false`。
  - `ssh.host`：SSH 连接地址，为空时回落到 server 的 `host`。
  - `ssh.port`：SSH 端口，为空时回落到全局 `ssh.port`（默认 `22`）。
  - `ssh.user`：SSH 用户，为空时回落到全局 `ssh.user`（默认 `root`）。
- 主机密钥校验：启用 SSH 时**必须**配置全局 `ssh.known_hosts_path` 按 known_hosts 校验主机密钥；若要跳过校验，必须显式设置 `ssh.insecure_skip_host_key: true`（仅适用于受信任内网或本地开发），否则服务启动报错。
- 命令执行带超时（`SshService.Exec` / `ssh_exec` 默认 30s，`SshService.TestConnection` / `ssh_test_connection` 固定 15s）。超时约束整个执行过程（拨号、握手与远端命令运行）；超时或取消时会关闭会话与底层连接以终止远端命令。命令非零退出码通过 `exit_code` 返回，不视为错误；仅连接或握手失败才返回错误。Connect API 中，超时返回 `deadline_exceeded`（`ssh command timed out`），其余连接 / 握手失败返回 `unavailable` 并保留底层错误信息以便 Admin 排障。

Connect API：

- `SshService.Exec`：在指定 server 上执行 shell 命令，入参 `server_id`、`command`、可选 `timeout_seconds`，返回 `host`、`stdout`、`stderr`、`exit_code`。
- `SshService.TestConnection`：对指定 server 建立 SSH 连接并执行 `echo neo-line-ssh-ok`，返回 `ok` 和输出。
- Web 控制台：服务器详情页提供「SSH 运维」tab，可对当前 server 测试连接并执行命令，展示 `stdout`、`stderr` 与 `exit_code`。

MCP 工具：

- `ssh_exec`：与 `SshService.Exec` 语义一致。
- `ssh_test_connection`：与 `SshService.TestConnection` 语义一致。

安全说明：

- 当前为**无限制**版本：`SshService.Exec` / `ssh_exec` 可执行任意命令，没有命令白名单或只读限制。访问控制依赖 Admin Bearer token 或 MCP token 鉴权，生产环境务必谨慎分发相关凭证。
- SSH API 调用和 MCP 工具调用都会写入 `audit_logs` 审计记录。

### 异步 SSH 长命令

**状态：** 已实现（仅 MCP 工具；不提供 Connect API 与 Web 界面）

`ssh_exec` 在整个命令执行期间占用一次 MCP HTTP 请求：反向代理或客户端超时断连会取消请求上下文，随即中止远端命令；同时输出要等命令结束后一次性返回。对软件升级、镜像构建、全量备份、大日志分析等耗时命令，请改用异步工具。`ssh_exec` 与 `ssh_test_connection` 行为保持不变。

工作方式（服务端后台执行 + Redis 共享状态）：

- 收到 `ssh_exec_start` 的 neo-line 实例在后台 goroutine 中建立并持有真实 SSH 会话，把 `stdout` / `stderr` 实时分块写入 Redis；目标机无需安装 `tmux` / `screen`，也不落地临时文件。
- 任务元数据、输出与取消信号都存放在 Redis（复用启动时已强依赖的 Redis 客户端，即 `redis.session_client_key` 对应的 `store.redis.<key>`），MongoDB 只保存 `Server` 配置与 `audit_logs`。因此多副本部署时，`ssh_job_get` / `ssh_job_cancel` 落到任意副本都能读取输出或取消任务。
- 因为会话由启动它的实例持有，neo-line 重启不会让远端命令继续运行：优雅关闭时本实例未完成的任务会被中止并标记为 `lost`。

MCP 工具（仅当配置了全局 `ssh.key_path` 时才注册；全部经过 MCP token 鉴权，并遵守 `ssh.enabled` 校验）：

- `ssh_exec_start`：入参 `server_id`、`command`（非空白）、可选 `timeout_seconds`（`1`–`3600`，默认 `600`）、可选 `wait_seconds`（`0`–`25`，默认 `0`）。立即返回 `job_id`；`wait_seconds > 0` 时最多等待到任务结束，快命令可在一次调用内带回完整结果，慢命令返回 `running` 并附带已产生的首批输出。返回字段：`job_id`、`server_id`、`host`、`status`、`exit_code`、`error`、`stdout`、`stderr`、`next_cursor`、`has_more`、`truncated`、`started_at`、`finished_at`。
- `ssh_job_get`：入参 `job_id`、可选 `cursor`（上次返回的 `next_cursor`，为空表示从头读取）、可选 `wait_seconds`（`0`–`25`，长轮询：没有新输出且任务仍在运行时阻塞，直到有新输出、任务结束或超时）、可选 `max_bytes`（默认 `65536`，上限 `262144`）。除上述字段外还返回 `command` 与 `heartbeat_at`。`has_more = true` 表示还有未读输出，请用 `next_cursor` 继续拉取。`stdout` 与 `stderr` 分别返回，同一次调用内保持各自的先后顺序。
- `ssh_job_cancel`：入参 `job_id`，返回 `job_id`、`status`、`canceled`。通过 Redis Pub/Sub 通知持有会话的实例中止远端命令，并最多等待 `3s` 让状态收敛。幂等：任务已处于终态时直接返回该终态与 `canceled = false`。
- `ssh_job_list`：入参可选 `server_id`、`status`、`limit`（默认 `20`，最大 `100`），按创建时间倒序返回任务摘要（不含输出正文）。

任务状态：

| 状态 | 含义 |
| --- | --- |
| `running` | 任务已创建并在执行 |
| `succeeded` | 命令结束且 `exit_code == 0` |
| `failed` | 命令 `exit_code != 0`，或 SSH 拨号 / 握手 / 会话建立失败（`error` 给出原因；此时 `exit_code` 不返回） |
| `timed_out` | 达到 `timeout_seconds` 后被中止 |
| `canceled` | 响应取消请求被中止 |
| `lost` | 持有会话的实例关闭，或 `running` 任务超过 `20s` 没有心跳 |

终态不可逆：重复取消或迟到的回调不会覆盖已写入的终态与退出码。

默认运行参数：

| 参数 | 默认值 |
| --- | --- |
| 任务超时 `timeout_seconds` | 默认 `600s`，范围 `1`–`3600s`，超出返回参数错误 |
| 长轮询 `wait_seconds` | 默认 `0s`，范围 `0`–`25s` |
| 心跳周期 / 失联阈值 | 每 `5s` 刷新 `heartbeat_at`；超过 `20s` 无心跳视为 `lost` |
| 单 Server 最大并发任务 | `4`，超限拒绝启动；崩溃遗留的失联任务会在启动新任务前自动回收名额 |
| 单任务输出上限 | `stdout` + `stderr` 合计 `4 MiB`，单个存储块 `16 KiB`；超限后丢弃后续输出并置 `truncated = true`，命令继续运行到结束 |
| 单次读取上限 `max_bytes` | 默认 `64 KiB`，上限 `256 KiB`；实际返回最多可能多出一个 `16 KiB` 存储块 |
| 结果保留 | 任务进入终态后元数据与输出保留 `24h`；运行期间的兜底 TTL 为 `timeout_seconds + 24h` |

Redis 键（统一前缀 `neo-line:ssh-job:`）：

| 键 | 结构 | 说明 |
| --- | --- | --- |
| `neo-line:ssh-job:<job_id>:meta` | Hash | `job_id`、`server_id`、`host`、`command`（展示用，截断至 2000 字符）、`status`、`exit_code`、`error`、`owner_instance`、`created_at`、`started_at`、`finished_at`、`heartbeat_at`、`timeout_seconds`、`stdout_bytes`、`stderr_bytes`、`truncated` |
| `neo-line:ssh-job:<job_id>:out` | Stream | 每条记录含 `stream`（`stdout` / `stderr`）与 `data`；Stream ID 即 `cursor`。终态时会追加一条内部控制记录（`stream = ctl`）用于唤醒长轮询，不会返回给调用方 |
| `neo-line:ssh-job:<job_id>:ctrl` | Pub/Sub | 任意实例发布 `cancel`，持有会话的实例订阅并中止命令；同时在元数据中记录取消请求，由心跳兜底 |
| `neo-line:ssh-job:index` | Sorted Set | 全局任务索引，score 为创建时间戳，查询时惰性清理已过期成员 |
| `neo-line:ssh-job:server:<server_id>:index` | Sorted Set | 按 Server 的任务索引 |
| `neo-line:ssh-job:active:<server_id>` | Hash | 当前占用并发名额的 `job_id` |

错误处理：

- Redis 暂时不可用时异步任务工具快速返回 `ssh job store unavailable: ...`，不会静默降级或挂起。
- 目标 Server 不存在、未开启 `ssh.enabled`、`job_id` 不存在、`cursor` 格式非法、参数越界都会返回明确的错误信息。

审计：四个新工具的每次调用都写入 `audit_logs`，`resource_type` 为 `ssh`。`ssh_exec_start` 的 `resource_id` 为 `server_id` 并在 `metadata.command` 记录截断至 500 字符的命令；`ssh_job_get` 与 `ssh_job_cancel` 的 `resource_id` 为 `job_id`；`ssh_job_list` 在传入 `server_id` 时记录该值。

使用示例（Agent 视角）：

```text
ssh_exec_start {server_id: "srv_1", command: "apt-get -y upgrade", wait_seconds: 20}
  -> {job_id: "…", status: "running", stdout: "…", next_cursor: "1730-0"}
ssh_job_get   {job_id: "…", cursor: "1730-0", wait_seconds: 25}
  -> {status: "running", stdout: "<new output only>", next_cursor: "1731-0"}
ssh_job_get   {job_id: "…", cursor: "1731-0", wait_seconds: 25}
  -> {status: "succeeded", exit_code: 0, stdout: "…", has_more: false}
```

不在范围内：目标机 detached 进程（`nohup` / `tmux` / `systemd-run`，不支持重启后接管）、交互式终端（PTY / stdin）、Connect API 与 Web 界面、日志长期归档，以及按 MCP token 隔离任务可见性（沿用全局管理访问模型，责任通过 `audit_logs` 的 `token_prefix` 追溯）。

MongoDB `servers` 文档中的 SSH 子文档示例：

```yaml
ssh:
  enabled: true
  host: "10.0.0.12"   # 可选，缺省用 server.host
  port: 22            # 可选，缺省用全局默认
  user: "ops"         # 可选，缺省用全局默认
```

## 用户与鉴权

**状态：** 已实现

neo-line 提供基于 email + password 的用户系统，用于保护 Admin 相关接口。

用户信息存储在 MongoDB，登录会话 token 存储在 Redis：

- MongoDB `users`：账户信息，包含 `id`、`email`、`password_hash`、`role`、`created_at`、`updated_at`。密码使用 bcrypt 哈希存储，明文密码不会落库。
- Redis `neo-line:session:<token>`：登录后签发的 Bearer token 会话 JSON，包含 `token`、`user_id`、`email`、`role`、`created_at`、`expires_at`。Redis key 使用 `24h` TTL 自动过期。

运行行为：

- `email` 建立唯一索引，账户创建保持幂等。
- 登录成功后签发一个随机 token，默认有效期 `24h`。
- 请求 Admin 接口时在 `Authorization: Bearer <token>` 头中携带 token。
- token 缺失、无效或过期时返回 `401`。
- 登录失败按 `(email, 来源 IP)` 维度限流：同一 key 在 15 分钟窗口内累计 5 次失败后，后续登录返回 `resource_exhausted`，登录成功立即清空计数。限流状态为单机内存态，进程重启或多副本部署不共享。

### Admin 账户初始化

**状态：** 已实现

Admin 账户从运行环境初始化，环境是 admin 密码的权威来源：

- `ADMIN_PASSWORD`：必填。设置后服务启动时会创建或更新 admin 账户的密码哈希，因此修改该值即可轮换密码。未设置时跳过 admin 初始化，不改动已有账户。
- `ADMIN_EMAIL`：可选，默认 `admin@neo-line.local`。

该初始化逻辑在服务启动连接 MongoDB 和 Redis 后执行，同时确保 `users.email` 唯一索引存在。

### 认证 API

**状态：** 已实现

```text
AuthService.Login           # 公开，email + password 登录，返回 token
AuthService.GetCurrentUser  # 需鉴权，返回当前用户信息
AuthService.Logout          # 需鉴权，吊销当前 token
```

登录请求体：

```json
{
  "email": "admin@neo-line.local",
  "password": "your-password"
}
```

登录成功响应：

```json
{
  "token": "<bearer-token>",
  "expires_at": "2026-05-30T01:00:00Z",
  "user": { "id": "usr_...", "email": "admin@neo-line.local", "role": "admin" }
}
```

### 接口鉴权范围

**状态：** 已实现

- 公开接口：`GET /ping`、`AuthService.Login`、`SettingsService.GetSettings`、`StatusService.GetStatusOverview`。
- 需鉴权的接口：除上述公开 Connect procedure 外的所有 Connect API，包括 server / monitor / monitor group / notify group / MCP token 的读写操作、审计日志查询、SSH 远程执行、`SettingsService.UpdateSettings`、`AuthService.GetCurrentUser` 和 `AuthService.Logout`。
- 需 `admin` 角色的接口：在已登录的基础上，所有 mutating procedure（方法名以 `Create` / `Update` / `Delete` 开头）、`SshService`、`McpTokenService`、`DataService`、`GrafanaAlertService` 全部接口额外要求会话角色为 `admin`，否则返回 `permission_denied`。`AuthService`（登录、登出、查询当前用户）不受此限制。`GrafanaAlertService` 的四个方法虽然都是读操作，但按**服务**整体要求 admin，避免告警历史（含各服务器故障时间）对普通只读会话可见。
- `KubernetesService` 例外于上述 admin 规则，改由 Kubernetes 权限阶梯判定：`admin` 与 `k8s_operator` 为 `write`，`k8s_viewer` 为 `read`，其他角色无权限。详见 [Kubernetes 多集群管理](./kubernetes-multi-cluster.md)。

## Kubernetes 多集群管理

**状态：** 已实现（T1 底座 + T2 资源读取 + T3 临时修改 + T4 控制台只读视图 + T5 控制台写确认流 + T6 回归与文档收敛；集群连接已从静态配置迁移为 Web 控制台管理，见 [ADR-0010](./adr/0010-kubernetes-clusters-console-mongodb.md)）

在已登录的管理控制台与现有 MCP 入口提供多集群 Kubernetes 访问的统一底座。

- 集群连接由 `admin` 在 Web 控制台（`/kubernetes/clusters`）管理，持久化在 MongoDB `kubernetes_clusters` 集合（`id` 唯一索引 + `created_at` 降序索引），保存后**立即热生效、无需重启**。`config.yaml` 的 `kubernetes.clusters` 静态配置段与 `kubeconfig_path` / `kubeconfig_env` / `ca_cert_*` / `bearer_token_env` 已彻底移除，不保留兼容路径。
- 每集群具备唯一 `id`（不可变 slug，禁止 `*` 与保留路由段 `clusters`）、展示名、`enabled` 与**互斥**的认证方式：`kubeconfig`（上传/粘贴，可选 `kubeconfig_context`）、`api_server_token`，或 `api_server_client_cert`（mTLS）。
- 每集群构建独立 REST config 与 `Clientset`。凭据不跨集群复用，**不**读取 `KUBECONFIG` 或 `~/.kube/config`；凭据缺失或配置错误时该集群 fail-closed，其他集群与服务不受影响。
- 凭据以明文字段存于 MongoDB（沿用 [ADR-0001](./adr/0001-plaintext-secrets-in-mongodb.md)），全部标记 `json:"-"`；读接口**只返回布尔派生值**（`credential_configured` / `ca_configured`），响应、错误、结构化日志、审计记录、S3 归档与 `DataService` 配置导出均不含凭据。
- **安全边界**：禁止任何服务端本地文件路径与环境变量名；kubeconfig 扫描**整个文档**（不只选中 context），拒绝 `exec`、`auth-provider`、`tokenFile`、本地 CA/证书/私钥路径、`proxy-url` 与 impersonation；`api_server` 仅 http/https 且禁 userinfo/query/fragment。
- 凭据**只写不回显**：编辑时留空 = 保留原凭据，填写 = 轮换；轮换或 TLS/端点变更的在线探测失败**不覆写**旧凭据、旧端点与内存 `Clientset`。
- `insecure_skip_tls_verify` 在请求中为 proto3 `optional bool`（presence）：未传或传与已存值相同的值 = 不改变连接、不触发探测；传不同值才视为 TLS 变更并探测。这使「失联集群仅改名/启停」不会被一次注定失败的探测挡住。`api_server` 同样可更新，但需通过 URL 形状校验与在线探测。
- 控制台与 MCP 共享权限阶梯 `none` < `read` < `write` 与集群白名单。`McpToken` 新增 `k8s_permission` 与 `allowed_clusters`；历史 Token、静态 `MCP_AUTH_TOKEN` 与匿名本地开发路径默认 `none`。
- **权限矩阵区分两个服务**：`KubernetesClusterService`（集群连接 CRUD/启停/测试连接/context 解析）**严格 `admin` 独占**，`k8s_operator` / `k8s_viewer` 与 MCP Token 均无权；`KubernetesService`（集群资源读写）由权限阶梯判定，`admin` / `k8s_operator` 为 `write`，`k8s_viewer` 为 `read`。MCP **不暴露**任何集群连接或凭据管理工具。
- `KubernetesService.ListClusters` 与 MCP 工具 `k8s_list_clusters` 返回按调用者过滤的脱敏集群摘要；被拒绝的调用同样写入审计。
- 九个 `k8s_*` 工具在 Kubernetes 域服务已接线时**默认挂载**（含启动时 0 集群的部署）：0 集群时 `k8s_list_clusters` 返回空列表，其余工具 fail-closed。仅在能力完全未接线时不注册。
- 审计复用 `audit_logs`，为 K8s 操作写入 `cluster_id` / `namespace` / `resource_kind` / `resource_name` / `operation` / `permission` / `source` 等规范化元数据；集群管理操作写 `resource_type=kubernetes_cluster` 并附 `auth_type` / `enabled` / `credential_rotated` / 脱敏 `server_host`，每次调用**恰好一行**。
- 10 类资源的只读列表与详情（`Namespace`、`Node`、`Deployment`、`StatefulSet`、`DaemonSet`、`Job`、`CronJob`、`Pod`、`Service`、`Ingress`），Workload 详情可直接下钻到其所属 Pod；`Secret` 与 `ConfigMap` 不在可读类型内。
- 按 involved object 匹配的关联 Kubernetes Events；集群级资源（如 Node）跨命名空间查询。
- Pod 指定容器的当前与上一次运行日志：`tail_lines` 默认 200 / 上限 2000，内容上限 1 MiB 且在读取时生效，截断时返回 `truncated` 标记；容器不存在或没有上一次运行时给出明确错误。
- 详情响应中的注解经允许列表过滤，配置材料类 key 一律丢弃；Ingress 的 TLS 只暴露 Secret 引用名，不读取 Secret 内容。
- 临时修改：Deployment/StatefulSet/DaemonSet 改容器镜像与滚动重启，Deployment/StatefulSet 扩缩容（DaemonSet 明确拒绝），现有 Ingress 替换 `rules` 与 `tls` 引用并保留 `ingressClassName`、注解、标签等无关字段。
- 所有写操作必填 `resource_version`；版本过期或 K8s 返回 `409` 时返回明确冲突（附当前版本），不自动重试、不静默覆盖。
- 写响应显式区分 **API 受理**（`accepted` + 新版本 + `generation`）与 **立即回读的当前状态**（Workload rollout/副本进度、Ingress 实际保存路由），`traffic_verified` 恒为 false 并附说明。
- 写审计记录操作者、来源、集群、namespace、资源、操作与 `before`/`after` 规范化值，足以按原值手动恢复；成功、冲突、参数错误与越权均记录。
- 管理控制台顶栏「集群」入口（`/kubernetes`，受 `RequireAuth` 保护）：集群/资源类型/namespace 全部编码在 URL 中，切换集群即导航，旧集群的 namespace 与详情状态无法残留；Query Key 严格包含 `cluster_id`（命名空间级还包含 `namespace`），同名资源在两个集群间不会命中同一缓存。
- 管理控制台 `/kubernetes/clusters` 集群连接管理（**仅 `admin`** 可见入口与可访问；非 admin 直接访问显示明确说明且不发请求）：集群列表（连接方式、脱敏 `server_host`、启停开关、可用状态与受控原因、最近验证时间）、三 Tab 新增/编辑表单（kubeconfig 文件上传/粘贴 + Context 下拉、API Server + Token、API Server + mTLS）、表单内与列表「测试连接」、编辑留空保留凭据且永不回显旧凭据、带「不影响远端集群」说明的删除确认。增删改后同时失效管理列表与资源浏览器的集群缓存，`/mcp` Token 的 `allowed_clusters` 选项即时联动。
- 控制台只读视图：10 类资源列表与详情、Workload→关联 Pod 下钻、关联 Events，以及 Pod 指定容器的当前/上一次运行日志查看器（含 1 MiB 截断提示与「没有上一次运行」提示）。
- 控制台受控写交互：Deployment/StatefulSet 改镜像/扩缩容/滚动重启、DaemonSet 改镜像/滚动重启（不展示扩缩容）、现有 Ingress 路由与 TLS 编辑；每次提交前弹出确认弹窗展示**集群（名+ID）+ namespace + 资源 + 完整 before→after 差异**（Ingress 附逐行 diff），确认后才携带 `resource_version` 提交。
- 提交后分两层展示「API 已受理」与「回读的当前状态」：Workload 显示副本进度与 `rollout_status` 并在未收敛时每 4 秒回读，Ingress 显示已保存路由；均提示流量需操作者自行验证（`traffic_verified` 恒为 false）。
- 并发冲突（`Aborted` → 409，或本地拒绝过期版本的 400 文案）明确提示「资源已被其他操作修改」，只提供「重新加载最新状态」，**不提供重试**，杜绝静默覆盖。
- 审计页可展开 K8s `metadata`（集群/namespace/资源/操作/权限/来源/结果），写操作并排展示 before/after 供手动恢复，`rejected` 明确标注未写入；不提供一键自动回滚。
- MCP 页列出全部 9 个 `k8s_*` 工具（5 只读 + 4 写入）及单次调用语义，并在 Token 列表与生成/编辑弹窗中管理 `k8s_permission`（`none`/`read`/`write`）与 `allowed_clusters`；授予权限时必须显式选集群，空列表不是通配。
- 最小权限 RBAC：文档给出只读与可写两套 `ClusterRole` / `Role` / `ServiceAccount` 示例，覆盖 10 类只读 + 指定 Workload/Ingress 写权限，**不含任何 Secret 读取权限**。
- 跨集群回归：`air` / `tiger` 同名 namespace 与同名资源下的列表/详情/Events/日志/写入/审计/手动恢复均断言互不串集群（含双向 Ingress 写隔离），并做全功能凭据扫描；文档附「验收要求 → 测试」追踪矩阵与测试文件清单，两者由 Go 测试守卫不会腐化。
- 操作者验收：文档提供 `air` 只读/写入/Ingress/并发冲突/审计恢复、`air`+`tiger` 同名隔离、凭据边界与 MCP 入口共 8 组手动验收步骤。

详细配置、权限矩阵、入口契约、控制台视图、RBAC 示例、MCP 调用示例与操作者验收步骤见 [Kubernetes 多集群管理](./kubernetes-multi-cluster.md)。

## Monitor 分组

**状态：** 已实现

Monitor 可以归入零个或多个分组（`MonitorGroup`），分组扁平、不支持嵌套，同一个 monitor 可以同时属于多个分组。

运行行为：

- 分组存储在 MongoDB `monitor_groups` collection 中，`name` 字段全局唯一。
- 分组支持 `sort_order` 排序字段，默认值为 `0`；启动时会为历史分组补齐缺失的 `sort_order: 0`。列表、状态页和分组选择 UI 按 `sort_order ASC, created_at DESC` 展示。
- 监控项的 `group_ids` 字段在 `monitors` 文档上以数组形式持久化，并建有多键索引以便按分组列表 monitor。
- 创建或更新 monitor 时，会校验 `group_ids` 中的每个 ID 是否存在；不存在时返回 `400`，错误信息包含 `ErrInvalidGroupIDs`。
- 删除分组会从所有 monitors 的 `group_ids` 中 `$pull` 掉该 ID，monitor 自身不会被删除。

分组用于：

- 在 UI 上跨 server 聚合展示监控项。
- 配置分组级别的告警策略（见下文）。

## 告警

**状态：** 已实现（基于分组 alert policy 的多通道派发）

告警按"分组级 AlertPolicy"驱动：调度器在每次探测完成后，如果 monitor 状态发生变化，会查询其所属的每个分组的 `AlertPolicy`，对启用且匹配条件的分组逐个派发通知。

派发为 best-effort：通道调用失败仅记日志，不阻塞调度器主流程和 `monitor_results` 写入。

AlertPolicy 字段：

- `enabled`：是否启用告警；为 `false` 时该分组永不派发。
- `on_down`：monitor 状态变为 `Down` 时派发。
- `on_recover`：非健康状态恢复为 `Healthy` 时派发；首次探测得到 `Healthy` 不算恢复。
- `on_warning`：monitor 状态变为 `Warning` 时派发。
- `on_critical`：monitor 状态变为 `Critical` 时派发。
- `min_interval_seconds`：同 `(group, monitor)` 维度的派发节流窗口；`0` 或未填表示不节流。恢复（变为 `Healthy`）不受节流限制，并会重置节流窗口，确保恢复通知和恢复后的新故障都能立即派发。
- `notify_group_ids`：引用的通知组 ID 列表（见下文「通知组」）。派发时解析这些通知组并汇总它们的全部通道。为空时该分组不向任何通道派发。

## 通知组

**状态：** 已实现

通知组（`NotifyGroup`）是一组可复用的通知通道，独立于 monitor 分组存在。分组的 `AlertPolicy` 通过 `notify_group_ids` 引用一个或多个通知组来派发告警，多个分组可以共享同一个通知组。

运行行为：

- 通知组存储在 MongoDB `notify_groups` collection 中，`name` 字段全局唯一。
- 创建或更新 monitor 分组时，会校验 `alert_policy.notify_group_ids` 中的每个 ID 是否存在；不存在时返回 `400`，错误信息包含 `ErrInvalidNotifyGroupIDs`。
- 删除通知组会从所有 monitor 分组的 `alert_policy.notify_group_ids` 中 `$pull` 掉该 ID，并从所有 ManagedCertificate 的 `notify_group_ids` 中移除该 ID；分组与证书本身不会被删除。
- 派发时，调度器解析分组引用的每个通知组，汇总它们的 `channels` 后逐个发送；无法解析的通知组仅记日志并跳过。

NotifyGroup 字段：

- `id`：通知组 ID（`ntf_` 前缀）。
- `name`：全局唯一名称。
- `description`：可选描述。
- `channels[].type`：通道类型，支持 `webhook`、`telegram`、`discord`、`mastodon`。
- `channels[].target`：通道目标，含义随类型而定。
- `channels[].extra`：附加参数，含义随类型而定。

各通道类型的字段约定：

| type | target | extra |
| --- | --- | --- |
| `webhook` | 接收 POST 的 URL | 作为附加 HTTP header 写入请求头 |
| `telegram` | Chat ID | `bot_token`（必填）Bot 令牌 |
| `discord` | Discord Webhook URL | 无 |
| `mastodon` | 实例地址 | `access_token`（必填）；`visibility`（可选，默认 `unlisted`） |

`webhook` 通道发送完整 JSON payload；`telegram`、`discord`、`mastodon` 发送一条人类可读的文本消息。

### Monitor 告警与证书事件的区别

Monitor 告警与证书生命周期通知**复用同一组 NotifyGroup 通道 adapter**（webhook / Telegram / Discord / Mastodon），但**领域语义与 payload 完全独立**：

| 维度 | Monitor 告警 | 证书事件 |
| --- | --- | --- |
| 触发来源 | MonitorGroup `AlertPolicy` + 探测状态变化 | ManagedCertificate `notify_group_ids` + Issue/Renew/有效性 |
| Webhook JSON | `monitor_id`、`previous_status`、`current_status`、`group_id` 等 | `event_type`、`managed_certificate_id`、`certificate_name`、`active_validity` 等 |
| 健康语义 | `Healthy` / `Warning` / `Critical` / `Down` | `Missing` / `Valid` / `RenewalDue` / `Expired` / `Revoked` |
| 节流 | `(group_id, monitor_id)` + `min_interval_seconds` | 失败首次立即；持续失败每 24 小时；7 天/过期各一次；恢复不受失败节流影响 |
| 持久化 | 进程内节流（monitor 路径） | MongoDB `managed_certificates.notification_state` |

证书事件类型包括：首次 Issue/Renew 失败、持续失败 24 小时提醒、失败后恢复、active 剩余 7 天提醒、进入 Expired。通道发送失败仅写入 `last_notification_warning`，**不改变** ACME operation 状态或 active/previous 版本。

通知组 API：

```text
NotifyGroupService.ListNotifyGroups    # 列出通知组
NotifyGroupService.CreateNotifyGroup   # 创建通知组
NotifyGroupService.GetNotifyGroup      # 查询单个通知组
NotifyGroupService.UpdateNotifyGroup   # 更新通知组
NotifyGroupService.DeleteNotifyGroup   # 删除通知组
```

Webhook payload 示例：

```json
{
  "monitor_id": "mon_...",
  "monitor_name": "api-url-health",
  "server_id": "srv_...",
  "previous_status": "Healthy",
  "current_status": "Down",
  "occurred_at": "2026-05-30T08:12:34Z",
  "group_id": "grp_...",
  "group_name": "prod-edge"
}
```

未来增强：

- 更多 channel 类型（Slack、Email、PagerDuty）。
- 持久化告警历史到 `alert_events` collection。
- 分组级权限控制。
- 分组级 HealthStatus 聚合。

## MongoDB 存储

**状态：** 已实现（基础配置与查询 collection）

MongoDB 是 neo-line 监控业务配置和运行结果的主要存储。

需要存储以下数据：

- Server metadata
- Monitor 配置
- Monitor 当前状态
- Server 当前状态
- 探测结果历史
- Server 状态变化事件
- TLS 证书信息
- 告警事件

初始 collection 建议：

- `servers`：server metadata、启用状态和当前健康状态
- `monitors`：monitor 配置、启用状态、探测参数和阈值
- `monitor_results`：每次探测的结果历史
- `server_events`：server 状态变化事件
- `tls_certificates`：TLS 证书快照和有效期信息
- `alert_events`：告警触发和恢复事件

读取规则：

- 调度器只调度 MongoDB 中 `enabled = true` 的 server 和 monitor。
- 探测 worker 执行前应使用当前有效的 monitor 配置。
- API 查询当前状态时应读取 MongoDB 中的最新状态字段或最近结果。
- 探测完成后应将结果、状态变化和证书信息写回 MongoDB。

## S3 历史归档

**状态：** 已实现（可选）

除了写入 MongoDB，探测结果还可以**额外**归档到 S3 或任意 S3 兼容对象存储（如 MinIO），用于长期历史记录。MongoDB 仍是唯一权威来源，S3 归档是尽力而为的旁路副本。

运行行为：

- 仅当 `archive.client_key` 指向 Butterfly 配置中的 `store.s3.<key>` 时启用；未配置时为 no-op。
- 调度器在结果成功写入 MongoDB 后，再把该结果交给归档器，**不会**因为 S3 慢或不可用而阻塞、失败主写入路径。
- 结果在内存中缓冲并按批刷写为 NDJSON（每行一条结果）对象，避免每次探测都产生一个小对象。
- 刷写触发：攒够 `archive.batch_size` 条，或经过 `archive.flush_interval_seconds` 秒，二者先到先刷；进程退出时排空缓冲并执行最后一次刷写。
- 内存缓冲有上限（10000 条）。当 S3 持续不可用导致缓冲写满时，丢弃最旧的结果并记录告警，保证内存不会无限增长。
- 刷写失败时保留该批数据，由下一次定时刷写重试（编码失败等永久性错误除外）；重试期间暂停按条数触发的刷写，避免 S3 故障时每条结果都触发一次上传尝试。退出时的最后一次刷写只尝试一次，失败则放弃，保证进程关停不被不可用的后端阻塞。

对象布局（按 UTC 时间分区）：

```text
<prefix>/YYYY/MM/DD/HH/<unix_millis>-<count>-<rand>.jsonl
```

配置示例（Butterfly 配置文件）：

```yaml
store:
  s3:
    archive:
      endpoint: "s3.amazonaws.com"
      region: "us-east-1"
      bucket: "neo-line-archive"
      access_key_id: "AKIAIOSFODNN7EXAMPLE"
      secret_access_key: "wJalrXUtnFEMI/K7MDENG"
      use_ssl: true
      use_path_style: false

archive:
  client_key: "archive"
  prefix: "monitor_results"
  batch_size: 100
  flush_interval_seconds: 60
```

配置项说明：

- `store.s3.<key>`：Butterfly 的 S3 客户端配置，详见 [Butterfly S3 文档](https://butterfly.orz.ee/stores/s3.html)。支持 AWS S3 和任意 S3 兼容存储（MinIO 等，需 `use_path_style: true`）。
- `archive.client_key`：选择上面 `store.s3.<key>` 中的客户端；为空时不启用归档。
- `archive.prefix`：对象 key 前缀，默认 `monitor_results`。
- `archive.batch_size`：单批最大结果数，默认 `100`。
- `archive.flush_interval_seconds`：刷写间隔秒数，默认 `60`。

## Web Dashboard

### Dashboard 支持

**状态：** 已实现

登录态 Web Dashboard 位于 `/dashboard`，用于内部运维总览。当前实现不新增单独后端聚合接口，而是复用现有 Connect API：

- `StatusService.GetStatusOverview`：读取状态页同源的 monitor group / server / monitor / uptime 聚合数据。
- `ServerService.ListServers`：统计 server 数量与健康状态分布。
- `MonitorGroupService.ListMonitorGroups`：统计分组与启用的 alert policy。
- `NotifyGroupService.ListNotifyGroups`：统计通知组数量。
- `AuditLogService.ListAuditLogs`：展示最近操作审计。

页面内容：

- Server / monitor / 活跃异常 / 24h 可用率 / 告警策略摘要卡片。
- 异常监控列表，按 `Down > Critical > Warning > Unknown` 优先级排序，并链接到 monitor 详情页。
- TLS 证书关注列表，展示已进入 warning 阈值的 TLS monitor。
- Monitor 状态分布条。
- 最近审计日志和常用运维入口。
- 登录成功后默认进入 `/dashboard`；公开状态页仍保留在 `/`。

未来增强：

- 独立 `DashboardService` 聚合接口，减少前端多请求。
- 延迟趋势图。
- 告警历史。

## 证书管理（ACME，已实现）

### DNSProviderAccount（Cloudflare）

**状态：** 已实现（#14 纵向路径）

Admin 可在 Web 控制台「证书 → DNS 账户」或通过 `DNSProviderAccountService` 管理可复用的 Cloudflare DNS-01 凭据：

- 首版仅支持 `provider: cloudflare`。
- 创建或轮换 Token 前调用 Cloudflare verify API；失败时不保存新 Token，轮换失败时保留旧 Token。
- 读取接口与审计日志不返回 Token 明文；更新时空 `api_token` 保留现有 Secret。
- `propagation_timeout_seconds` 默认 **120** 秒，范围 **30–900** 秒。
- Cloudflare Token 需具备目标 Zone 的 **Zone:Read** 与 **DNS:Edit** 权限。
- DNS-01 默认在原始 `_acme-challenge.<domain>` 创建精确 TXT，不跟随通配符 CNAME；显式 ACME CNAME 委派可通过 `LEGO_DISABLE_CNAME_SUPPORT=false` 按进程启用。

详见 [证书管理 — DNS 账户](./certificate-management-dns-accounts.md) 与根目录 [CONTEXT.md](../CONTEXT.md)。

### CertificateIssuer（ACME 账户）

**状态：** 已实现（#16）

Admin 可在 Web 控制台「证书 → ACME Issuer」或通过 `CertificateIssuerService` 管理命名 ACME 签发账户：

- 内置 preset：Let's Encrypt 生产 / Staging、ZeroSSL、Google Public CA；另支持自定义 HTTPS Directory（系统根信任，不支持私有 Root CA）。
- 创建前必须显式同意 Directory 元数据中的 Terms of Service；持久化 ToS URL 与 agreed-at。
- 创建后异步注册 ACME account，状态为 Pending / Ready / Failed；只有注册响应包含非空 account URI 并完成持久化后才进入 Ready。
- Issue / Renew / Revoke 从 MongoDB 恢复 account URI，作为 ACME JWS `kid` 复用注册账户；缺少 URI 的旧 Ready 数据拒绝使用。
- 注册任务继承证书 manager 生命周期并纳入优雅关闭等待；关闭中断时写入脱敏 Failed 状态，允许 Admin 后续重试。
- Failed 可修正邮箱、Directory、EAB、account key 并重试；Ready 仅允许修改显示名称。
- account key、EAB 与内部 `account_uri` 存入 MongoDB，读取接口、审计日志与运行日志均不返回。
- 删除仅本地级联，不调用远端 account deactivation。

详见 [证书管理 — ACME Issuer](./certificate-management-issuers.md)。

### ManagedCertificate（desired config）

**状态：** 已实现（#17）

Admin 可在 Web 控制台「证书 → 托管证书」或通过 `ManagedCertificateService` 管理证书 desired config：

- 名称全局唯一；`id` 自动生成（`mcert_` 前缀）。
- 有序 `domains`（≤100）：trim、小写、IDNA、去尾点、泛域名校验、去重；**第一个为主域名**。
- 引用 **Ready** CertificateIssuer 与存在的 DNSProviderAccount；可选 NotifyGroup 与 Server（**允许零 Server**）。
- 密钥类型 **EC P-256**（默认）或 **RSA-2048**；`renew_before_days` 默认 **30**；`auto_renew_enabled` 默认 **true**。
- **自动续期（#22）：** 独立 certificate reconciler 每小时扫描 RenewalDue 证书并提交 Renew（使用 active 快照）；有效续期窗口 `min(renew_before_days, 有效期/3)`；手动「续期 active」与「签发新版本」语义分离。
- 创建成功后自动提交 **Pending Issue** operation；重复提交运行中 Issue 返回现有 operation。
- 尚无 active version 时 `active_validity` 为 **Missing**，bundle 不可用。
- Operation 进行中禁止修改签发字段；名称、Server 分配与 NotifyGroup 仍可更新。
- desired 更新使用字段级原子写入，不覆盖并发激活的 active/previous 版本或通知节流状态。
- DNS-01 每次 `Present` 成功后立即把该 TXT 写入 operation 的 `pending_txt_records`；写入失败时中止 attempt 并尽力清理刚创建的 TXT。
- 读取响应不含 DNS/EAB/account key/私钥 secret。

领域区别：**ManagedCertificate**（期望配置与版本容器）、**CertificateVersion**（一次成功签发的不可变 bundle）、**CertificateInfo**（Monitor TLS 探测快照，与托管生命周期独立）。

详见 [证书管理 — 托管证书](./certificate-management-managed-certificates.md)。

### Server 分配与 CertificateAccessToken

**状态：** 已实现（#19）

- Admin 在托管证书详情页分配/取消分配多台 Server；变更立即写入 MongoDB，**不触发**额外签发。
- `CertificateAccessTokenService` 按 Server 创建、列出、删除 token；全部方法要求 admin。
- Secret 前缀 `nlct_` + 高熵随机值；MongoDB 仅存 SHA-256 hash、短 prefix 与元数据；明文仅创建时返回一次。
- 名称在同一 Server 内唯一；可选 `expires_at`；过期 token 保留列表直至删除；多台 Server 可同时持有多个 token 以支持轮换。
- 删除 Server 级联删除其 token 并从所有证书的 `server_ids` 移除该 Server；ManagedCertificate 保留。
- Server 详情「证书授权」Tab：已分配证书列表 + token 管理与一次性 secret / 吊销确认。

详见 [证书管理 — 访问 Token 与 Server 分配](./certificate-management-access-tokens.md)。

### ServerCertificateService（Server 分发）

**状态：** 已实现（#20）

- 独立 Connect 服务 `ServerCertificateService`：`ListCertificates` + `GetCertificateBundle`。
- 仅 `Authorization: Bearer nlct_*`；Admin session 与 MCP token 拒绝。
- Hash 查 token → Server ID；List 只返回获授权证书；Get 原子返回 active fullchain + PKCS#8 private key + metadata。
- 不存在/未授权统一 `not_found`；已授权但无可分发 active 为 `failed_precondition`。
- 过期未吊销 active 可下载（`Expired`）；`revoke_pending` / 已吊销阻止下载。
- Bundle 响应 `Cache-Control: no-store`；Connect JSON bytes 为 Base64。
- Redis 按 token **120 次/分钟**，Redis 故障 fail-open；Mongo 鉴权 fail-closed。
- 成功 bundle 下载与全部鉴权失败写 audit；成功 List 仅 metrics/日志。

详见 [证书管理 — Server 分发](./certificate-management-server-distribution.md)。

### 证书生命周期通知（#24）

ManagedCertificate 通过 `notify_group_ids` 引用 NotifyGroup；创建/更新校验 ID；删除 NotifyGroup 仅从证书引用中移除。事件包括首次失败、24 小时持续失败提醒、恢复、7 天临期与 Expired；节流状态持久化于 `notification_state`。详见 [托管证书 — 通知](./certificate-management-managed-certificates.md#证书生命周期通知)。

### 吊销与安全破坏性操作

**状态：** 已实现（#25）

- `SubmitRevokeVersion`：对 active/previous 异步 ACME 吊销；接受后立即 `revoke_pending` 停分发；Mongo lease + 退避重试；CA 失败保持阻止。
- RFC 5280 reason 可选，默认 unspecified；吊销 active 不自动回滚/issue。
- `DeleteManagedCertificate`：零 Server 分配且无运行 operation；级联本地 desired/versions/ops；不隐式 CA 吊销；保留 audit_logs。
- Issuer/DNS 删除：被 desired/active/previous 引用时 `failed_precondition`。
- `auto_renew_enabled=false` 仅停止 reconciler；active 仍可下载，手动 Issue/Renew 可用。
- UI：Revoke / 激活过期 previous / 本地 Delete 使用独立确认文案。

详见 [证书管理 — 停用/吊销/回滚/删除](./certificate-management-destructive-operations.md)。

### 证书运维、指标与范围

**状态：** 已实现（#27）

- 中文运维文档：[默认值、Mongo Secret 假设、CA/EAB、metrics](./certificate-management-operations.md)。
- 明确 [首版 out-of-scope 边界](./certificate-management-out-of-scope.md)（无 REST 文件端点、无 Server agent/CLI、无 MCP 证书 tools、无公开状态页证书字段、无 TLS Monitor 自动关联等）。
- 领域 glossary：[CONTEXT.md](../CONTEXT.md)；架构决策：[docs/adr/](./adr/)。
- 跨模块 lifecycle smoke 测试与 Connect 五服务契约测试覆盖完整签发、续期、分发、吊销与删除路径（fake ACME/DNS/notifier/clock）。

## 公网 IP 追踪与历史（只读）

**状态：** 已实现（KON-298 / ZOO-12）

按 Server 追踪一个 DDNS 主机名的 IPv4/IPv6 地址集合，在 Server 详情页展示当前地址、观测健康与分页变更历史。

功能边界（重要）：

- 只记录 **DNS `A` / `AAAA` 观测值**，**不代表**云端实际公网地址。
- **绝不触发换 IP**，与 ZOO-11 换 IP 功能完全独立，不修改 `servers` 文档结构或 `server.proto`。
- 首版**只读**：历史不可由客户端新增、修改或删除。

核心能力：

- **DDNS 追踪配置**：每 Server 1:1 配置 DDNS 主机名、采样间隔（60–86400 秒，默认 300）与启停；主机名校验拒绝纯 IPv4/IPv6 与非法域名。
- **当前观测**：最后有效 IPv4/IPv6 集合、观测健康（`Unknown` / `Healthy` / `Error`）、连续失败次数、错误摘要、最近观测/成功时间、观测 TTL、下次采样时间。
- **变更历史**：仅在地址集合首次建立或实际变化时追加；支持分页与按 `operation_id` 过滤；`change_source` 恒为 `Unknown`（DNS 采样无外部证据）。
- **管理员手动刷新**：仅对已配置 DDNS 的 Server 重新观测一次，与后台多副本采样 lease 互斥；**失败保留最后有效值且不写历史**，不误报换 IP。
- **多副本安全**：MongoDB 每 Server 原子租约 + CAS 版本，同一 Server 不会被两个副本同时观测。
- **MCP 三工具**：只读 `get_server_ip` / `list_server_ip_history`；写操作 `refresh_server_ip` 需**独立操作授权**（`server_ip_refresh_grants` 按 token 授权，或独立 `MCP_IP_REFRESH_TOKEN` + `X-IP-Refresh-Token`），**默认 fail-closed 拒绝只读与匿名调用者**，且落独立审计 `ResourceType="server_ip_refresh"`。

MongoDB 集合：`server_ip_trackers`（`server_id` 唯一）、`server_ip_history`（TTL 索引 `ttl_observed_at`，**默认保留 365 天**，可配置 `ip_history.retention_days`）、`server_ip_refresh_grants`（`mcp_token_id` 唯一）。

调度默认值：DNS TTL 夹紧到 **60–300 秒**；失败退避从 60 秒起翻倍、上限 300 秒；`server_ip_trackers` **永久保留**最后有效值，不因历史过期丢失。

可见性：公开状态页（`StatusService.GetStatusOverview`）**零暴露**；Connect `ServerIPHistoryService` 全量 8 个方法**仅 Admin**；前端面板对非 admin 不渲染且不发出请求。

详见 [公网 IP 追踪与历史](./server-ip-history.md)。

## 未来增强

### 更多探测类型

**状态：** 未来增强

后续可以扩展更多协议或场景：

- ICMP ping
- UDP 端口探测
- gRPC health check
- DNS query check
- 自定义脚本探测

## 开发说明

新增功能时需要同步更新文档：

1. 更新本文档中的功能状态。
2. 如果新增 API，需要补充 API 文档。
3. 如果新增配置项，需要补充 MongoDB 字段说明和默认值。
4. 记录运行行为，例如端口、超时时间、重试次数、SNI 行为、证书阈值和默认值。
