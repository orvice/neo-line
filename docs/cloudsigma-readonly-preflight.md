# CloudSigma Clark 只读接入与 PH1 换 IP 预检

本文档说明 neo-line 的 CloudSigma Clark 只读接入能力：受保护的凭据引用、区域与端点
白名单、PH1 换 IP 前置预检、受控本地实例绑定配置、仅管理员可用的只读 Admin API 与
三个只读 MCP 工具。

关联规格：`ZOO-14`（本能力）、`ZOO-11`（V1 换 IP 契约，本文档不改动它）。

## 1. 目标与功能边界

### 1.1 提供什么

- 以**只读**方式读取 CloudSigma Clark 区域中**已绑定**实例的身份、公网 IPv4 分配
  模式、订阅与挂载盘信息。
- 输出**严格脱敏**的 PH1 预检结论，判断某实例是否具备进入受控换 IP 流程的前置条件。
- 通过**仅管理员**可用的 Admin HTTP API 与 MCP 工具暴露上述结果。
- 全程使用本地 mock 与虚构数据完成测试，不连接真实供应商。

### 1.2 明确不做

- **不做前端**：`front/` 无任何改动，本能力没有 Web UI。
- **不执行任何云端写入**：不购买、不停机、不改网卡、不释放 IP、不自动换 IP。
- **不修改 V1 换 IP 契约**：`ZOO-11` 的 `internal/iprotation/`、`proto/` 与
  `internal/connectapi/` 换 IP 服务未被本能力修改。
- **不连接真实供应商**：运行时不访问任何真实 CloudSigma 端点以外的地址；测试期
  间完全不访问网络。
- **不替代人工审批**：预检结论只是前置条件，不是执行授权。

## 2. 受保护凭据引用（D2）

绑定配置**只保存命名引用**，不保存凭据本身。

### 2.1 引用格式

`credential_ref` 必须是 1–64 位小写字母、数字、`_`、`-`，且首尾为字母或数字。
`env`、`file`、`http`、`basic`、`token`、`plaintext` 等前缀被保留并拒绝，因此引用
本身无法携带 scheme、路径或内联用户名密码。

### 2.2 环境变量约定

每个引用解析为两个环境变量：

```
NEOLINE_CLOUDSIGMA_<REF>_EMAIL
NEOLINE_CLOUDSIGMA_<REF>_PASSWORD
```

其中 `<REF>` 为引用**大写**并把 `-` 换成 `_`。例如 `credential_ref: "clark-prod"`
对应：

```
NEOLINE_CLOUDSIGMA_CLARK_PROD_EMAIL=ops@example.com
NEOLINE_CLOUDSIGMA_CLARK_PROD_PASSWORD=<API 密码>
```

要点：

- 解析器只认**绑定文件中声明过的**引用。未声明的引用在加载阶段即被拒绝，运行时
  也无法解析，因此无法借引用读取任意环境变量。
- 凭据在**每次请求前**解析，不缓存。解析失败时请求不会发出。
- 凭据不会进入 JSON 序列化、日志或错误字符串：`Credential` 类型实现了
  `String`/`GoString`/`Format`，且 `MarshalJSON` 直接返回错误。
- 支持 CloudSigma API v2 的 HTTP Basic Auth（邮箱 + API 密码）。

## 3. 区域与只读端点白名单（D3）

### 3.1 区域

| 区域 | API 根 |
| --- | --- |
| `crk`（Clark） | `https://crk.cloudsigma.com/api/2.0/` |

区域表编译在代码中，**没有**自定义 API URL 的配置入口。非 `crk` 区域在加载阶段
即被拒绝，不会回落到默认值。

### 3.2 端点白名单

| 端点 | 用途 | 条件 |
| --- | --- | --- |
| `GET servers/{uuid}/` | 实例详情 | 固定为绑定的 `instance_uuid` |
| `GET ips/detail/` | IP 清单 | 无条件（带 `limit=0`） |
| `GET ips/{ip}/` | 单个 IP | 地址必须是 IPv4 字面量 |
| `GET drives/{uuid}/` | 磁盘详情 | **仅当该盘出现在目标实例的挂载清单中** |
| `GET subscriptions/{id}/` | 订阅详情 | **仅当该订阅出现在目标实例所持 IP 上** |

