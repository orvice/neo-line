# 公网 IP 追踪与历史（DDNS 观测）

**状态：** 已实现（KON-298 / Plane ZOO-12）

公网 IP 追踪按 Server 记录一个 DDNS 主机名的 `A` / `AAAA` 观测结果，在 Server 详情页展示当前地址、观测健康与分页变更历史。

## 功能定位与边界

这一功能**只做 DNS 观测**，理解边界比记住字段更重要：

- 记录的是 **DNS 解析结果**，即"这个域名现在解析到哪些地址"。
- 它**不是**云端实际公网地址。DDNS 记录可能滞后、被手工改错，或与网卡真实出口 IP 不一致。
- 它**绝不触发换 IP**。整个功能没有任何"修改 Server 地址""切换出口 IP""下发换 IP 指令"的路径；后台 worker 与手动刷新都只读 DNS。
- 它**不依赖 ZOO-11（换 IP 功能）**，也不修改 `servers` 文档结构或 `proto/neoline/v1/server.proto`。两者可以独立上线、独立回滚。
- 首版**只读**：历史记录不可由客户端新增、修改或删除，`operation_id` 为只读预留字段。

与 ZOO-11 的唯一交集是 `operation_id` 与 `change_source` 两个**只读预留**字段（见下文「与换 IP 功能的预留边界」）。

## MongoDB 集合与索引

三个独立集合，均**不修改** `servers` / `monitors` / `mcp_tokens` 的文档结构。索引在启动时由 `bootstrap.EnsureServerIPHistoryIndexes` 幂等创建。

### `server_ip_trackers`（每 Server 一条）

追踪配置 + 最后一次有效观测 + 采样租约。

| 字段 | 类型 | 说明 |
| :--- | :--- | :--- |
| `server_id` | string | Server ID，**唯一** |
| `ddns_host` | string | 规范化后的 DDNS 主机名（小写、去尾点） |
| `enabled` | bool | 是否参与后台自动采样；停用后手动刷新仍可用 |
| `interval_seconds` | uint32 | 基础采样周期，默认 **300**，有效范围 **60–86400** |
| `ipv4_addresses` | string[] | 最后有效的 IPv4 集合（已排序去重）；**失败不清空** |
| `ipv6_addresses` | string[] | 最后有效的 IPv6 集合（已排序去重）；**失败不清空** |
| `health` | string | 观测健康：`Unknown` / `Healthy` / `Error` |
| `consecutive_failures` | uint32 | 连续失败次数，成功即归零 |
| `last_error` | string | 最近一次失败摘要，成功即清空 |
| `last_observed_at` | datetime | 最近一次观测时间（成功或失败都会更新） |
| `last_success_at` | datetime | 最近一次**成功**观测时间；失败**不**更新 |
| `last_ttl_seconds` | uint32 | 最近一次成功观测到的 DNS TTL；失败**不**更新 |
| `next_sample_at` | datetime | 下次计划采样时间 |
| `lease_owner` / `lease_expires_at` | string / datetime | 多副本采样租约（不对 API 暴露） |
| `version` | uint32 | CAS 版本号（不对 API 暴露） |
| `created_at` / `updated_at` | datetime | 创建与更新时间 |

索引：

- `uniq_server_id`：`server_id` 唯一 —— 每 Server 至多一条 tracker。
- `by_enabled_next_sample_at`：`(enabled, next_sample_at)` —— 后台 worker 扫描到期 tracker。

`server_ip_trackers` **永久保留**最后有效值：历史记录因保留期过期后，当前地址仍然可读。

### `server_ip_history`（变更历史）

仅在地址集合**首次建立或实际变化**时追加，重复采样不写行。

| 字段 | 类型 | 说明 |
| :--- | :--- | :--- |
| `id` | string | 记录 ID，`siph_` 前缀 |
| `server_id` | string | 所属 Server |
| `ddns_host` | string | 观测时的 DDNS 主机名 |
| `previous_ipv4` / `previous_ipv6` | string[] | 变更前集合（首条为空） |
| `current_ipv4` / `current_ipv6` | string[] | 变更后集合 |
| `ttl_seconds` | uint32 | 该次观测的 DNS TTL |
| `observed_at` | datetime | 观测时间，**TTL 索引字段** |
| `change_source` | string | 变更来源，DNS 采样一律 `Unknown` |
| `operation_id` | string | 只读预留，采样永远为空 |

索引：

- `uniq_id`：`id` 唯一。
- `by_server_observed_at`：`(server_id, observed_at desc)` —— 分页查询。
- `by_server_operation_observed_at`：`(server_id, operation_id, observed_at desc)` —— 按 `operation_id` 过滤。
- `ttl_observed_at`：`observed_at` 上的 **MongoDB TTL 索引**，默认保留 **365 天**（见下节）。

### `server_ip_refresh_grants`（MCP 刷新授权）

供 MCP `refresh_server_ip` 工具使用的独立操作授权，**不修改** `mcp_tokens` 文档结构。

| 字段 | 类型 | 说明 |
| :--- | :--- | :--- |
| `mcp_token_id` | string | 被授权的 MCP token ID，**唯一** |
| `mcp_token_name` | string | 授权时的 token 名称快照 |
| `granted_by` | string | 授权操作者 |
| `created_at` | datetime | 授权时间 |

索引：`uniq_mcp_token_id`（唯一）。

### 删除级联

- **删除 Server**（`DeleteServer`）会级联删除该 Server 的 tracker 与全部历史记录。历史描述的资源已不存在，保留无意义。
- **删除 MCP token**（`DeleteMcpToken`）会级联删除其刷新授权，避免已撤销的 token 残留写权限。

## 运行时默认值与保留策略

### 历史保留期：默认 365 天

- 常量 `store.DefaultIPHistoryRetentionDays = 365`。
- 由 `server_ip_history` 上 `observed_at` 的 TTL 索引强制，MongoDB 自动删除过期文档。
- 可通过 `ip_history.retention_days` 覆盖；`0` 或负数回落到 365 天。
- **保留期变更安全**：启动时若发现已有 `observed_at` 单键索引但 `expireAfterSeconds` 与配置不一致，会先删除旧索引再按新窗口重建。MongoDB 不允许同名索引以不同选项共存，若不做这一步会导致启动失败；同时，若发现 `observed_at` 上存在**非 TTL** 的单键索引，也会替换它——否则保留策略会被静默禁用。
- 另有 `DeleteExpiredServerIPHistory` 显式清理辅助方法（按 `observed_at < cutoff` 严格小于边界删除），语义与 TTL 索引完全一致，便于验证或运维兜底。

**历史过期不影响当前地址**：TTL 只作用于 `server_ip_history`，`server_ip_trackers` 的最后有效值永久保留。

### DNS TTL 夹紧调度：60–300 秒

采样节奏由**观测到的 DNS TTL** 驱动，并夹紧到固定窗口（`DefaultMinSampleInterval = 60s`、`DefaultMaxSampleInterval = 300s`）：

- TTL 低于 60 秒（含 0）→ 按 **60 秒**采样，保证不会每分钟查询多次。
- TTL 高于 300 秒 → 按 **300 秒**采样。
- 中间值按实际 TTL 采样。

tracker 配置的 `interval_seconds` 在**同一窗口内**作为额外上界：它可以让采样比长 TTL 更频繁（最多到 60 秒），但**不能**把节奏推到 60–300 秒之外。

### 失败退避

解析失败后重试间隔从 **60 秒**起，每次失败翻倍，**不超过 300 秒**。因此一个坏掉的 DDNS 主机最多每 5 分钟重试一次，不会造成查询风暴。

### 其他运行时参数