后两个是**有条件按需只读**端点。归属证明（`OwnedResources`）只能由目标实例自身的
服务器详情与 IP 清单推导，字段不导出，无法从请求参数构造。跨实例或未声明的资源在
**发出请求前**即被本地拒绝。

若 Clark 不支持某按需端点（405/501）或对已归属资源返回 404，客户端返回
**不可确认**状态（`ErrUnsupportedEndpoint` / `ErrUnconfirmed`），上层标记为
`unknown`，**不会**退化成宽泛扫描。

### 3.3 双层防写护栏

1. **构造层**：所有路径由类型化方法给出，调用方无法传入自由路径或 HTTP 方法。
2. **传输层**：`RoundTripper` 独立复核方法、URL、主机、路径与请求体，只信任自己
   验证过的结果。两层不共享状态，未来重构漏掉一层时另一层仍会拦截。

此外：

- 仅允许 `GET`；`POST`/`PUT`/`PATCH`/`DELETE` 等一律拒绝。
- 拒绝重定向（`CheckRedirect` 显式报错），防止 `Authorization` 头被重放到其他主机。
- 查询参数只允许 `limit` 与 `offset`；请求体一律拒绝。
- 生产 transport 禁用代理、禁用 keep-alive、TLS 最低 1.2，并限制拨号/握手/响应头
  超时与响应体大小（默认 1 MiB）。

## 4. 公网 IPv4 分配模式与 D4 预检口径

### 4.1 分配模式只来自云端字段

`ip_v4_conf.conf` 是分配模式的**唯一**权威来源，取值为 `dhcp`、`static`、`manual`。

> **重要**：`static` 地址同样经 DHCP 下发给来宾系统。因此**不能**从来宾系统内部的
> DHCP 迹象推断云端模式。本能力只读云端 API 字段，不做任何来宾侧推断。

判定规则：

- `ip_v4_conf` 为 `null` → **不完整数据**（`unknown`），**不是**隐式 `dhcp`。
- 没有任何非私有网卡 → `unbound`。
- 有非私有网卡但其定义为空 → `unknown` / `incomplete`。
- 多个公网 IPv4 网卡冲突 → `unknown_mode`。

### 4.2 D4 结论口径

**唯一允许 `ChangeAllowed = true` 的条件**：

- 身份与资源归属完整核实，**且**
- 明确确认**无临时盘依赖**，**且**
- 所有只读预检项通过，**且**
- `ip_v4_conf.conf == "dhcp"`，且无订阅冲突

该结果标记为**候选（candidate）**，并同时输出：

- `candidate_not_authorization: true`
- 固定声明字段 `disclaimer`，原文为：

> 候选仅表示只读预检通过，不是执行授权，也不保证获得新 IP；本模块不执行任何变更，
> 实际换 IP 仍需人工按受控流程审批。

**一律强制 `ChangeAllowed = false` 的条件**：

| 原因码 | 含义 |
| --- | --- |
| `static_assignment` | 静态地址（含经 DHCP 下发） |
| `manual_assignment` | 手动分配 |
| `unbound` | 无公网 IPv4，或 IP 清单未绑定该实例 |
| `identity_mismatch` | uuid 不符、运行 IP 与预期不符、多公网 IP 冲突 |
| `ephemeral_drive` | 存在临时盘（停机丢数据） |
| `ephemeral_unconfirmed` | 无法排除临时盘依赖 |
| `unauthorized` | 凭据或区域被拒 |
| `incomplete_data` | 必需数据缺失 |
| `unknown_mode` | 分配模式不是已知取值 |
| `subscription_conflict` | 订阅状态与分配模式矛盾 |
| `subscription_unconfirmed` | 订阅状态无法确认 |
| `multiple_public_ipv4` | 多公网 IPv4，目标地址不唯一 |
| `upstream_failure` | 超时 / 5xx / 限流 / 网络错误 |
| `malformed_response` | 上游响应无法解码 |