| 配置项 | 默认 | 说明 |
| :--- | :--- | :--- |
| `ip_history.enabled` | `true` | 整个 DDNS 观测引擎的开关。设为 `false` 时 `bootstrap.InitIPHistory` 返回 nil manager：后台采样停止、Connect `RefreshServerIP` 返回 `Unimplemented`、MCP 三个 IP 工具全部不注册；仅 7 个直接读写 MongoDB 的 Connect RPC（配置/历史/授权）仍可用。详见「回滚说明」 |
| `ip_history.retention_days` | `365` | 历史保留天数 |
| `ip_history.dns_servers` | `[]` | 覆盖递归 DNS；留空读取 `/etc/resolv.conf` |
| `ip_history.dns_timeout_seconds` | `5` | 单次解析超时 |
| `ip_history.min_sample_interval_seconds` | `60` | TTL 夹紧下限 |
| `ip_history.max_sample_interval_seconds` | `300` | TTL 夹紧上限与失败退避上限 |
| `ip_history.poll_interval_seconds` | `5` | worker 扫描到期 tracker 的间隔 |
| `ip_history.lease_duration_seconds` | `90` | 单副本观测租约时长 |

## 观测语义与失败保护

### 单次观测的判定

同时并发查询 `A` 与 `AAAA`：

- **单栈 `NOERROR` 空记录是合法的**。纯 IPv4 主机查 `AAAA` 返回空不算失败，纯 IPv6 主机同理。
- **`NXDOMAIN` 视为该记录类型不存在**，不视为传输错误。
- **任一栈出现传输错误、超时、`SERVFAIL`、`REFUSED` 或其他 rcode，整个观测判失败**。部分答案绝不会被当成成功——否则一次半残的解析就会把地址集合改成残缺状态。
- 两栈都没有任何地址 → 判失败（`ErrServerIPObservationEmpty`）。把"解析到空"当成成功会清空最后有效值，这正是要避免的。

### 失败绝不覆盖最后有效值

失败提交只更新四个字段：`health`、`consecutive_failures`、`last_error`、`last_observed_at`（外加 `next_sample_at` 与租约释放）。

**不写入**：`ipv4_addresses`、`ipv6_addresses`、`last_success_at`、`last_ttl_seconds`。

这不是靠"先读再判断"实现的，而是失败路径的 MongoDB 更新文档里**根本不含这些字段**——即使代码写错也覆盖不了。因此：

- DDNS 服务挂掉后，详情页继续显示最后一次成功观测的地址，并同时显示"观测失败"与错误摘要。
- 失败**不写历史记录**，所以不会把一次解析故障误报成"换 IP"。

### 变更判定（去重）

- 地址集合先**规范化**：校验 IP 合法性、校验族别（`A` 必须是 IPv4、`AAAA` 必须是 IPv6）、去重、**排序**。
- 只有规范化后的集合与已存集合**不同**时才追加历史。
- 因此乱序返回、重复地址、重复采样都不会产生历史行——一个稳定的主机在 365 天里通常只有极少数几条记录。

## 多副本并发

采样与手动刷新共用一把**每 Server 的 MongoDB 租约**，语义与证书管理（见 [Operation Lease](./certificate-management-operation-lease.md)）一致：

- **租约抢占**：单条 `findOneAndUpdate` 原子完成。filter 同时约束 `server_id`、启用与到期状态、以及"租约空闲或已过期"，并 `$inc version`。
- **提交**：filter 同时钉住 `lease_owner` 与 `version`，update 在同一个操作里写入结果、**释放租约**并再次 `$inc version`。
- 因此一个副本抢占成功后，其他副本的抢占会失败；一个过期的抢占（版本已变）也无法提交。**同一 Server 不会被两个副本同时观测**。
- 手动刷新使用 `forceManual`：放宽"已启用"与"已到期"两个条件（暂停中的 tracker 也能手动刷新），但**仍然要求租约空闲**，所以手动刷新与后台采样天然互斥。租约被占时返回 `failed_precondition`。
- 提交顺序是先写 tracker、再写历史。若进程在两者之间崩溃，tracker 仍是正确的当前地址，只丢一条历史行；反过来则会留下"从未生效的变更记录"。

## 管理员手动刷新

- 入口：Server 详情页「公网 IP 历史」Tab 的「立即刷新观测」按钮，或 MCP `refresh_server_ip`。
- 只对**已配置 DDNS** 的 Server 生效；未配置返回 `not_found`。
- 与后台采样互斥（见上节），刷新中按钮禁用防重入。
- **失败保留最后有效值**：解析失败属于"已记录的观测"，不是 RPC 错误。响应携带 `health=Error` 与**原样保留的最后有效地址**，前端继续展示这些地址并提示失败原因。
- 成功后返回 `changed` 标记本次是否写入了历史。

## 可见性、权限与审计

### 公开状态页零暴露

`StatusService.GetStatusOverview` 与 `internal/statusview/` **零改动**。IP 观测数据永远不会出现在公开状态页，匿名访客完全不可见。

### Connect API：全量仅 Admin

`ServerIPHistoryService` 的**全部** 8 个方法都要求 admin 角色，而不只是写方法。原因是这些是运维数据，没有任何一部分适合给非管理员看：

- `GetServerIPTracker` —— 读取追踪配置与当前观测
- `UpsertServerIPTracker` —— 配置/更新 DDNS 主机与采样周期
- `DeleteServerIPTracker` —— 停止追踪
- `ListServerIPHistory` —— 分页历史（支持 `operation_id` 过滤）
- `RefreshServerIP` —— 手动刷新
- `ListServerIPRefreshGrants` / `GrantServerIPRefresh` / `RevokeServerIPRefresh` —— MCP 刷新授权管理

未登录返回 `401`，非 admin 返回 `403`。前端对非 admin 直接不渲染面板且不发出任何请求。

### MCP 三工具

| 工具 | 权限 | 说明 |
| :--- | :--- | :--- |
| `get_server_ip` | 只读 | 读取 tracker、最后有效地址、健康与 TTL；未配置时返回 `tracked=false` 而非报错 |
| `list_server_ip_history` | 只读 | 分页历史，可选 `operation_id` 过滤 |
| `refresh_server_ip` | **需独立授权** | 重新观测一次；**默认 fail-closed 拒绝只读调用者** |

`refresh_server_ip` 的独立授权有两条互斥路径，其余一律拒绝：

1. **按 token 的 MongoDB 授权**：`server_ip_refresh_grants` 中显式登记该 MCP token ID。管理员通过 `GrantServerIPRefresh` / `RevokeServerIPRefresh` 管理；**每次调用都重新读取授权**，撤销立即生效。
2. **独立运维凭据**：环境变量 `MCP_IP_REFRESH_TOKEN` + 请求头 `X-IP-Refresh-Token`，常量时间比较。头部的值只用于比较，不落 context、不写日志、不进审计。

明确被拒的调用者：普通 stored token、通用 `MCP_AUTH_TOKEN`、匿名调用者。

### 反向代理部署必读

若 MCP 端点部署在反向代理（Nginx / Traefik / 网关）之后，必须确保代理**透传自定义请求头 `X-IP-Refresh-Token`**：

```nginx
# Nginx 示例：显式允许透传刷新凭据头
proxy_set_header X-IP-Refresh-Token $http_x_ip_refresh_token;
```

多数代理默认只转发已知头，自定义头可能被丢弃。被丢弃时表现为"凭据路径静默失效"——调用会被拒绝（fail-closed，不会误放行），但排查时容易误判成配置错误。若使用基于 token 的授权路径（路径 1），则不受此影响。