### 4.3 Fail-closed 细节

- **本地介质优先**：`local`、`local_nvme`、`nvme`、`local_ssd` 等宿主本地存储即使
  上游标志为 `is_ephemeral: false` 也判为临时盘并阻断，因为数据物理上在计算节点，
  停机即丢。自相矛盾的上游数据不会被读成「可安全停机」。
- **介质字段两处都查**：`storage_type` 可能出现在 drive 顶层、`runtime` 内或两者都有。
  任一处命中本地介质即判为临时盘；只读 `runtime` 会让顶层声明的本地盘漏过。
- **无运行期公网 IPv4 即不完整**：已配置公网 NIC 但 `PublicAddresses()` 为空（`stopped`
  实例，或上游响应缺失 `nic.runtime.ip_v4` 与 `server.runtime.nics`）时判为
  `incomplete_data`、`Bound = false`、`SubscriptionStatus = "unknown"`。没有运行地址
  就无法与 IP 清单交叉核对归属与订阅，因此不得放行——即使绑定了
  `expected_public_ipv4` 也一样。
- **多公网地址从两处来源判定**：`len(publicNICs) > 1 || len(PublicAddresses()) > 1`
  即判 `multiple_public_ipv4`。只数每张 NIC 的配置与 runtime 会漏掉「两张 dhcp NIC
  均无 per-NIC runtime、地址只出现在服务器级 runtime」这一形态。
- **清单是绑定权威**：实例运行地址若在 IP 清单中归属其他实例，则绑定视为未核实，
  不只信 runtime 块。
- **清单截断不可当作「不存在」**：若 `meta.total_count` 大于返回对象数，说明清单被
  截断，缺失项不能读成「账户没有该地址」，判为 `incomplete_data`，且**不会**回退成
  第二次请求。
- **归属矛盾即身份不符**：drive 的 `mounted_on` 非空且不含目标实例、或订阅的
  `subscribed_object` 非空且不匹配目标地址，均判 `identity_mismatch`。
- **归属证明绑定到实例**：`OwnedResources` 记录其来源实例，`GetDrive` /
  `GetSubscription` 校验它与当前客户端的绑定实例一致；跨实例复用证明直接拒绝且零请求。
- **防御性兜底**：若某路径既无阻断原因又不满足候选全部前置，结论强制为
  `incomplete` 且 `ChangeAllowed = false`。零值报告同样不可放行。
- **身份核实可被后续检查推翻**：drive 或订阅阶段发现的矛盾会清除
  `identity_verified`，不会保留早前检查的旧值。
- **未知原因码视为阻断**：未来新增码不会静默放行。

## 5. 受控本地实例绑定配置

### 5.1 默认关闭

在 `config.yaml` 中 `cloudsigma.bindings_path` **为空时不启用**：不挂载 Admin API、
不注册 MCP 工具、不构造任何上游客户端，且不影响现有服务启动。

```yaml
cloudsigma:
  bindings_path: "/etc/neo-line/cloudsigma-bindings.yaml"
  timeout_seconds: 15          # 单次上游请求超时，默认 15
```

### 5.2 绑定文件格式

```yaml
bindings:
  - server_id: "srv-example-01"                       # NeoLine 侧 server id
    region: "crk"                                     # 仅支持 Clark
    instance_uuid: "4e31777b-92b5-4633-9f31-c28443a63cfd"
    credential_ref: "clark-prod"                      # 对应 NEOLINE_CLOUDSIGMA_CLARK_PROD_*
    expected_public_ipv4: "198.51.100.24"             # 可选，用于检测静默改号
    enabled: true                                     # 仅显式 true 时生效
```

> 以上为**虚构示例**。`198.51.100.0/24` 属 RFC 5737 文档地址段，请勿写入真实凭据
> 或真实公网 IP。

### 5.3 加载校验

加载阶段（严格 YAML 解码，未知字段即报错）拒绝：