**`MCP_IP_REFRESH_TOKEN` 必须与 `MCP_AUTH_TOKEN` 取不同值。** 两者相同时，凭据路径被**主动禁用**，而不是退化为"通用 token 也能刷新"。这是刻意的：否则一个复用通用 token 的部署会静默地把所有 MCP 客户端升级成写权限。

### 审计

- Connect 调用由既有审计拦截器记录，资源类型 `server_ip_history`。
- MCP 调用全部落 `audit_logs`：
  - `get_server_ip` / `list_server_ip_history` → `ResourceType = "server_ip_history"`
  - `refresh_server_ip` → `ResourceType = "server_ip_refresh"`，并附带 `auth_decision` / `auth_grant_source` 等决策元数据
- **放行、被拒、刷新失败三种结果都落审计**，且**不含任何明文凭据**。

## 与换 IP 功能的预留边界

`server_ip_history` 与 proto 中预留两个只读字段：

- `operation_id`（string）：为将来与换 IP 操作关联预留。DNS 采样**永远写空字符串**，没有任何客户端接口可以设置或修改它。
- `change_source`（枚举）：当前只有 `CHANGE_SOURCE_UNKNOWN`。DNS 采样缺少外部证据，一律记录 `Unknown`，前端展示为「未知」。

这是单向扩展点：ZOO-11 合并后若需要关联，由服务端在写入侧补充，**不需要**改动本功能的读契约，也不给客户端任何篡改历史的入口。

## 前端

- 组件：`front/src/components/server-ip-history-panel.tsx`；API 客户端：`front/src/lib/ip-history-api.ts`（复用 `lib/api.ts` 的 transport 与错误归一化）。
- 挂载点：`front/src/pages/server-detail.tsx` 的独立 Tab `ip-history`，**单独 commit** 提交，便于与 ZOO-11 无冲突 rebase。
- 内容：DDNS 配置（主机/间隔/启停/删除）、当前观测摘要（IPv4/IPv6、健康、失败次数、错误、观测/成功时间、TTL、下次采样）、管理员手动刷新、分页历史（时间、变更前后地址、TTL、来源、`operation_id`）。
- 非 admin：渲染受限提示，**不发出任何请求**。
- 界面明确标注「仅记录 DNS 解析观测值，不代表云端实际公网地址；手动刷新只重新观测 DNS，不触发换 IP」。

## 回滚说明

本功能是纯增量：三个新集合、新 proto 文件、新服务，**不修改** `servers` / `monitors` / `mcp_tokens` 结构与 `server.proto`。因此回滚不会破坏既有监控数据。按需选择粒度：

### 第 1 步：关闭整个观测引擎（最快，零代码改动）

```yaml
ip_history:
  enabled: false
```

`enabled: false` 会让 `bootstrap.InitIPHistory` 返回 nil manager，因此**整条观测链路一并停用**：

| 能力 | `enabled: false` 后 |
| :--- | :--- |
| 后台定时采样 worker | **停止**（不再查询 DNS，不再写历史） |
| Connect `RefreshServerIP`（手动刷新） | **返回 `Unimplemented`（501）**，不执行任何解析 |
| MCP `get_server_ip` / `list_server_ip_history` / `refresh_server_ip` | **三个工具全部不注册** |
| Connect 其余 7 个 RPC（`GetServerIPTracker` / `UpsertServerIPTracker` / `DeleteServerIPTracker` / `ListServerIPHistory` / `ListServerIPRefreshGrants` / `GrantServerIPRefresh` / `RevokeServerIPRefresh`） | **仍可用**（直接读写 MongoDB，不依赖 manager） |

也就是说：关闭后仍可通过 API 查看、配置、分页读取历史与授权，但**没有任何组件会主动或手动重新观测 DNS**。已记录的 tracker 当前态与历史数据保持不变。

> 注意：不存在「只停后台采样、保留手动刷新」的开关。若需要保留手动刷新而仅停掉定时轮询，必须改代码（让 `InitIPHistory` 在 `enabled: false` 时仍构造 manager 并只跳过 `StartBackground`），本版本未提供。