- **重复 `server_id`**（`enabled: false` 的条目同样参与查重，无法用「一个启用 + 一个停用」重复声明同一台实例）
- **非白名单区域**（非 `crk`）
- **空或未注册的 `credential_ref`**
- **非规范 UUID** 的 `instance_uuid`、**非法 IPv4** 的 `expected_public_ipv4`
- **任何明文凭据字段**：绑定项没有凭据字段；写入 `password`、`api_key`、`username`
  等会使加载失败
- **任何自定义 URL 字段**：写入 `api_url`、`base_url`、`endpoint` 等会使加载失败
- **顶层 `credentials` 块**：同样被严格解码拒绝

错误信息只指出**违规字段名**，**不回显字段值**（值可能是误写入的凭据）。

#### `enabled: false` 的语义

`enabled` 控制的是**是否对外提供**，而不是**是否校验**：

- **仍执行全部静态校验**。设为 `enabled: false` 的条目与启用条目接受完全相同的检查。
  这样做的原因是：临时停用一台实例时，运维仍应立刻知道该条目写错了区域、UUID 或引用，
  而不是等到重新启用时才发现。
- **校验通过后保持停用**：不构造 `Client` / `ReadOnlyService`，不读取凭据，不发出任何
  上游请求。
- **运行时拒绝**：对该 `server_id` 的查询与未绑定 id 表现一致（Admin API 返回 `404`，
  MCP 工具拒绝），且**零上游请求**。
- **全部条目均停用**时，`registry.Enabled() == false`：Admin API 路由不挂载、3 个 MCP
  工具不注册，效果等同于未配置。
- 停用条目仍会出现在绑定摘要中（`enabled: false`），便于诊断，但摘要不含
  `credential_ref`。

### 5.4 运行时只按 `server_id` 查表

调用方**只能**提供 `server_id`。`instance_uuid`、`region`、`credential_ref` 与上游
URL 全部来自已校验的绑定，请求参数无法指定或覆盖。未绑定或已禁用的 `server_id`
返回未绑定错误，**不触发任何上游请求**。

## 6. 仅管理员只读 Admin API

### 6.1 端点

基路径 `/api/admin/cloudsigma`，**严格 `GET`**：

| 路径 | 说明 |
| --- | --- |
| `GET /api/admin/cloudsigma/servers/:server_id` | 服务器脱敏详情 |
| `GET /api/admin/cloudsigma/servers/:server_id/ip` | 公网 IP 与订阅脱敏信息 |
| `GET /api/admin/cloudsigma/servers/:server_id/precheck` | PH1 只读预检报告 |

### 6.2 鉴权与状态码

必须携带有效 Bearer Session 且 `role == admin`：

| 情况 | 状态码 |
| --- | --- |
| 未认证 / 无效 / 过期 token | **401** |
| 有效但非管理员 | **403** |
| 非 `GET` 方法 | **405**（`Allow: GET`，在鉴权之前拒绝） |
| 未绑定 / 已禁用 `server_id` | **404**（零上游请求） |
| Session store 故障 | **500**（不误判为 401） |
| 上游 401/403/5xx/429 | **502** |
| 上游 404 | **404** |
| 预检完成（含负向结论） | **200** |

> 预检的**负向结论也返回 200**：结论本身即载荷，调用方需要 `verdict`、`reasons`
> 与 `disclaimer`，而不是一个错误。仅鉴权、绑定与传输问题使用错误状态码。

### 6.3 脱敏与审计

- 响应只包含投影字段：`uuid`、`name`、`status`、`nics` 的 `mac`/`vlan`/
  `ip_v4_conf`/`runtime`、盘挂载关系与存储属性、IP 清单与订阅引用。
- 显式丢弃 `vnc_password`、`meta`、`owner`、`permissions`、`tags`、`jobs`、
  `pubkeys`、`grantees`、`requirements` 及完整原始响应体。
- 错误消息为固定字符串，不回显上游响应体、请求 URL 或凭据。
- 每次调用（含被拒绝的）都写入审计：`resource_type: "cloudsigma"`、
  `resource_id: server_id`、操作者、状态码、耗时与固定错误摘要。

### 6.4 示例

```bash
curl -sS -H "Authorization: Bearer $ADMIN_TOKEN" \
  "https://neo-line.example.com/api/admin/cloudsigma/servers/srv-example-01/precheck"
```