### 第 2 步：回滚代码

```bash
# 若 PR 已合并
git revert --no-commit <merge-commit>
git commit -m "revert: 公网 IP 追踪（ZOO-12）"
# 若 PR 未合并，直接关闭 PR 即可，main 不受影响
```

回滚后：

- `ServerIPHistoryService` 与三个 MCP 工具不再注册，调用返回 `unimplemented` / 工具不存在。
- 前端 Tab 与面板消失，Server 详情页其余 4 个 Tab 不受影响。
- 启动时不再创建相关索引；**已有集合与数据保留**，不会自动删除。

### 第 3 步：处理独立集合（可选，按需）

数据是自包含的，保留不会影响任何既有功能。若确定不再需要：

```javascript
// 确认这些集合只被本功能使用后，再删除
db.server_ip_trackers.drop()
db.server_ip_history.drop()
db.server_ip_refresh_grants.drop()
```

**建议先保留**一段时间：tracker 里的最后有效地址是唯一的观测历史来源，删掉不可恢复。

### 第 4 步：验证既有功能零影响

回滚后逐项确认：

```bash
# 1. Server / Monitor 读写正常
curl -s -X POST "$BASE/api/grpc/neoline.v1.ServerService/ListServers" \
  -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" -d '{}'

# 2. 公开状态页不受影响（匿名可访问，且不含任何 IP 追踪字段）
curl -s -X POST "$BASE/api/grpc/neoline.v1.StatusService/GetStatusOverview" \
  -H "Content-Type: application/json" -d '{}'

# 3. 探测与健康聚合照常
curl -s -X POST "$BASE/api/grpc/neoline.v1.ServerService/GetServerHealth" \
  -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" -d '{"id":"srv_x"}'

# 4. MCP 既有工具正常（IP 三工具应消失）
curl -s "$BASE/api/mcp" -H "Authorization: Bearer $MCP_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'
```

`servers` / `monitors` 文档结构在功能上线前后**完全一致**，因此不存在数据迁移回退问题。

## 测试与已知限制

覆盖范围（`internal/store`、`internal/iphistory`、`internal/connectapi`、`internal/mcpserver`）：

- DDNS 主机校验（拒绝空、纯 IPv4/IPv6、单标签、非法字符；接受合法域名并规范化）
- 多地址乱序、重复采样不产生变更
- IPv4/IPv6 单栈与双栈、部分栈失败
- 解析失败不覆盖最后有效值、不写历史、不误报换 IP
- TTL 60–300 秒边界与失败退避
- 365 天保留期常量、自定义保留期、TTL 索引规格与过期边界
- 多副本 lease 互斥与 CAS 版本冲突拒绝（`-race`）
- 删除 Server / MCP token 的级联清理
- Connect 权限矩阵（401 / 403 / 200 / 404 / 400）与审计
- MCP 三工具 fail-closed 授权、零明文审计

已知限制：

- **测试环境无真实 MongoDB 实例**：存储层的原子性与索引行为通过"断言实际下发的 BSON filter/update 文档与索引规格"加"同语义 fake store"验证。建议在具备 MongoDB 的 CI 中补一次 `EnsureServerIPHistoryIndexes` 实跑与 `listIndexes` 核验。
- **前端无浏览器/E2E 测试**：仓库前端无测试框架，仅验证 TypeScript 严格类型与生产构建。
- **未做真实外网 DNS 查询**：测试全部注入 mock resolver 或进程内 DNS 服务器。

## 相关文档

- [功能说明](./features.md)
- [监控配置](./monitoring-configuration.md)
- [证书管理 — Operation Lease 与多副本](./certificate-management-operation-lease.md) —— 同一套租约范式
- [领域术语（CONTEXT.md）](../CONTEXT.md)