虚构响应（节选）：

```json
{
  "server_id": "srv-example-01",
  "region": "crk",
  "instance_uuid": "4e31777b-92b5-4633-9f31-c28443a63cfd",
  "credential_ref": "clark-prod",
  "assignment_mode": "dhcp",
  "bound": true,
  "identity_verified": true,
  "subscription_status": "absent",
  "ephemeral_drive_detected": false,
  "ephemeral_dependency_excluded": true,
  "recoverable": true,
  "verdict": "candidate",
  "change_allowed": true,
  "reasons": ["candidate", "candidate_not_authorization", "identity_verified", "no_ephemeral_drive", "subscription_absent"],
  "blocking_reasons": null,
  "candidate_not_authorization": true,
  "disclaimer": "候选仅表示只读预检通过，不是执行授权，也不保证获得新 IP；本模块不执行任何变更，实际换 IP 仍需人工按受控流程审批。"
}
```

## 7. 仅管理员只读 MCP 工具

### 7.1 工具清单

| 工具名 | 说明 |
| --- | --- |
| `get_cloudsigma_server` | 服务器脱敏详情（含分配模式、运行地址、挂载盘 UUID） |
| `get_cloudsigma_ip_info` | 公网 IP 与订阅脱敏信息 |
| `precheck_cloudsigma_ip_rotation` | PH1 只读预检报告 |

仅在 `cloudsigma.bindings_path` 已配置且至少有一个启用绑定时注册。未启用时这三个
工具**不出现**，不会向调用方宣传无法提供的能力。

### 7.2 入参

三个工具**只接受** `server_id` 一个参数。工具 schema 仅暴露该字段，因此附加
`instance_uuid`、`region`、`credential_ref` 或 URL 会在参数校验阶段被拒绝
（`unexpected additional properties`），而不是被静默忽略。

### 7.3 鉴权与防匿名绕过

- 复用 `/api/mcp` 的 token 认证（`mcp_tokens` 仅管理员可管理，或静态
  `MCP_AUTH_TOKEN`）。
- **handler 层额外强制校验**：即使 `MCP_ALLOW_ANONYMOUS=true` 使中间件放行匿名
  请求（`token_source == "none"`），这三个工具仍**显式拒绝**。
- 校验位于 **handler** 而非仅中间件，且只接受 `env` / `stored` 两种真实认证来源。
  完全没有 token source 的进程内调用同样被拒绝，因此不存在绕过路径。
- 被拒绝时不触发任何上游请求。

### 7.4 审计

通过 `addAuditedTool` 写入脱敏 MCP 审计：`resource_type: "cloudsigma"`、
`resource_id: server_id`、工具名、成功标志、耗时与 `token_source`。

> **实现注意**：审计资源类型匹配中，CloudSigma 规则**必须先于** `ip_rotation` 规则。
> 因为 `precheck_cloudsigma_ip_rotation` 含 `ip_rotation` 子串，若顺序颠倒会被误
> 归类为可提交轮换的资源类型。该顺序有回归测试保护。

## 8. 本地测试与验证

### 8.1 全量验证命令

```bash
test -z "$(gofmt -l .)"
go vet ./...
go test -race ./...
go test ./...
go build ./...
buf lint
```

### 8.2 本能力的专项测试

```bash
go test -race ./internal/cloudsigma/...      # 凭据、区域、护栏、投影、预检、绑定
go test -race ./internal/cloudsigmaapi/...   # Admin API 鉴权与越权矩阵
go test -race ./internal/mcpserver/...       # MCP 工具与匿名绕过
```

测试覆盖要点：

- 6 类虚构场景：动态 DHCP 候选、静态（含经 DHCP 下发）、未绑定、身份不一致、
  无权限、不完整/临时盘/手动。
- 全场景断言 mock 服务器**零写请求**、只访问白名单 `GET`。
- 报告 JSON、日志与错误均不含凭据、`Authorization` 头、`vnc_password`、`meta`
  或上游原始响应。
- Admin API：401/403/200/405、未绑定与跨实例拒绝（零上游请求）、审计脱敏。
- MCP：无效 token、`MCP_ALLOW_ANONYMOUS=true` 匿名绕过（4 层验证）、有效管理员
  成功、越权参数被 schema 拒绝。

### 8.3 手工验证建议

1. 准备虚构绑定文件与两个环境变量（`NEOLINE_CLOUDSIGMA_<REF>_EMAIL` / `_PASSWORD`）。
2. 启动服务，确认日志出现 `CloudSigma read-only surface enabled with N binding(s)`。
3. 用管理员 token 调用三个端点；用普通用户 token 确认 403；不带 token 确认 401。
4. 用未绑定的 `server_id` 确认 404 且日志无上游请求。
5. 检查审计日志中 `resource_type: "cloudsigma"` 的记录无敏感字段。

## 9. 已知限制与未验证事项

- **未对真实 CloudSigma Clark 验证**：全部测试使用本地 mock 与虚构数据。真实
  Clark 的字段形状、分页行为，以及 `drives/{uuid}/`、`subscriptions/{id}/`、
  `is_ephemeral`、`storage_type` 的具体取值**未经线上确认**。
- **不可用时的行为**：上述端点不可用或字段缺失时会 fail-closed 到 `unknown`
  （已测），但真实可用性需在有凭据环境确认。
- **本地介质命名**：`local`/`local_nvme`/`nvme`/`local_ssd` 视为宿主本地存储。
  若 Clark 使用其他命名，会落到 `ephemeral_unconfirmed`（安全但偏保守），需线上
  核对后调整。
- **`subscription_conflict` 偏严格**：`dhcp` 地址带付费订阅一律阻断。若真实账户
  存在合法形态，需放宽；当前按 fail-closed 处理。
- **未做真实进程端到端联调**：`newCloudSigmaRegistry` 有单测，但未在真实
  MongoDB/Butterfly 配置下跑过完整启动。
- **MCP token 与 Admin session 集成仅用假 store 覆盖**，未连真实 MongoDB/Redis。
- **无前端界面**：所有操作需通过 API 或 MCP 工具。

## 10. 回滚说明

本变更是**纯增量**的，回滚风险很低：

### 10.1 无数据迁移

- **无 MongoDB schema 变更**、**无索引迁移**、**无数据回填**。
- 绑定配置是**本地文件**，不写入 MongoDB，也不参与配置导入导出。
- 因此回滚**不需要**任何数据修复步骤。

### 10.2 立即停用（推荐的第一步）

删除或注释 `config.yaml` 中的 `cloudsigma` 段，然后重启服务：

```yaml
# cloudsigma:
#   bindings_path: "/etc/neo-line/cloudsigma-bindings.yaml"
```

效果：

- Admin API 路由**不再挂载**（返回 404）。
- 三个 MCP 工具**不再注册**（调用方看到未知工具）。
- 不构造任何上游客户端，不读取凭据。
- 服务其余功能完全不受影响。

这是最快的止血手段，无需重新部署代码。

### 10.3 完整回滚

若需彻底移除代码，revert 本 PR 的合并提交：

```bash
git revert -m 1 <merge-commit-sha>
```

或在 `main` 上直接 revert 该 PR。由于改动集中在：

- `internal/cloudsigma/`（新增包）
- `internal/cloudsigmaapi/`（新增包）
- `internal/mcpserver/cloudsigma.go`（新增文件）
- `cmd/server/main.go`、`config.sample.yaml`（最小接线）
- `docs/`（文档）

移除后仓库回到引入前的行为。**注意**：`internal/mcpserver/{audit,http,server}.go`
的改动与 `ZOO-11` 换 IP 能力共享文件，revert 时需保留 `ipRotation` 相关代码，仅
移除 `CloudSigma` 选项与对应审计分支。

### 10.4 不影响的部分

- 未改动 `front/`、`proto/`、`pkg/proto/`、`internal/store/`、`internal/iprotation/`、
  `internal/connectapi/`。
- 未改动 V1 换 IP 契约。
- 未新增第三方依赖（`gopkg.in/yaml.v3` 原已在依赖图中）。
