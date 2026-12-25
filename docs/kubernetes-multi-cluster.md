# Kubernetes 多集群管理

本页描述 Kubernetes 多集群管理：部署侧的多集群配置与凭据隔离、控制台与 MCP 共享的权限模型、集群列表入口、结构化审计基础、资源只读查询与排障、临时修改与手动恢复，以及管理控制台的只读视图。

## 范围

本阶段已实现：

- MongoDB `kubernetes_clusters` 持久化 + Web 控制台管理，运行期热生效；每集群独立凭据。集合 schema 与索引见「MongoDB 持久化」一节。
- Connect API `KubernetesClusterService`（admin 独占）：集群连接的列表/详情、创建、更新（留空保留凭据 / 轮换 / 切换认证方式 / 更新 `api_server` / TLS 变更）、删除、测试连接与 kubeconfig context 解析；任何**真正改变连接**的变更在保存前强制在线探测并写入 `last_verified_at`，失败不覆写旧配置。哪些变更触发探测见「更新语义」一节。
- Web 控制台 `/kubernetes/clusters` 集群连接管理 UI（admin 独占）：三 Tab 新增/编辑表单、kubeconfig 文件上传与粘贴 + Context 下拉、表单内与列表「测试连接」、启停开关、带安全说明的删除确认；编辑时凭据留空即保留、永不回显旧凭据。
- 每集群独立的 Kubernetes `Clientset`，凭据不跨集群复用，不回退宿主机 `~/.kube/config`。
- 控制台与 MCP 共享的 `Principal` / `Authorizer`（`k8s:read` / `k8s:write` + 集群白名单）。
- `McpToken` 扩展 `k8s_permission`（`none` / `read` / `write`）与 `allowed_clusters`。
- `DataService` 配置导出/导入严格不含集群连接与凭据；导入端对 `kubernetes_clusters` 顶层键按 `DisallowUnknownFields` 拒绝。
- Connect API `KubernetesService.ListClusters`。
- MCP 的九个 `k8s_*` 工具（`k8s_list_clusters` + 4 个只读 + 4 个写）：只要 Kubernetes 域服务已接线就默认挂载，包括启动时 0 个集群的部署；0 集群时 `k8s_list_clusters` 返回空列表，其余工具 fail-closed。MCP **不暴露**任何集群连接/凭据管理工具。
- K8s 领域操作的统一审计元数据。
- 10 类资源的列表与详情、Workload→Pod 关联、关联 Events、Pod 当前/上次容器日志（T2）。
- Deployment/StatefulSet/DaemonSet 的改镜像、扩缩容（DaemonSet 除外）与滚动重启；现有 Ingress 的路由与 TLS 引用替换；`resource_version` 乐观并发校验、提交后回读与手动恢复闭环（T3）。
- 管理控制台 `/kubernetes` 只读集群浏览器：集群切换防串上下文、10 类资源列表与详情、Workload→Pod 下钻、关联 Events、Pod 容器当前/上一次日志查看器（T4）。
- 管理控制台受控写交互：Workload 改镜像/扩缩容/滚动重启与现有 Ingress 路由编辑，全部经过「目标 + 字段差异」确认弹窗；提交后区分 API 受理与回读状态，并发冲突提供重新加载路径；审计页展开 K8s 前后值，MCP 页列出全部 K8s 工具并管理 Token 的 `k8s_permission` / `allowed_clusters`（T5）。

本页同时覆盖 T2 的资源只读查询、关联 Events 与 Pod 容器日志（见「资源只读查询」一节）。

本页还覆盖 T3 的临时修改能力、乐观并发校验、提交后状态回读与手动恢复闭环（见「临时修改」一节）。

本页还覆盖 T4 的管理控制台只读视图、集群切换隔离与日志查看器（见「管理控制台只读视图」一节）。

本页还覆盖 T5 的控制台写确认流、回读/冲突处理与审计、MCP 页联动（见「控制台临时修改」一节）。

本页还覆盖 T6 的跨集群回归补强、最小权限 RBAC、MCP 调用示例、操作者真实环境验收步骤与验收追踪矩阵（见对应各节）。

## CI 等价验证

与 `.github/workflows/ci.yml` 对应的命令与结果（Stage 5 收尾时在交付分支上执行）：

| 命令 | 结果 |
| --- | --- |
| `test -z "$(gofmt -l .)"` | 通过（无输出） |
| `buf lint` | 通过 |
| `buf generate` 幂等检查 | 通过（重复生成后 `git status` 无 proto 产物差异） |
| `go test -count=1 ./...` | 除下述 2 个 `main` 基线既有用例外全绿（27 个包） |
| `go build ./...` | 通过 |
| `cd front && pnpm build` | 通过（`tsc -b && vite build`） |
| `cd front && pnpm lint` | **无法执行**：仓库从未包含 eslint 依赖与配置（`package.json` 有 `"lint": "eslint ."` 但无 eslint，`pnpm-lock.yaml` 中 eslint 出现 0 次）。属基线预存问题，未引入该依赖。 |

**如实记录的 2 个基线失败**（与本次功能无关，未触碰相关代码）：

| 用例 | 原因 |
| --- | --- |
| `TestGrafanaAlertListAlertEventsFilters/by_received_window_covering_everything` | 夹具 `alertFixtureTime = 2026-12-24 10:00 UTC` 写死，断言 `-1h..+24h` 窗口覆盖全部事件；执行日期已超出该窗口 |
| `TestMCPListAlertEventsFilters/received_window` | 同一夹具、同一原因 |

两个夹具文件最后一次改动是 `a97225f`（`main` 基线 `ac90394` 的祖先）。已在**未改动的 `main` 基线 `ac90394`** 上用 `git stash -u` + `git checkout` 复现同样失败，确认与本功能无关。其余 K8s 相关测试（`internal/k8s`、`internal/store`、`internal/configio`、`cmd/server`、`doc_traceability_test.go`、`ip_rotation_automation_doc_test.go`、`acceptance_regression_test.go`、`leak_test.go`）全部通过。

`pnpm lint` 的替代自查（非等价，但覆盖同一类问题）：新增前端代码无 `any`、无 `console.*`、无 `eslint-disable`、无非空断言，且 `tsc -b` 在 `strict` + `noUnusedLocals` + `noUnusedParameters` 下全绿。

仍未实现（后续阶段）：

- 无。首版 T1–T6 范围已全部交付；真实 `air` / `tiger` 集群验收由操作者按本文「操作者真实环境验收步骤」执行。

## 部署配置

集群连接由 `admin` 在 Web 控制台（`/kubernetes/clusters`）管理，持久化在 MongoDB
的 `kubernetes_clusters` 集合中，保存后立即热生效，**不需要重启服务**，也不再
从 `config.yaml` 读取。

`config.sample.yaml` 中原有的 `kubernetes.clusters` 静态配置段、`kubeconfig_path`、
`kubeconfig_env`、`ca_cert_path`、`ca_cert_env` 与 `bearer_token_env` 已全部移除；
这些键即使写在配置文件里也不会生效。

### 三种互斥的认证方式

每个集群必须且只能声明一种：

1. **`kubeconfig`** — 上传 `.yaml` 文件或直接粘贴完整 kubeconfig 文本。可选
   `kubeconfig_context` 指定 context；省略时用文档的 `current-context`，指定的
   context 不存在时 fail-closed，不回退到其他 context。
2. **`api_server_token`** — `api_server` + `bearer_token`，可选 `ca_cert`
   （PEM 文本或 base64 PEM；留空使用系统根 CA）或 `insecure_skip_tls_verify`
   （默认 `false`，与 `ca_cert` 互斥）。
3. **`api_server_client_cert`** — `api_server` + `client_cert` + `client_key`
   （mTLS，用 `tls.X509KeyPair` 校验配对），CA 选项同上。

### MongoDB 持久化：`kubernetes_clusters`

一条文档一个集群。`id` 是唯一索引（`uniq_id`），另有 `created_at` 降序索引
（`created_at_desc`）供列表分页；唯一索引是「一个 id 一个集群」的**存储层**保证——
没有它，两个并发创建都能通过应用层检查，留下两份凭据争用同一个路由键。

| 字段 | 说明 |
| --- | --- |
| `id` / `name` | `id` 不可变 slug；`name` 可改 |
| `auth_type` / `enabled` | 三种认证方式之一；停用后保留凭据但不构建客户端 |
| `server_host` | 脱敏 `scheme://host`，落库而非读取时派生，列表响应因此无需触碰凭据 |
| `kubeconfig_context` | 仅 `kubeconfig` 类型；空 = 文档 `current-context` |
| `insecure_skip_tls_verify` | 仅 `api_server_*`；与 `ca_cert` 互斥 |
| `last_verified_at` / `created_at` / `updated_at` | 最近一次探测成功时间（nil = 从未验证）与时间戳 |
| `kubeconfig` / `ca_cert` / `bearer_token` / `client_cert` / `client_key` | 凭据，全部 `json:"-"`；只能显式读字段取出 |

凭据存储取舍见 [ADR-0010](./adr/0010-kubernetes-clusters-console-mongodb.md)：沿用
[ADR-0001](./adr/0001-plaintext-secrets-in-mongodb.md) 的明文存储 + 读接口零回显 +
归档/导出零凭据，不引入 KMS / Vault / 字段级加密。MongoDB 与备份因此是**高敏感**
存储：数据库读取权限等价于集群控制权限。

### `KubernetesClusterService`（admin 独占）RPC 契约

| RPC | 说明 |
| --- | --- |
| `ListKubernetesClusters` | 管理视图：**包含**已停用与当前不可用的集群（隐藏坏集群等于隐藏需要修的那个），每项脱敏 |
| `GetKubernetesCluster` | 单个集群的管理视图 |
| `CreateKubernetesCluster` | 校验 → 在线探测 → 落库 → 热刷新；探测失败**不落库** |
| `UpdateKubernetesCluster` | 元数据变更、凭据轮换、TLS 变更、端点变更，可组合；见下 |
| `DeleteKubernetesCluster` | 先删 MongoDB 再 `Registry.Remove`；不改写 MCP Token |
| TestKubernetesClusterConnection RPC | 三态：草稿（无 `cluster_id`，不读不写）/ 已保存（读记录并探测，成功写 `last_verified_at`）/ 编辑（提交字段覆盖，其余回退存储值，**不持久化**）。测试：`TestClusterAdminTestConnectionDraft`、`TestClusterAdminTestConnectionSavedClusterUpdatesStamp`、`TestClusterAdminTestConnectionEditOverridesCredential`、`TestClusterAdminTestConnectionReportsUnreachableAsResult` |
| `ParseKubeconfigContexts` | 返回 context 列表、`current_context` 与每个 context 的脱敏 `server_host`；执行与保存**同一套**安全扫描 |

该服务与 `KubernetesService` 分离，因此 `requiresAdmin` 拦截器能**结构性**拒绝
`k8s_operator` / `k8s_viewer`，而不必在每个 handler 里重复判断。领域层
`Principal.AuthorizeManagement()` 再判一次（`Source==mcp` 一律拒绝、非 `admin` 一律拒绝）。

#### 更新语义：什么触发在线探测

`UpdateKubernetesCluster` 的每一次调用都可能是四类变更的任意组合，**只有真正改变连接
的变更才触发探测**——否则「停用一个失联集群」这类最常见的应急操作会被一次注定失败的
探测挡住。

| 提交内容 | 是否改变连接 | 触发探测 |
| --- | --- | --- |
| 仅 `name` / `enabled` | 否 | **否**，且保留 `last_verified_at`（未重新证明的事不该声称刚验证过） |
| 凭据字段留空 | 否 | 否（空 = 保留已存凭据） |
| 提交新凭据 | 是 | **是**；失败不覆写 MongoDB 旧凭据，也不动内存 `Clientset` |
| 切换 `auth_type` | 是 | **是**；必须提供新方式的完整凭据，旧方式字段全部清空，且**不继承**旧连接的 `insecure_skip_tls_verify`（新连接按提交值或默认严格校验） |
| 提交与已存 `server_host` 不同的非空 `api_server` | 是 | **是**；先做 URL 形状校验（仅 http/https、禁 userinfo/query/fragment/**非根 path**），失败不覆写旧端点 |
| `kubeconfig` 留空、仅把 `kubeconfig_context` 改为**不同**的值 | 是 | **是**；同一文档内换 context 会换端点与凭据，且能挡住「误填不存在的 context」 |
| 提交**新的 kubeconfig 文档** | 是 | **是**；`kubeconfig_context` 直接取提交值（空串 = 用新文档的 `current-context`），**不残留**旧 context |
| `insecure_skip_tls_verify` 未传（`nil`） | 否 | 否 |
| `insecure_skip_tls_verify` 传与已存值**相同**的值 | 否 | 否 |
| `insecure_skip_tls_verify` 传与已存值**不同**的值 | 是 | **是**；与 `ca_cert` 互斥校验 |

> **场景 A（仅改 `kubeconfig_context`）**：例如已存 `kubeconfig_context="old-ctx"`，提交
> `kubeconfig` 留空 + `kubeconfig_context="new-ctx"`。这会被判定为连接变更并探测：有效
> context 换到新端点，无效 context 直接失败、**不写入**数据库、也不把原本健康的活
> `Clientset` 覆写成 `available=false`。
>
> **场景 B（换新 kubeconfig 文档）**：前端上传/粘贴新文档时会把 context 选择重置为
> 「使用文档 current-context」（提交空串）。服务端据此把 `kubeconfig_context` 一并清空，
> 因此新文档里的 `current-context` 会被正确采用，而不会因为残留旧 context 名而报
> `ErrContextNotFound`。

`insecure_skip_tls_verify` 在 proto 中是 `optional bool`（带 presence），这正是上表
后三行能够区分的前提。普通的 proto3 `bool` 没有 presence，`false` 与「未传」不可区分，
于是「只想改名」会被迫表达成「把校验改回严格」——一次没人要求的安全语义变更。
输出消息 `KubernetesClusterConfig.insecure_skip_tls_verify` 仍是普通 `bool`：它报告的
是**已解析后的**存储值，不需要 presence。

`api_server` 可更新，但**不校验新地址是否与原地址指向同一集群**：只做 URL 形状校验 +
在线探测。一个可连通但属于另一个集群的地址会被接受——这是「管理员显式操作」的合理
边界，不是可以自动判断的事。

### 集群 `id` 规则

`id` 是创建时由管理员填写、创建后**不可变**的 slug：`^[a-z0-9][a-z0-9._-]{0,62}$`。
它同时是 URL 路径段、MCP Token `allowed_clusters` 的条目和审计行的 `resource_id`，
所以形状是契约而不是展示选择。`*`（`EveryCluster` 通配）与前端保留路由段
`clusters` 一律拒绝：前者会让只授权了一个集群的 Token 看起来授权了全部，后者会
与 `/kubernetes/clusters` 静态路由冲突。

### 安全边界（强制）

- **禁止本地文件路径与外部命令执行（防 LFI / RCE）**：API 与 UI 都不接受任何服务端
  本地文件路径或环境变量名。提交的 kubeconfig 会扫描**整个文档**（不只是选中的
  context），明确拒绝非空 `certificate-authority`、`tokenFile`、`client-certificate`、
  `client-key`、非 nil `exec`、非 nil `auth-provider`、`proxy-url`、impersonation 与
  extensions。命中任一即返回 `ErrKubeconfigUnsafe`，错误文本不含被拒的路径或命令。
- **只接受内联凭据**：`*-data`、`token`、`client_cert`/`client_key`。缺失任何有效
  认证手段时拒绝（`ErrCredentialUnavailable`），不允许匿名放行。
- **URL 规则**：`api_server` 与 kubeconfig 里的 `server` 都只接受 `http`/`https`，
  且禁止 userinfo、query 与 fragment。
- **TLS 一致性**：`ca_cert` 与非空的 `insecure_skip_tls_verify` 互斥
  （`ErrTLSConfigConflict`）；`ca_cert` 必须含至少一个可解析的证书块。
  `insecure_skip_tls_verify` 具备 presence 语义（proto3 `optional bool`）：未传表示
  「保持已存值且不触发探测」，显式传与已存值不同的值才视为一次 TLS 变更。
- **凭据只写不回显**：所有读接口只返回脱敏元数据（`id`、`name`、`auth_type`、
  `enabled`、`server_host`、`kubeconfig_context`、`credential_configured`、
  `last_verified_at`、可用状态）。`KubernetesCluster` 的凭据字段全部
  `json:"-"`，只能显式读字段才能取出，不会被结构体编码带出。
- **凭据隔离**：每集群构建独立 REST config 与 `Clientset`；不读取 `KUBECONFIG`
  环境变量，也不读取 `~/.kube/config`。缺少凭据时直接失败，不回退。
- **`server_host` 脱敏**：去掉 userinfo、path、query、fragment 后的 `scheme://host`，
  保存在记录里，列表页因此无需触碰凭据。
- **文档大小上限**：kubeconfig 文档上限 1 MiB（`ErrKubeconfigTooLarge`），在解析前
  拒绝。

### 启动与热刷新语义

- **0 集群是正常状态**：服务正常启动，`KubernetesService.ListClusters` 对已授权主体
  返回空列表（而非 `failed_precondition`），控制台据此显示空态并引导「添加集群」。
- **单条记录损坏只影响该集群**：该集群被标记为不可用并 fail-closed，不阻断服务启动，
  也不出现在集群列表中；管理员可在控制台修正。
- **热刷新**：`Registry` 使用 `sync.RWMutex`，创建、凭据轮换、启停与删除后立即生效。
  一个请求解析到某个 `*Cluster` 后会一直用它完成，因此轮换不会打断进行中的请求，
  下一个请求即看到新凭据。
- **删除被 MCP Token 引用的集群**：允许直接删除，`Registry` 立即移除，原 Token 访问
  该集群自动 fail-closed；不会静默改写既有 Token 的 `allowed_clusters`。
- **连通性探测**：`ProbeConnection` 执行带超时（10s）的轻量只读
  `Discovery().ServerVersion()`，返回连通性、K8s 版本、脱敏 `server_host` 与受控
  sentinel。client-go 原始错误就地丢弃，不泄露任何凭据或路径。

## 权限模型

控制台与 MCP 共用一套权限阶梯：`none` < `read` < `write`，`write` 隐含 `read`。

### 控制台角色

| 角色 | Kubernetes 权限 | 可访问集群 |
| --- | --- | --- |
| `admin` | `write` | 全部已启用集群 |
| `k8s_operator` | `write` | 全部已启用集群 |
| `k8s_viewer` | `read` | 全部已启用集群 |
| 其他角色 | `none` | 无 |

`KubernetesService` 的权限由该阶梯判定，不套用 admin 规则：`k8s_viewer` / `k8s_operator` 是刻意的非 admin 角色。未识别的方法默认要求 `write`，使新增写方法默认安全。

### MCP Token

`McpToken` 新增两个字段：

| 字段 | 取值 | 说明 |
| --- | --- | --- |
| `k8s_permission` | `none` / `read` / `write` | Kubernetes 访问级别 |
| `allowed_clusters` | 集群 id 列表，或 `*` | 显式白名单；空列表表示**无集群**，不是全部 |

fail-closed 默认值：

- **历史 Token**（字段存在之前写入）解码为 `k8s_permission` 空值，按 `none` 处理。
- **静态 `MCP_AUTH_TOKEN`** 无存储记录，按 `none` 处理。
- **匿名本地开发**（`MCP_ALLOW_ANONYMOUS=true`）按 `none` 处理。

`none` 权限与空白名单互相独立：`none` 即使配上 `*` 也无法访问任何集群。授权与集群范围都从存储的 Token 记录解析，**不**从请求参数解析，因此调用方无法通过参数扩大自己的授权。

### 管理 Token 的 Kubernetes 授权

- `McpTokenService.CreateMcpToken` 支持在创建时一并授予 `k8s_permission` 与 `allowed_clusters`；省略 `k8s_permission` 即保持 `none`。
- `McpTokenService.UpdateMcpTokenK8SAccess` 一次性替换权限与白名单，避免权限指向过期集群列表。
- `read` / `write` 必须至少指定一个集群，否则拒绝：无集群的权限是空授权，写在 Token 列表里会误导操作者。
- `McpTokenService` 仍为 admin 专用，因此 `k8s_viewer` 无法给自己扩容。

## 入口

### Connect API

`KubernetesService.ListClusters` 返回调用者可访问的集群摘要，按展示名排序。禁用或凭据加载失败的集群不出现在结果中——宣告一个随后必然失败的集群比不列出更糟。

调用者没有任何 Kubernetes 权限时返回 `PermissionDenied`，而不是空列表，以便区分「未授权」与「没有配置集群」。已安装 `Registry` 但尚无任何集群时返回**空列表**：这是从静态配置迁移过来后的正常初始状态，管理员随后从控制台添加第一个集群即可，因此不再返回 `FailedPrecondition`（仅在 Kubernetes 能力完全未接线时才会如此）。

### MCP

九个 `k8s_*` 工具（`k8s_list_clusters` + 4 个只读 + 4 个写）在 Kubernetes 域服务已接线时**始终注册**，包括启动时一个集群都没有的部署。集群由管理员在运行期从 Web 控制台创建，若按「是否有集群」门控注册，刚添加的集群会对所有已连接的 MCP 客户端不可见，直到服务重启。

未接线（`WithKubernetes(nil)`）时九个工具全部不注册——「能力缺失」仍然是诚实的缺失，不会伪装成权限问题。

0 集群时的行为是可控的，而不是报错：

- `k8s_list_clusters` 返回空列表 `[]`（已授权 Token）。
- 四个只读与四个写工具对任何 `cluster_id` 都 fail-closed 返回固定的 `permission denied` 句，因此空部署也不会成为集群存在性的探针。

**MCP 绝不暴露集群连接管理能力**：不存在创建/编辑/删除集群、启停、轮换凭据或测试连接的工具。`KubernetesClusterService` 是控制台 admin 独占的 Connect 服务，MCP Token 无法调用它（且平台层面 MCP Token 根本不是控制台会话），域层 `Principal.AuthorizeManagement()` 对 `Source==mcp` 一律拒绝，形成第二道结构性兜底。

## 资源只读查询（T2）

### 支持的资源类型

资源类型是**封闭集合**，未识别的类型直接拒绝（`InvalidArgument`），不会透传给 dynamic client：

| 资源 | 作用域 | 必需参数 |
| --- | --- | --- |
| `Namespace` | 集群级 | `cluster_id` |
| `Node` | 集群级 | `cluster_id` |
| `Deployment` | 命名空间级 | `cluster_id` + `namespace` |
| `StatefulSet` | 命名空间级 | `cluster_id` + `namespace` |
| `DaemonSet` | 命名空间级 | `cluster_id` + `namespace` |
| `Job` | 命名空间级 | `cluster_id` + `namespace` |
| `CronJob` | 命名空间级 | `cluster_id` + `namespace` |
| `Pod` | 命名空间级 | `cluster_id` + `namespace` |
| `Service` | 命名空间级 | `cluster_id` + `namespace` |
| `Ingress` | 命名空间级 | `cluster_id` + `namespace` |

`Secret` 与 `ConfigMap` **不在**集合内：前者是凭据，后者可承载配置材料。类型匹配只接受规范名（大小写不敏感），不接受复数或别名。

命名空间级资源缺 `namespace` → `InvalidArgument`；集群级资源**带上** `namespace` 也拒绝（`ErrNamespaceNotApplicable`），而不是静默忽略——静默忽略会让调用者以为读取被收窄了。

### 列表与详情

- **列表**：返回标识性元数据（`kind`、`name`、`namespace`、`uid`、`resource_version`、`generation`、`created_at`、`labels`）、派生 `status`（如 `2/3 ready`、`Running 1/1 ready`、`Ready`）与容器镜像列表。分页 `page_size` 默认 50、上限 200。
- **详情**：在列表字段之外，按类型返回一个专属块：
  - Deployment / StatefulSet / DaemonSet：容器与当前镜像、副本计数、`strategy`、`selector`、派生 `rollout_status`（`complete` / `in_progress` / `failed` / `unknown`）。
  - Job / CronJob：`active` / `succeeded` / `failed` / `completions` / `parallelism`、`schedule`、`concurrency_policy`、`last_schedule_time`。
  - Pod：`phase`、`node_name`、`pod_ip` / `host_ip`、容器与 init 容器状态（含 `state` / `reason` / `restart_count`）、`conditions`、`qos_class`、`owner_kind` / `owner_name`。
  - Service：`type`、`cluster_ip`、`external_ips`、端口映射、`selector`、`load_balancer_ingress`。
  - Ingress：`ingress_class_name`、`rules`（`host` / `path` / `path_type` / 后端 Service 名与端口）、`tls`（`hosts` + `secret_name` **引用**）、`load_balancer_ingress`。
  - Node：`ready`、`kubelet_version`、`os_image`、`container_runtime`、`conditions`、`addresses`、`capacity_*`、`unschedulable`。
  - Namespace：`phase`。

### Workload → Pod 关联

Workload 详情额外返回 `related_pods`，用于从失败的 Workload 直接下钻到 Pod：

- Deployment / StatefulSet / DaemonSet / Job：用 Workload 自身的 `selector` 列出 Pod，再按命名空间校验。
- **CronJob**：CronJob 拥有 Job 而非 Pod，因此显式走 `CronJob → Job → Pod` 所有权链，而不是依赖 selector。CronJob 自身的 selector 并不可靠地匹配其 Job 创建的 Pod。
- selector 非法或为空时返回空列表而非失败：这是集群对象的问题，不应让整个详情读取失败。

### 关联 Events

`ListResourceEvents` 按 **involved object** 匹配（`kind` + `name`，可选 `uid`），不按 label selector——后者无法可靠关联事件。返回 `type`、`reason`、`message`、`count`、`first_timestamp` / `last_timestamp`、`involved_*`、`reporting_component`，按最近时间倒序。

- 命名空间级资源：在其 namespace 内查询。
- 集群级资源（`Node`）：**跨全部命名空间**查询，因为集群级对象的事件记录在发出它的控制器的命名空间里，通常但不保证是 `default`。
- 传入 `uid` 时排除同名但已重建对象的事件。
- `count` 缺失时（部分 API Server 对单次事件写 0）归一为 1。

### Pod 容器日志

`GetPodLogs` 读取指定容器的当前或上一次运行日志：

- `previous=false`：当前运行。`previous=true`：上一次已终止的运行——crash loop 排障所需。
- `container` 省略且 Pod 只有一个容器时自动解析；多容器 Pod 必须显式指定（猜错会读到别人的日志）。
- 容器不存在 → `ErrContainerNotFound`，错误信息列出可用容器名。
- `previous=true` 但容器从未重启 → `ErrPodLogsUnavailable`，明确说明「没有上一次运行」，而不是返回空日志让人误以为容器安静。
- **安全边界**：`tail_lines` 默认 200、上限 2000；内容字节上限 **1 MiB**，超限截断并置 `truncated=true`。字节上限在**读取时**生效（`io.LimitReader`），不是先全量读入再切片——启动即崩溃的容器可在数秒内产出 GB 级日志。`since_seconds` 上限 7 天。
- 上游错误信息截断到 300 字符并折叠换行后才返回。

### 注解过滤

详情响应中的 `annotations` 是**过滤后**的子集。这是「读 Deployment」不变成「读 Secret」的关键边界：

- **允许列表**（按 key 前缀）：`kubernetes.io/`、`k8s.io/`、`kubectl.kubernetes.io/`、`deployment.kubernetes.io/`、`meta.helm.sh/`、`app.kubernetes.io/`、`apps.kubernetes.io/`，外加 `deployment.kubernetes.io/revision`。
- **敏感标记二次拦截**：即使前缀被允许，key 中出现 `secret` / `token` / `password` / `credential` / `auth` / `certificate` / `private-key` / `api-key` / `access-key` / `last-applied-configuration` 也一律丢弃。`last-applied-configuration` 在列表内，因为 kubectl 会把整个已应用对象存在那里。
- 选择允许列表而非拒绝列表：拒绝列表会在下一个命名约定上失败开放。
- 判定只看 **key**，不看 value——value 无法可靠分类，而允许列表内的 key 按构造可信。

### 入口对照

| 操作 | Connect RPC | MCP 工具 |
| --- | --- | --- |
| 列出资源 | `ListResources` | `k8s_list_resources` |
| 资源详情 | `GetResource` | `k8s_get_resource` |
| 关联 Events | `ListResourceEvents` | `k8s_list_events` |
| 容器日志 | `GetPodLogs` | `k8s_get_pod_logs` |

四个读取 RPC 均只要求 `read`，因此 `k8s_viewer` 可用。MCP 工具的 `cluster_id` 是 schema 必填项，缺失时在进入 handler 前即被拒绝。

## 管理控制台只读视图（T4）

登录后在顶栏「集群」进入 `/kubernetes`。该页面只读：它消费 T1–T3 的 Connect API，不包含任何资源写表单、确认弹窗或审计视图（资源写属 T5；集群连接管理属下文「集群连接管理界面」）。

页头右侧的「管理集群」入口与 0 集群空态的「添加集群」引导**严格仅对 `admin` 可见**：集群连接管理决定「有哪些集群」，比集群资源访问更严格。`k8s_operator` / `k8s_viewer` 看不到该入口；空态下他们看到的是「集群连接由管理员在『管理集群』中添加」与权限提示。

### 路由

目标全部放在 URL 里，刷新或分享链接会重新打开同一视图：

| URL | 视图 |
| --- | --- |
| `/kubernetes` | 重定向到第一个可用集群 |
| `/kubernetes/clusters` | 集群连接管理（admin 独占）；**静态路由，必须注册在动态路由之前** |
| `/kubernetes/:clusterId` | 重定向到该集群的默认资源类型（`Deployment`） |
| `/kubernetes/:clusterId/:kind` | 资源列表；命名空间级类型自动补 `?namespace=` |
| `/kubernetes/:clusterId/:kind/:name?namespace=` | 资源详情 |

五条路由均由 `RequireAuth` 保护：未登录访问会跳转登录页并记住原路径。

`/kubernetes/clusters` 必须注册在 `/kubernetes/:clusterId` **之前**：react-router 按声明顺序匹配，否则动态路由会把 `clusters` 当成集群 id，把操作者送到一个不存在的集群的浏览视图。服务端同样拒绝 `clusters` 作为集群 id，形成两侧一致的守卫。

### 集群切换与上下文隔离

这是本阶段最关键的约束，实现方式是**把选择放在 URL 里而不是组件状态里**：

- 集群、资源类型与 namespace 都是 URL 的一部分。切换集群是一次导航，不是一次状态更新，因此旧集群的 namespace、资源列表与详情状态**不可能**残留——它们在新 URL 里根本不存在。
- **切换集群时 namespace 被丢弃**（不是沿用同名 namespace）。namespace 是每集群各自的对象，沿用 `prod` 正是「把 A 集群的 Pod 显示成 B 集群的」那类错误。
- URL 里的 namespace 若不在**当前集群**的 namespace 列表中，按「未选择」处理并回退到 `default`（无 `default` 时取第一个）。这样手改 URL 或跨集群的旧链接不会静默读一个同名但属于别的集群的 namespace。
- **TanStack Query 的 Query Key 严格包含 `cluster_id`**，命名空间级资源还包含 `namespace`：

  ```text
  ["kubernetes", "resources", cluster_id, kind, namespace]
  ["kubernetes", "resource",  cluster_id, kind, namespace, name]
  ["kubernetes", "events",    cluster_id, kind, namespace, name, uid]
  ["kubernetes", "pod-logs",  cluster_id, namespace, pod_name, container, previous, tail_lines]
  ```

  同名的 `prod/api` 在两个集群里是两条不同的缓存记录，因此不会互相命中。Events 的 key 还包含对象的 `uid`：同名 Pod 被删除重建后，旧对象的事件不会混进新对象。日志的 key 包含 `previous` 与 `tail_lines`：当前日志与上一次日志是两个不同的响应，不是同一份数据的两种视图。
- 所有 Kubernetes 的 key 都以 `kubernetes` 开头，因此 `AuthProvider` 在登录/登出/会话过期时按「除 `settings` 外全部丢弃」清理缓存，会一并清掉它们——上一会话读到的集群数据不会留给下一个会话。

### 十类资源

列表页提供 `Namespace`、`Node`、`Deployment`、`StatefulSet`、`DaemonSet`、`Job`、`CronJob`、`Pod`、`Service`、`Ingress` 十个标签页，顺序与后端封闭集合一致。

- **集群级**（`Namespace`、`Node`）不显示 namespace 选择器，请求的 `namespace` 为空。详情 URL 带上 `?namespace=` 也会被忽略——服务端对集群级资源带 namespace 是拒绝的。
- **命名空间级**必须先解析出 namespace 才发请求：未解析时查询是 `enabled: false`，不会打出一个注定被服务端拒绝的请求。
- 列表行展示名称、派生状态徽标、类型专属的补充列（工作负载显示镜像、Pod 显示节点、其余不显示该列而不是显示空列）与创建时间。状态徽标先看 `n/m ready` 比值再看文字，因此 `Running 0/1 ready` 会被判为异常而不是「Running」。
- 搜索在已加载的一页内过滤名称、状态与镜像。分页为 `page_size=200` 单页，超出时提示用搜索或更具体的 namespace 缩小范围。

### 详情与排障链路

详情页按类型渲染专属块，并统一附带关联 Events：

- **Deployment / StatefulSet / DaemonSet**：副本计数（期望/就绪/可用/已更新）、`strategy`、`selector`、派生 `rollout_status`、容器表，以及**关联 Pod 列表**——每行可直接跳到对应 Pod 详情。
- **Job**：`active` / `succeeded` / `failed` / `completions` / `parallelism`、起止时间、Job 模板声明的容器，以及关联 Pod。
- **CronJob**：`schedule`、`time_zone`、挂起状态、`concurrency_policy`、最近调度时间、活跃 Job 数，以及经 `CronJob → Job → Pod` 链解析的关联 Pod。
- **Pod**：`phase`、节点、Pod IP / Host IP、QoS、重启次数、Owner、容器与 init 容器表、`conditions` 表，以及**日志查看器**。
- **Service**：类型、ClusterIP、External IPs、LoadBalancer 入口、selector 与端口映射表。
- **Ingress**：IngressClass、LoadBalancer 入口、路由规则表（`host` / `path` / `path_type` / 后端 Service 与端口）与 TLS 引用表。TLS 只显示 **Secret 引用名**，Secret 内容不会被读取或返回。
- **Node**：就绪与可调度状态、kubelet / OS / 容器运行时、CPU / 内存 / Pod 容量、地址与 `conditions`。
- **Namespace**：`phase`。
- **注解**：只渲染服务端过滤后的子集，并标注「已过滤敏感项」。

### Pod 日志查看器

- 容器下拉来自 Pod 详情的容器列表；有应用容器时只列应用容器，全部未就绪/未启动（例如卡在 init）时退回 init 容器，避免出现「没有可读容器」的死角。
- 「当前运行 / 上一次运行」用 Tab 切换；**未重启的容器禁用上一次运行**并在旁边说明原因，而不是让操作者发出一个注定失败的请求。
- 行数可选 100 / 200 / 500 / 1000 / 2000，与后端默认 200、上限 2000 一致。
- 响应 `truncated=true` 时显示「已达服务端 1 MiB 上限」的横幅，明确日志不完整，而不是让人以为日志就这么短。
- `previous=true` 且容器无上一次运行时，服务端返回 `FailedPrecondition` 并说明原因；查看器识别该错误后显示「没有上一次运行日志」的中文提示并附服务端原文，不当作一般故障。
- 日志不自动轮询：崩溃容器的日志可能很大，操作者需要的是一个稳定可读的页面。手动「刷新」按钮重新读取。

### 空态与权限提示

- 未登录：跳转登录页。
- `PermissionDenied`（403）：提示当前账号没有 Kubernetes 访问权限，并说明需要的角色。
- `FailedPrecondition`（412）：提示后端 Kubernetes 能力未接线。
- 集群列表为空：引导管理员在 Web 控制台添加第一个集群（`/kubernetes/clusters`），而不是提示「配置文件未配置」——`config.yaml` 的静态集群段已移除。admin 看到「添加集群」按钮；非 admin 看到「集群连接由管理员在『管理集群』中添加」。
- 集群没有 namespace：提示命名空间级资源必须指定 namespace。
- 资源列表为空：区分「该集群/namespace 确实没有该类资源」与「搜索无匹配」。

### 范围边界

- 本节的只读视图本身不包含写操作；写操作在下一节「控制台临时修改（T5）」中说明。
- 不读取 Secret / ConfigMap：前端只调用后端封闭集合内的读取 RPC，没有读取配置材料的路径。
- 未引入新的前端依赖：只使用现有的 React 19、TanStack Query、Radix/shadcn 原语与 lucide-react。

## 控制台临时修改（T5）

在 T4 的只读视图上补齐受控写交互。所有写入走同一个门禁：**目标 + 完整字段差异 + 操作者确认**。

### 可用的写操作

| 资源 | 改镜像 | 扩缩容 | 滚动重启 | 编辑路由 / TLS |
| --- | --- | --- | --- | --- |
| Deployment | ✅ | ✅ | ✅ | — |
| StatefulSet | ✅ | ✅ | ✅ | — |
| DaemonSet | ✅ | **不展示** | ✅ | — |
| Ingress（现有） | — | — | — | ✅ |

控制项由 `kubernetesMutationSupport` 决定，与服务端写矩阵一一对应。DaemonSet 不展示扩缩容：副本数由节点数决定，服务端会拒绝——展示一个注定失败的控件会让操作者开始不信任其他能用的控件。

写权限由会话角色推导，与服务端 `k8s.ConsoleRolePermission` 一致：`admin` / `k8s_operator` 可写，`k8s_viewer` 只读，其他角色无入口。无写权限时面板显示所需角色说明而不是隐藏整块区域，服务端仍会强制鉴权兜底。

### 提交前确认弹窗

每次写入前弹出确认对话框，包含三部分：

1. **目标**：集群**显示名 + ID**、namespace、资源类型与名称。ID 是请求真正携带的值，名称是操作者认得的值，两者都显示。
2. **字段差异（before → after）**：
   - 改镜像：`containers[app].image`，旧镜像 → 新镜像（字段名与服务端审计行一致，便于事后对照）；
   - 扩缩容：`replicas`，旧值 → 新值（缩到 0 也会显示为 `0`，不会被当成空值）；
   - 滚动重启：`template.annotations[kubectl.kubernetes.io/restartedAt]`，旧值 → 「提交时写入当前时间」。时间戳由服务端在提交时决定，弹窗不会编造一个必然对不上的值；
   - Ingress：`spec.rules+spec.tls`，附**逐行 diff**（`−` 移除 / `+` 新增 / 未变），见下。
3. **风险提示**：变更直接提交 Kubernetes API、用于临时验证；滚动重启期间服务容量下降。

仅在操作者显式确认后才提交，并携带详情加载时的 `resource_version`。

> **界面文案约定**：临时修改界面（确认弹窗、Workload/Ingress 修改面板、结果面板）**不包含任何 GitOps 提示**（不回写/reconcile、不提及 Git 提交流程）。这些界面只描述本次操作对 Kubernetes 的影响：目标、字段差异、提交确认，以及操作结果。后端行为仍是直接提交 Kubernetes API，本功能不判断资源是否由外部工具管理。

### Ingress 的整体替换语义与逐行 diff

`UpdateIngress` 是**整体替换** `spec.rules` 与 `spec.tls`，不是补丁。因此：

- 编辑器编辑的是**完整**路由（可增删规则、path、TLS 块），并实时显示提交后的完整路由预览。
- 确认弹窗把前后路由各渲染为「一行一条规则 / 一行一个 TLS 块」，再做**逐行 diff**。未在此处列出的规则会被移除，弹窗逐行标出——这是整体替换唯一诚实的呈现方式。
- 行 diff 用**多重集**遍历而非 LCS：路由行很短，重复行合法（两个完全相同的 TLS 块），计数保留的走法能保证每一行在两侧各出现一次，正好回答操作者真正的问题——「这行还在吗」。
- 编辑区在本地按服务端规则预校验（至少一条规则、path 以 `/` 开头、pathType 三选一、后端 Service 必填、端口号与端口名只能给一个、端口范围、TLS secretName 必填、host 为合法 DNS 或通配 DNS）。有错误时确认按钮禁用并列出问题；服务端仍会再校验一次。

### 受理 vs 回读

提交成功后分两层展示，不合并：

- **API 已受理**：`accepted`、写入后的 `resource_version`、`generation`、`observed_generation`，以及服务端记录的字段变更。文案明确「不代表 rollout 已完成，也不代表流量已切换」。
- **回读的当前状态**：用详情页同一个 Query Key 重新读取对象，因此顺带更新详情页缓存而不是另建一份真相。
  - Workload：副本进度（`ready/desired`）、`rollout_status`、当前镜像、回读时间与对象状态徽标。rollout 未收敛时每 4 秒自动回读，收敛后停止。
  - Ingress：已保存的路由与 TLS（渲染形状与确认弹窗一致，可直接对照）。
  - 两者都提示「流量是否生效请自行验证」；`traffic_verified` 恒为 false。

### 并发冲突

冲突有两条到达路径，都已处理：

- **服务端返回 `Aborted`**：`front/src/lib/api.ts` 把它映射为 **409**，与普通服务器错误区分。
- **本地拒绝过期版本**：服务端在提交前发现版本不匹配时返回 `InvalidArgument`（400），错误文本含 `resource_version` / conflict。因此识别同时看状态码与文案。

命中冲突时：

- 明确提示「资源已被其他操作修改」，说明本次变更**未**写入；
- 提供「重新加载最新状态」按钮重新拉取对象与 `resource_version`；
- **不提供重试按钮**，也不自动刷新版本后重提——那正是静默覆盖他人修改的路径。

### 审计页联动

`front/src/pages/audit-logs.tsx` 升级：

- 识别 `resource_type = kubernetes_cluster`，动作标签覆盖 9 个 K8s 操作（`list_clusters` / `list_resources` / `get_resource` / `list_resource_events` / `get_pod_logs` / `update_workload_image` / `scale_workload` / `restart_workload` / `update_ingress`）。
- 写操作行额外标注「写操作」徽标。
- 资源列直接显示 `资源类型 · namespace/名称`，无需展开即可定位。
- 可展开查看完整 K8s `metadata`：集群、namespace、资源、操作、调用时权限、来源（`api` / `mcp`）、结果，以及日志读取特有的 `container` / `previous` / `bytes` / `truncated`。
- 写操作展开后以 before / after 并排展示修改前后值，供**手动恢复**；`result=rejected` 时标注「被拒绝（未写入集群）」并显示原因。
- 明确**不提供**一键自动回滚：Spec 要求操作者结合审计原值与当前状态手动恢复。

筛选区提示 K8s 行的资源类型是 `kubernetes_cluster`，动作示例含 `update_ingress`。

### MCP 页联动

`front/src/pages/mcp.tsx` 升级：

- 工具列表新增「K8s 只读」（5 个）与「K8s 写入」（4 个）两个标签页，覆盖服务端注册的全部 9 个 `k8s_*` 工具。测试直接比对服务端源码中的工具名与页面列表，任何一侧新增都会失败。
- 说明每类工具**显式传 `cluster_id`**、命名空间级还必须传 `namespace`、集群级必须留空；写工具单次调用即完成校验、提交、回读与审计。
- Token 列表新增「Kubernetes 权限」列，显示权限等级与集群白名单；`none` 显示为「无 K8s 权限」而不是错误态（它是安全的默认值）。
- 生成 Token 时可同时授予 `k8s_permission` 与 `allowed_clusters`，默认 `none` + 空列表。
- 每个 Token 可打开「配置 Kubernetes 权限」弹窗，通过 `UpdateMcpTokenK8sAccess` 一次性替换权限与集群列表。
- 授予非 `none` 权限时必须至少选一个集群：空列表等于没有集群可访问，**不是**通配，前端与服务端都会拒绝。
- 修正了原先「读写工具共用同一组 token，没有更细粒度的权限区分」的过时说法。

### 前端测试

仓库前端无单测框架，本阶段用仓库自带 esbuild 打包后在 node 下运行断言（临时脚本，未入库），共 **52 项**：

- **写流程纯函数 37 项**：权限镜像、写矩阵（含 DaemonSet 无扩缩容、只读类型零写操作）、三类 workload diff、Ingress 路由渲染（含空 host、端口名）、**路由 diff 必须能发现删除规则/删除 TLS/改端口**、逐行 diff（含重复行与空侧）、本地校验 13 条规则、rollout 进度与轮询判定、写目标描述必须含集群 ID 与名称。
- **冲突识别 6 项**：409 与 500/403 区分、`InvalidArgument` 文案路径、无关 400 不误判、缺失 `resource_version` 识别。
- **错误码映射 4 项**：`Aborted → 409`、`FailedPrecondition → 412`、既有 403/400/404 未变。
- **MCP 工具清单 5 项**：页面列表与服务端注册工具集合双向一致、5 读 + 4 写、权限与冲突文案存在、过时说法已移除。

**变异测试 2 项**（均先确认变异可编译）：把 `ingressRouteDiff` 改成恒返回 null（静默丢弃路由变更）→ 删除规则用例失败；把行 diff 改成先去重 → 重复 TLS 块用例失败（实际 0，期望 1）。

## 临时修改（T3）

### 支持的操作

| 资源 | 改镜像 | 扩缩容 | 滚动重启 |
| --- | --- | --- | --- |
| `Deployment` | 是 | 是 | 是 |
| `StatefulSet` | 是 | 是 | 是 |
| `DaemonSet` | 是 | **否**（副本数由节点数决定） | 是 |
| `Ingress` | — | — | — （改为路由/TLS 替换） |

写操作**只覆盖这四类资源**。读支持 10 类，写只支持 4 类，差异是有意的：其余类型的写不在首版范围内，调用会得到明确的 `ErrWriteKindUnsupported`。

- **改镜像**：`container_name` 必须存在于 Pod 模板；只改该容器的 `image`，模板其余字段逐字节保留。
- **扩缩容**：`replicas` 取值 0–1000；DaemonSet 明确拒绝（`ErrScaleDaemonSet`），因为接受一个会被控制器忽略的值比拒绝更糟。
- **滚动重启**：写入 `spec.template.metadata.annotations["kubectl.kubernetes.io/restartedAt"]`，与 `kubectl rollout restart` 同一机制。
- **Ingress 路由替换**：`rules` 整体替换 `spec.rules`，`tls` 整体替换 `spec.tls`。**只改这两个字段**——`ingressClassName`、`annotations`、`labels`、默认后端与 owner references 都因为仍是服务端读到的值而保留。TLS 只写 Secret **引用名**，从不读取 Secret 内容。不支持创建或删除 Ingress：对象不存在返回 `ErrResourceNotFound`。

### 并发控制（决策 3：`resource_version` 必填）

每次写都必须携带 `resource_version`，缺失即 `ErrResourceVersionRequired`。写入流程是：

1. 读取对象；
2. 比对调用方版本与服务端版本（不一致 → `ConflictError`，附当前版本）；
3. 在**读到的对象副本**上就地修改；
4. 带版本前置条件提交 Update；
5. 回读对象并同时报告受理结果与当前状态。

第 2 步给出精确、廉价的冲突信息；第 4 步才是真正的并发保证——当另一个写入者在上面的读与写之间提交时，API Server 返回 `409 Conflict`，本模块同样翻译成 `ConflictError` 并附上回读到的当前版本。**任何情况下都不会自动重试或静默覆盖**。

Connect 侧冲突映射为 `CodeAborted`（并发前置条件失败的标准码）。

### API 受理 vs 当前状态

响应显式分成两半：

- `accepted` + 写后的 `resource_version` / `generation`：API Server **已受理**这次变更。
- `object`：立即回读的对象，字段是**当前已存储**的状态。
- `rollout`（仅 Workload）：回读时的 `desired` / `updated` / `ready` / `available` 副本数与 `rollout_status`，以及 `generation` 与 `observed_generation` 的对比——后者落后说明控制器尚未观察到变更。
- `traffic_verified` **恒为 false**，并在 `note` 中说明：本 API 从不声称请求流量已切换，也不声称 rollout 已完成。操作者需自行验证。

### 入口

| 操作 | Connect RPC | MCP 工具 |
| --- | --- | --- |
| 改镜像 | `UpdateWorkloadImage` | `k8s_update_workload_image` |
| 扩缩容 | `ScaleWorkload` | `k8s_scale_workload` |
| 滚动重启 | `RestartWorkload` | `k8s_restart_workload` |
| Ingress 路由 | `UpdateIngress` | `k8s_update_ingress` |

四个写 RPC 均要求 `write`，因此 `k8s_viewer` 与只读 MCP Token 会被拒绝。MCP 写工具是**单次调用即完成**校验、提交、回读与审计，没有额外的确认步骤——确认由调用方在读到对象与 `resource_version` 时完成。

### 审计与手动恢复

每次写（成功、冲突、参数错误、越权）都记录一行审计：操作者、来源（`api`/`mcp`）、集群、namespace、资源类型与名称、操作、`before` / `after`、结果（`accepted` / `rejected`）。

`before` / `after` 是 `field=value; field=value` 形式的字符串，例如：

```
before: containers[app].image=ghcr.io/example/api:v1
after:  containers[app].image=ghcr.io/example/api:v2
```

Ingress 的变更把整条路由渲染成可比较的字符串，例如 `host=air.example.test;path=/api(Prefix)->api:80 | tls=air.example.test->air-tls-secret`。这个格式的**全部用途就是手动恢复**：操作者从审计页读出 `before`，重新读取对象拿到当前 `resource_version`，再把原值提交回去即可。集成测试 `TestManualRecoveryOfWorkloadImage` / `...Replicas` / `...IngressRoute` 正是这样做的——解析审计行、按原值提交、回读确认。

审计中的值来自响应已经暴露的脱敏字段，因此审计行不可能比响应持有更多信息；凭据、kubeconfig 与 Secret 内容都不会出现。

## 集群连接管理界面（admin）

`/kubernetes/clusters` 是集群连接的唯一管理入口。它与 `/kubernetes` 资源浏览器严格分离：浏览器消费 `KubernetesService`（`admin` / `k8s_operator` / `k8s_viewer` 均可用），本页消费 `KubernetesClusterService`（**仅 `admin`**）。非 admin 直接访问会看到明确的「仅 admin 角色可以管理集群连接」说明，且页面**不会**发起请求——用一个 403 去解释一个本来就知道答案的问题只是多一次往返。

### 列表

每行展示集群 `id`、名称、连接方式（`Kubeconfig` / `Bearer Token` / `mTLS 客户端证书`）、脱敏 `server_host`、启停开关、可用状态徽章（可用 / 已停用 / 不可用 + 受控 `status_error` 摘要）、最近验证时间（相对时间，hover 显示绝对时间）与三个操作：

- **测试连接**：探测已保存的集群（用已存凭据），成功则刷新 `last_verified_at`。停用的集群不可测试（按钮禁用并说明原因）。
- **编辑**：打开表单，见下。
- **删除**：确认弹窗明确「仅移除 NeoLine 中的集群连接配置，**不会影响或修改远端 Kubernetes 集群**」，并说明引用该 id 的 MCP Token 不会被改写、其 `allowed_clusters` 该项自动失效（fail-closed）。

管理视图**包含**已停用与当前不可用的集群：隐藏一个坏集群等于隐藏唯一需要修的那个。

### 新增 / 编辑表单

- **基本信息**：集群 `id`（创建必填、按 slug 规则即时校验；编辑时只读，因为它已是 URL 段与 Token 白名单的取值）、展示名称、启用开关。
- **三 Tab 连接方式**：与三种互斥认证方式一一对应。每个 Tab **只提交自己那一类的字段**——服务端拒绝携带两种身份的提交，把所有字段一起发「以防万一」会把一次合法保存变成 `InvalidArgument`。
- **Kubeconfig Tab**：支持上传 `.yaml` / `.yml` / `.kubeconfig` / `.conf` / `.txt`（浏览器 `FileReader` 读文本）或直接粘贴。文件内容进入与粘贴相同的字段，**不涉及任何服务端路径**。Context 列表由后端 `ParseKubeconfigContexts` 解析后渲染为下拉（400ms 防抖），含「使用文档 `current-context`」选项；解析失败就地显示受控错误。
- **API Server Tab（token / mTLS）**：`api_server`（编辑时**可改**）、可选 CA、`insecure_skip_tls_verify` 开关（开启时显示醒目 TLS 风险提示）、`bearer_token`（掩码）或 `client_cert` / `client_key`（PEM 文本区）。
- **编辑留空保留**：所有凭据字段初始为空，空值**不进入**提交，与后端「空 = 保留」语义一致。表单顶部与凭据区都明确写出这条规则。**永不回显任何旧凭据**：服务端只返回 `credential_configured` / `ca_configured` 布尔，因此凭据输入框显示的是占位提示而非掩码值。
- **仅在实际变更时携带字段**：提交体比较表单值与已存值，只有 `api_server` 或 `insecure_skip_tls_verify` 真的不同才写入请求。这是「纯元数据编辑零探测」在前端侧的实现——否则表单每次都带上 `api_server` 会让一次改名变成一次连接变更。
- **测试连接**：create 发 `cluster_id=""` 的草稿探测（不读不写）；edit 发 `cluster_id` + 覆盖项（不持久化）。失败作为**结果**展示（是否连通、K8s 版本、脱敏 host、受控错误摘要），不是表单错误——「集群不可达」正是操作者问的问题的答案。任何连接字段变更都会清空上一次探测结果，避免一个旧的「连接成功」被读成对新表单的批准。

### 凭据不离开组件状态

凭据只存在于表单组件的 state，弹窗关闭时重置，因此取消的编辑不会把凭据留给下一个弹窗。前端**不**把任何凭据写入 URL、`localStorage` / `sessionStorage` 或 `console.*`；`SecretInput` 使用 `type=password` 与 `autoComplete="new-password"`，避免浏览器把已存凭据自动填进一个语义为「留空保留」的字段。

### 跨页联动

- 每次创建、更新、启停、删除、测试连接成功后，同时失效 `kubernetesQueryKeys.clusterConfigs`（本页）与 `kubernetesQueryKeys.clusters`（资源浏览器的集群下拉 + `/mcp` Token 的 `allowed_clusters` 选择器共用的 key）。因此新增一个集群后，Token 授权页无需刷新即可勾选它。
- `/mcp` 页与 Token 权限编辑器移除「工具仅在服务端配置了集群时注册」「后端未配置任何集群」等旧静态配置文案，改为指向本页并说明添加后即时可用。
- `/audit-logs` 为四个管理操作补中文标签：`create_cluster` / `update_cluster` / `delete_cluster` / `test_cluster_connection`（与 `internal/k8s/cluster_manager.go` 的常量逐字一致），并把 `auth_type` 枚举与 `enabled` / `credential_rotated` 布尔渲染为可读词。

## 审计

Kubernetes 操作复用既有 `audit_logs` 集合与 `SaveAuditLog`，写入规范化元数据：

| 键 | 说明 |
| --- | --- |
| `cluster_id` | 目标集群（必填） |
| `namespace` | 命名空间级操作的目标命名空间 |
| `resource_kind` | Kubernetes 资源类型 |
| `resource_name` | 资源名 |
| `operation` | 操作名 |
| `permission` | 调用时的 Kubernetes 权限 |
| `source` | `api` 或 `mcp` |
| `before` / `after` | 修改前后的脱敏字段值（T3 起使用） |
| `result` | 补充结果语义（如 `accepted` / `observed`） |
| `container` | 日志读取的目标容器名 |
| `previous` | 日志读取是否为上一次运行 |
| `bytes` / `truncated` | 日志读取返回的字节数与是否被截断 |
| `resource_uid` | 详情读取的对象 UID |
| `related_pods` | Workload 详情解析到的关联 Pod 数量 |
| `before` / `after` | 写操作的规范化前后值（`field=value` 形式） |
| `result` | `accepted` 或 `rejected` |

`resource_type` 固定为 `kubernetes_cluster`，`resource_id` 为集群 id。被拒绝的调用同样记录：谁能看到哪些集群、谁尝试了被拒的操作，正是运维需要的证据。

审计写入失败只记日志，不影响已完成的用户操作（`TestAuditSinkFailureDoesNotFailTheOperation` 固定这一行为：集群写入已经发生，把它报成失败会诱导操作者重试，从而写两次）。

MCP 的 Kubernetes 工具**只**由领域服务写审计，不再叠加通用 MCP 审计包装，避免一次调用产生两行互相矛盾的记录（一行有集群与资源，一行只有工具名）。`TestAuditRowCountPerOperation` 对 9 个操作逐一断言「一次操作恰好一行」。

## 最小权限 Kubernetes RBAC

NeoLine 只用两个 ServiceAccount 级别的凭据即可满足首版全部能力：一个只读、一个可写。两者都**不授予** Secret 读取权限——本功能没有任何路径读取 Secret 内容，Ingress 的 TLS 只保存引用名。

### 只读角色（10 类资源 + Events + Pod 日志）

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: neoline-k8s-viewer
rules:
  # 集群级只读：命名空间与节点。
  - apiGroups: [""]
    resources: ["namespaces", "nodes"]
    verbs: ["get", "list"]
  # 命名空间级只读：工作负载、Pod、Service。
  - apiGroups: [""]
    resources: ["pods", "services"]
    verbs: ["get", "list"]
  - apiGroups: ["apps"]
    resources: ["deployments", "statefulsets", "daemonsets"]
    verbs: ["get", "list"]
  - apiGroups: ["batch"]
    resources: ["jobs", "cronjobs"]
    verbs: ["get", "list"]
  - apiGroups: ["networking.k8s.io"]
    resources: ["ingresses"]
    verbs: ["get", "list"]
  # 关联 Events：集群级对象的事件可能落在任意命名空间。
  - apiGroups: [""]
    resources: ["events"]
    verbs: ["get", "list"]
  # Pod 日志子资源。只给 pods/log，不给 pods/exec 或 pods/portforward。
  - apiGroups: [""]
    resources: ["pods/log"]
    verbs: ["get"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: neoline-k8s-viewer
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: neoline-k8s-viewer
subjects:
  - kind: ServiceAccount
    name: neoline-k8s-viewer
    namespace: neo-line
```

### 写入角色（只读 + 指定工作负载与 Ingress）

写入角色在只读角色之上**只**增加四个写动作，且仍然没有 Secret 权限：

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: neoline-k8s-operator
rules:
  # 先具备只读能力。
  - apiGroups: [""]
    resources: ["namespaces", "nodes", "pods", "services", "events"]
    verbs: ["get", "list"]
  - apiGroups: ["apps"]
    resources: ["deployments", "statefulsets", "daemonsets"]
    verbs: ["get", "list"]
  - apiGroups: ["batch"]
    resources: ["jobs", "cronjobs"]
    verbs: ["get", "list"]
  - apiGroups: ["networking.k8s.io"]
    resources: ["ingresses"]
    verbs: ["get", "list"]
  - apiGroups: [""]
    resources: ["pods/log"]
    verbs: ["get"]
  # 写：改镜像、扩缩容与滚动重启都走 patch/update 工作负载。
  # DaemonSet 只需 patch（扩缩容被本功能拒绝），但 update 一并授予以便滚动重启。
  - apiGroups: ["apps"]
    resources: ["deployments", "statefulsets", "daemonsets"]
    verbs: ["patch", "update"]
  # 写：Ingress 路由与 TLS 引用整体替换。
  - apiGroups: ["networking.k8s.io"]
    resources: ["ingresses"]
    verbs: ["patch", "update"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: neoline-k8s-operator
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: neoline-k8s-operator
subjects:
  - kind: ServiceAccount
    name: neoline-k8s-operator
    namespace: neo-line
```

### 收窄到指定命名空间

上例是集群级授权。若只需管理个别命名空间，把命名空间级规则改为 `Role` + `RoleBinding`，仅保留 `namespaces`、`nodes` 与 `events`（集群级读取）为 `ClusterRole`：

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: neoline-k8s-operator
  namespace: prod            # 只在这个命名空间内授权
rules:
  - apiGroups: [""]
    resources: ["pods", "services"]
    verbs: ["get", "list"]
  - apiGroups: [""]
    resources: ["pods/log"]
    verbs: ["get"]
  - apiGroups: [""]
    resources: ["events"]
    verbs: ["get", "list"]
  - apiGroups: ["apps"]
    resources: ["deployments", "statefulsets", "daemonsets"]
    verbs: ["get", "list", "patch", "update"]
  - apiGroups: ["batch"]
    resources: ["jobs", "cronjobs"]
    verbs: ["get", "list"]
  - apiGroups: ["networking.k8s.io"]
    resources: ["ingresses"]
    verbs: ["get", "list", "patch", "update"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: neoline-k8s-operator
  namespace: prod
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: neoline-k8s-operator
subjects:
  - kind: ServiceAccount
    name: neoline-k8s-operator
    namespace: neo-line
```

### 绝不要授予的权限

| 权限 | 为什么不能给 |
| --- | --- |
| `secrets` 的任意动词 | 本功能不读 Secret；一旦授予，凭据边界就只剩代码正确性，而不是 RBAC 也拦不住 |
| `pods/exec`、`pods/attach`、`pods/portforward` | 本功能只读日志，不需要进入容器 |
| `create`、`delete` 于任何资源 | 首版只做「现有资源的临时修改」，不支持创建或删除 |
| `*` 通配 verbs 或 resources | 会把上述两类一起放开 |

### 生成 ServiceAccount 的 kubeconfig

```bash
# 1. 创建 ServiceAccount（token 由集群签发，无需手工保存私钥）。
kubectl -n neo-line create serviceaccount neoline-k8s-viewer

# 2. 绑定上面的 ClusterRole。
kubectl apply -f neoline-k8s-viewer-rbac.yaml

# 3. 为它生成一个 kubeconfig 文档并打印到标准输出。
#    使用 TokenRequest 签发短期 token（1.24+ 默认不再自动创建长期 Secret）。
TOKEN=$(kubectl -n neo-line create token neoline-k8s-viewer --duration=8760h)
APISERVER=$(kubectl config view --minify -o jsonpath='{.clusters[0].cluster.server}')
CA=$(kubectl config view --raw --minify -o jsonpath='{.clusters[0].cluster.certificate-authority-data}')

cat <<EOF
apiVersion: v1
kind: Config
clusters:
  - name: air
    cluster:
      server: ${APISERVER}
      certificate-authority-data: ${CA}
contexts:
  - name: air-viewer
    context: { cluster: air, user: air-viewer }
current-context: air-viewer
users:
  - name: air-viewer
    user: { token: ${TOKEN} }
EOF
```

# 4. 在控制台 `/kubernetes/clusters` 点击「添加集群」，选择 kubeconfig 方式，
#    把上面输出的整份文档粘贴进文本框（或保存为 .yaml 后上传），填写集群 ID
#    与名称，先「测试连接」再保存。
```

该文档**不需要**保存到宿主机任何路径，也不需要挂载进容器：服务端没有任何接受
文件路径或环境变量名的字段，凭据只存在于 MongoDB 与内存中的 `RestConfig`。
同一个集群若要换用另一份 kubeconfig，直接在控制台编辑并粘贴新文档即可。

每个集群各自上传一份、各自独立的 `RestConfig` 与 `Clientset`，**不要**复用同一份
kubeconfig 指向不同集群——代码只能保证每个集群只使用自己声明的来源，无法阻止
运维把两个集群配成同一份文件（见 [ADR-0010](./adr/0010-kubernetes-cluster-console-management.md)）。

## MCP 工具清单与调用示例

全部 9 个工具（5 只读 + 4 写入）都**显式要求 `cluster_id`**，命名空间级资源还要求 `namespace`；集群级资源（`Namespace`、`Node`）的 `namespace` 必须为空。没有「当前集群」这种隐式上下文。

### 只读工具

| 工具 | 关键参数 |
| --- | --- |
| `k8s_list_clusters` | — |
| `k8s_list_resources` | `cluster_id`、`kind`、`namespace`（集群级留空） |
| `k8s_get_resource` | `cluster_id`、`kind`、`namespace`、`name` |
| `k8s_list_events` | `cluster_id`、`kind`、`name`、`namespace`、可选 `uid` |
| `k8s_get_pod_logs` | `cluster_id`、`namespace`、`pod_name`、`container`、`previous`、`tail_lines` |

### 写入工具

四个写工具的目标与并发字段都**嵌套在 `target` 对象内**（`target.cluster_id` / `target.namespace` / `target.name` / `target.resource_version`），其余字段在顶层。`resource_version` 在 schema 中是 `target` 的必填项，缺失会在进入 handler 前被拒绝。

| 工具 | `target`（必填对象） | 顶层参数 |
| --- | --- | --- |
| `k8s_update_workload_image` | `cluster_id`、`namespace`、`name`、`resource_version` | `kind`、`container_name`、`image` |
| `k8s_scale_workload` | `cluster_id`、`namespace`、`name`、`resource_version` | `kind`、`replicas` |
| `k8s_restart_workload` | `cluster_id`、`namespace`、`name`、`resource_version` | `kind` |
| `k8s_update_ingress` | `cluster_id`、`namespace`、`name`、`resource_version` | `rules`、`tls` |

写工具**单次调用即完成**校验 → 提交 → 回读 → 审计，响应区分「API 已受理」与「回读的当前状态」，`traffic_verified` 恒为 `false`。

### JSON-RPC 调用示例

列出工具：

```bash
curl -sN https://neo-line.example.com/api/mcp \
  -H "Authorization: Bearer $MCP_TOKEN" \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'
```

列出集群（先确认 Token 被授予了哪些集群）：

```bash
curl -sN https://neo-line.example.com/api/mcp \
  -H "Authorization: Bearer $MCP_TOKEN" \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -d '{
    "jsonrpc":"2.0","id":2,"method":"tools/call",
    "params":{"name":"k8s_list_clusters","arguments":{}}
  }'
```

列出某集群某命名空间的 Deployment：

```bash
curl -sN https://neo-line.example.com/api/mcp \
  -H "Authorization: Bearer $MCP_TOKEN" \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -d '{
    "jsonrpc":"2.0","id":3,"method":"tools/call",
    "params":{"name":"k8s_list_resources","arguments":{
      "cluster_id":"air","kind":"Deployment","namespace":"prod"
    }}
  }'
```

读取 Pod 的上一次运行日志（crash loop 排障）：

```bash
curl -sN https://neo-line.example.com/api/mcp \
  -H "Authorization: Bearer $MCP_TOKEN" \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -d '{
    "jsonrpc":"2.0","id":4,"method":"tools/call",
    "params":{"name":"k8s_get_pod_logs","arguments":{
      "cluster_id":"air","namespace":"prod","pod_name":"api-7d9f-abcde",
      "container":"app","previous":true,"tail_lines":500
    }}
  }'
```

改镜像（必须先读到 `resource_version`）：

```bash
# 1. 先读详情拿到 resource_version。
curl -sN https://neo-line.example.com/api/mcp \
  -H "Authorization: Bearer $MCP_TOKEN" \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -d '{
    "jsonrpc":"2.0","id":5,"method":"tools/call",
    "params":{"name":"k8s_get_resource","arguments":{
      "cluster_id":"air","kind":"Deployment","namespace":"prod","name":"api"
    }}
  }'
# 响应中的 summary.resource_version 即下一步要回传的值。

# 2. 携带该版本提交。版本过期会返回 Aborted（并发冲突），不会静默覆盖。
curl -sN https://neo-line.example.com/api/mcp \
  -H "Authorization: Bearer $MCP_TOKEN" \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -d '{
    "jsonrpc":"2.0","id":6,"method":"tools/call",
    "params":{"name":"k8s_update_workload_image","arguments":{
      "target":{
        "cluster_id":"air","namespace":"prod","name":"api",
        "resource_version":"<上一步读到的值>"
      },
      "kind":"Deployment",
      "container_name":"app","image":"ghcr.io/example/api:v2"
    }}
  }'
```

## 操作者真实环境验收步骤

以下步骤由操作者在真实环境手动执行。**开发与自动化测试从不连接真实集群**（全部基于 mock kubeconfig 与 `httptest` 假 API Server）。

### 前置条件

1. 已在控制台 `/kubernetes/clusters` 创建 `air` 与 `tiger` 两个集群（各用自己的 kubeconfig 或 API Server 凭据），两者均显示为可用。
2. 两个集群都存在同名 namespace（如 `prod`）与同名工作负载（如 `api`），且内容可区分（不同镜像 tag）。
3. 操作者账号为 `admin` 或 `k8s_operator`；若只验收只读能力可用 `k8s_viewer`。
4. 准备一个 MCP Token，并显式授予 `k8s_permission=write` 与 `allowed_clusters=["air","tiger"]`（MCP 页「访问 Token」→ 配置 Kubernetes 权限）。

### A. `air` 只读与排障验收

| 步骤 | 期望结果 |
| --- | --- |
| A1 打开 `/kubernetes`，顶栏可见「集群」 | 自动进入第一个可用集群，URL 形如 `/kubernetes/air/Deployment` |
| A2 切换集群下拉，确认 `air` 与 `tiger` 都在列表中且显示 `server_host` | 列表只含当前账号有权限的集群，无 kubeconfig 路径或凭据 |
| A3 逐个点击 10 个类型标签 | 每类都有数据（或明确空态），无报错 |
| A4 进入 `air` 的 Deployment `api` 详情 | 显示副本计数、`rollout_status`、容器镜像、关联 Pod 列表 |
| A5 点关联 Pod 中的任意一个 | 跳到该 Pod 详情，namespace 保留 |
| A6 查看 Pod 详情的「关联 Events」 | 有事件且 message 与 `air` 一致（不是 `tiger` 的） |
| A7 日志查看器选择容器，看「当前运行」 | 日志内容来自 `air` 的 Pod |
| A8 找一个重启过的容器，切到「上一次运行」 | 显示上一次终止运行的日志；未重启的容器该选项被禁用并说明原因 |
| A9 把行数从 200 改到 2000 | 重新读取，行数/字节数更新 |

### B. `air` 写入与回读验收

| 步骤 | 期望结果 |
| --- | --- |
| B1 在 `air` 的 Deployment 详情把镜像改成一个可回滚的 tag，点「修改镜像」 | **先弹出确认框**，显示 `air（air）· prod/api · Deployment` 与 `containers[app].image` 的 before→after |
| B2 取消 | 不发任何请求，对象未变 |
| B3 再次操作并确认 | 出现「API 已受理」（含新 `resourceVersion`）与「回读的当前状态」两层 |
| B4 观察回读面板 | 副本进度与 `rollout_status` 更新；未收敛时每 4 秒自动回读，收敛后停止 |
| B5 用 `kubectl -n prod get deploy api -o jsonpath='{.spec.template.spec.containers[0].image}'` 核对 | 与提交值一致 |
| B6 点「调整副本数」，把 3 改成 4 并确认 | 确认框显示 `replicas` 的 3 → 4；提交后回读显示 4 |
| B7 点「滚动重启」并确认 | 确认框说明写入 `restartedAt` 注解且时间由服务端决定；提交后 Pod 逐个替换 |
| B8 对 DaemonSet 详情页 | **没有**扩缩容控件，并说明原因 |
| B9 检查确认弹窗、修改面板与结果面板的全部文案 | **不出现** GitOps / reconcile / Git 提交相关提示；只描述目标、字段差异、提交确认与 Kubernetes 操作结果 |

### C. Ingress 整体替换验收

| 步骤 | 期望结果 |
| --- | --- |
| C1 进入 `air` 的 Ingress 详情，改动一条 path 的后端端口 | 编辑区实时显示提交后的完整路由预览 |
| C2 点「提交路由变更」 | 确认框出现**逐行 diff**：未变行灰显、修改行以 `−`/`+` 成对出现 |
| C3 删除一条规则后再确认 | 确认框中该规则以 `−` 加删除线出现（**不是**静默消失） |
| C4 确认提交 | 「API 已受理」+「回读的当前状态」显示已保存路由，与提交内容一致 |
| C5 用 `kubectl -n prod get ingress api -o yaml` 核对 | `spec.rules` 与 `spec.tls` 与提交一致；`ingressClassName`、注解、labels 仍在 |
| C6 故意把某条 path 的 pathType 改成非法值 | 编辑区列出错误、确认按钮禁用（服务端也会拒绝） |

### D. 并发冲突验收

| 步骤 | 期望结果 |
| --- | --- |
| D1 打开 `air` Deployment 详情的修改面板，但**不要**提交 | — |
| D2 在另一个终端用 `kubectl` 改同一对象（如改 label） | 对象的 `resourceVersion` 前进 |
| D3 回到控制台提交镜像修改 | 提示「资源已被其他操作修改」，说明本次变更**未**写入；只提供「重新加载最新状态」，**没有**重试按钮 |
| D4 点「重新加载最新状态」 | 取得最新 `resourceVersion`；再次提交可成功 |
| D5 用 `kubectl` 核对 D3 的镜像 | 仍是旧值（确认未被覆盖） |

### E. 审计与手动恢复验收

| 步骤 | 期望结果 |
| --- | --- |
| E1 打开「审计」页，资源类型填 `kubernetes_cluster`，动作填 `update_workload_image` | 只显示 K8s 写操作行 |
| E2 展开任一行 | 显示集群、namespace、资源、操作、权限、来源（`api`/`mcp`）、结果，以及 before/after 并排 |
| E3 从 before 抄下原镜像值 | 该值即手动恢复的依据；页面**没有**一键回滚按钮 |
| E4 回到 Deployment 详情，把镜像改回 before 的值 | 提交成功，审计新增一行（恢复本身也被记录） |
| E5 用 `kubectl` 核对 | 镜像已回到原值 |
| E6 对副本数与 Ingress 路由重复 E1–E5 | 同样可恢复 |
| E7 找一个被拒绝的写操作行 | 标注「被拒绝（未写入集群）」，有目标集群与资源，且无 before/after |

### F. `air` + `tiger` 同名资源隔离验收

这是最关键的一组：两个集群有同名 namespace 与同名对象，任何串集群都会在内容上显形。

| 步骤 | 期望结果 |
| --- | --- |
| F1 在 `air` 与 `tiger` 各准备同名 `prod/api` Deployment，镜像 tag 不同 | 如 `air-image:v1` 与 `tiger-image:v1` |
| F2 控制台打开 `air` 的 `api` 详情，记下镜像 | 是 `air-image:*` |
| F3 切到 `tiger`（同一 URL 结构，只换 cluster 段） | 显示 `tiger-image:*`；namespace 与详情状态不残留 |
| F4 在 `tiger` 页面刷新浏览器 | 仍是 `tiger` 的视图（集群在 URL 里） |
| F5 把 URL 改成 `air` 但保留 `?namespace=prod` | 显示 `air` 的数据（namespace 在两个集群都存在，属正常） |
| F6 在 `air` 改镜像并提交 | 只有 `air` 变化；用 `kubectl --context tiger` 核对 `tiger` 的镜像**未变**、`resourceVersion` **未变** |
| F7 在 `air` 看关联 Events | message 是 `air` 的，不是 `tiger` 的 |
| F8 在 `air` 看 Pod 日志 | 内容带 `air` 标记 |
| F9 审计页按 `cluster_id` 过滤 | 每个写操作行的 `cluster_id` 与实际目标一致，没有串集群 |
| F10 用只授予 `allowed_clusters=["air"]` 的 MCP Token 调 `k8s_get_resource` 指向 `tiger` | 返回权限拒绝，且 `tiger` 侧无任何请求记录 |

### G. 凭据边界验收

| 步骤 | 期望结果 |
| --- | --- |
| G1 触发一次失败（如提交一份含 `exec` 的 kubeconfig，或把已保存集群的凭据改错） | 错误信息只含固定 sentinel，不含路径、token 或证书内容 |
| G2 检查后端结构化日志 | 无 `kubeconfig_path`、无 bearer token、无 `BEGIN CERTIFICATE` |
| G3 检查审计页所有 K8s 行 | 无凭据材料 |
| G4 检查 `/kubernetes` 集群下拉 | 只有 `id`、展示名与 `server_host`（`scheme://host`） |
| G5 配置错误的集群 | 该集群 fail-closed 且不出现在列表中，其他集群不受影响 |

### H. MCP 入口验收

| 步骤 | 期望结果 |
| --- | --- |
| H1 MCP 页「工具列表」 | 可见「K8s 只读（5）」与「K8s 写入（4）」两个标签页，共 9 个工具 |
| H2 用只读 Token 调写工具 | 明确拒绝；不触达集群 |
| H3 用未授予集群的 Token 调 `k8s_list_clusters` | 返回空列表或拒绝（取决于 `k8s_permission`），不是通配 |
| H4 用 `previous=true` 调 `k8s_get_pod_logs` 指向未重启容器 | 返回明确「没有上一次运行」的错误，不是空日志 |

### I. 集群连接管理验收（`/kubernetes/clusters`）

前置：一个 `admin` 账号，以及一个 `k8s_operator` 或 `k8s_viewer` 账号。

| 步骤 | 期望结果 |
| --- | --- |
| I1 以 `admin` 打开 `/kubernetes` | 页头右侧有「管理集群」按钮 |
| I2 以 `k8s_operator` / `k8s_viewer` 打开 `/kubernetes` | **没有**「管理集群」按钮；集群资源浏览不受影响 |
| I3 以非 admin 直接在地址栏输入 `/kubernetes/clusters` | 显示「仅 admin 角色可以管理集群连接」说明与返回链接；浏览器网络面板**没有** `KubernetesClusterService` 请求 |
| I4 在全新部署（0 集群）以 `admin` 打开 `/kubernetes` | 空态显示「还没有可用的集群」+「添加集群」按钮；页面**不出现** `config.yaml` 或 `kubernetes.clusters` 字样 |
| I5 点「添加集群」，选 Kubeconfig Tab，上传一个真实 kubeconfig 文件 | 文本框填入文件内容；随后出现 Context 下拉，含「使用文档 current-context」与各 context 名称 |
| I6 先点「测试连接」 | 就地显示「连接成功」+ K8s 版本 + 脱敏 `server_host`；**此时尚未保存**（列表里没有它） |
| I7 点「保存」 | 弹窗关闭，列表出现该集群，状态「可用」，最近验证为「刚刚」 |
| I8 回到 `/kubernetes` | 集群下拉立即出现新集群（无需刷新页面） |
| I9 打开 `/mcp` → 某 Token 的「配置 Kubernetes 权限」 | `allowed_clusters` 选项立即包含新集群 |
| I10 编辑该集群，只改展示名称，凭据字段全部留空并保存 | 保存成功；**不触发**在线探测（可用后端日志或 `last_verified_at` 未变确认）；凭据仍显示「已配置」 |
| I11 编辑同一集群，把 `insecure_skip_tls_verify` 从关改为开并保存 | 出现 TLS 风险提示；保存时执行在线探测；成功后列表该集群仍可用 |
| I12 把该集群（现为 `insecure=true`）**停掉**（或让 API Server 不可达），再切换启用开关 | 启停成功且**不因探测失败而报错**；`insecure_skip_tls_verify` 仍为开（未被静默改回严格） |
| I13 编辑一个 `api_server_token` 集群，把 `api_server` 改成另一个**可连通**的地址并保存 | 保存前执行在线探测；成功后列表 `server_host` 变为新地址，后续资源请求打到新集群且仍用原凭据 |
| I14 把 `api_server` 改成一个不可连通的地址并保存 | 保存失败（受控错误摘要）；**列表 `server_host` 仍是旧值**，原连接仍可用 |
| I15 编辑一个 `kubeconfig` 集群，尝试在 API Server 字段填地址 | kubeconfig Tab 无该字段；服务端对「kubeconfig + api_server」返回冲突错误 |
| I16 删除一个集群，读确认弹窗 | 明确「仅移除 NeoLine 中的集群连接配置，不会影响或修改远端 Kubernetes 集群」，并说明引用该 id 的 MCP Token 不会被改写 |
| I17 确认删除 | 列表移除该集群；`/kubernetes` 下拉与 `/mcp` 的 `allowed_clusters` 选项同步移除；原 Token 访问该集群被拒（fail-closed） |
| I18 用 `kubectl` 核对被删除的远端集群 | 远端集群**完全未变** |
| I19 打开「审计」页，资源类型填 `kubernetes_cluster` | 能看到 `create_cluster` / `update_cluster` / `delete_cluster` / `test_cluster_connection` 的中文标签 |
| I20 展开一条管理审计行 | 显示连接方式（中文）、启用状态、是否轮换凭据、脱敏 `server_host`；**无**任何凭据材料 |
| I21 检查浏览器地址栏、开发者工具 Application → Local/Session Storage、Console | 无 kubeconfig、token、client key 或 CA 内容；编辑弹窗中凭据输入框为空（不显示掩码的旧值） |
| H5 按上文 JSON-RPC 示例走一遍改镜像 | 单次调用完成提交与回读，审计写入 `source=mcp` |

## 验收追踪矩阵

`KON-317` / `ZOO-20` 的每项验收要求对应的自动化测试或操作者步骤：

| 验收要求 | 自动化测试 | 操作者步骤 |
| --- | --- | --- |
| 每集群独立 kubeconfig / 凭据隔离 | `TestClustersUseIndependentKubeconfigs`、`TestKubeconfigContextSelectsContext`、`TestAPIServerTokenIsIsolated`、`TestRegistryHotReload` | A2 |
| 缺失/错误配置 fail-closed，不回退 `~/.kube/config` | `TestMissingContextFailsClosed`、`TestKubeconfigWithoutCurrentContextFailsClosed`、`TestKubeconfigWithoutCredentialFailsClosed`、`TestMalformedKubeconfigFailsClosed`、`TestDisabledClusterFailsClosed`、`TestAPIServerTokenWithoutTokenFailsClosed`、`TestAPIServerRejectsURLUserinfo`、`TestClusterWithoutCredentialSourceIsRejected` | G5 |
| 控制台提交的 kubeconfig 严格安全拦截（防 LFI/RCE） | `TestKubeconfigRejectsEveryUnsafeConstruct`、`TestKubeconfigRejectsUnsafeConstructInUnusedContext`、`TestKubeconfigSizeIsBounded`、`TestKubeconfigServerMustBeAValidURL`、`TestAuthTypeMixIsRejected` | G2 |
| 三种认证方式与连通性探测 | `TestBuildRESTConfigKubeconfigAuthType`、`TestBuildRESTConfigTokenAuthType`、`TestBuildRESTConfigClientCertAuthType`、`TestProbeReportsControlledSentinel`、`TestProbeRefusesUnusableSpec` | A1 |
| 运行期热刷新与空列表语义 | `TestRegistryHotReload`、`TestRegistryConcurrentHotReload`、`TestServiceListClustersWithoutClusters`、`TestLoadRecordsReportsPerClusterFailure` | A1 |
| 集群连接管理 Admin RPC 与凭据生命周期 | `TestClusterAdminCreateTokenCluster`、`TestClusterAdminUpdateKeepsCredentialOnEmptyFields`、`TestClusterAdminRotationFailureDoesNotOverwrite`、`TestClusterAdminAuthTypeSwitchClearsOldCredential`、`TestClusterAdminDeleteIsImmediate`、`TestClusterAdminTestConnectionSavedClusterUpdatesStamp` | A1 |
| 管理接口 admin 独占（含非 admin 拒绝审计） | `TestClusterAdminRejectsEveryNonAdminRole`、`TestClusterAdminServiceIsAdminOnlyInTheInterceptor`、`TestManagerRequiresAdmin` | G3 |
| 配置导出/导入零集群凭据 | `TestExportConfigNeverIncludesKubernetesClusterCredentials`、`TestExportNeverIncludesKubernetesClusterCredentials`、`TestImportConfigRejectsKubernetesClusterSection`、`TestImportRejectsKubernetesClusterSection` | G3 |
| 凭据不进入响应/错误/日志/审计 | `TestNoCredentialReachesErrorsLogsOrAudit`、`TestNoCredentialsLeakFromRegistry`、`TestCrossClusterReadsShareNoCredential`、`TestWriteAuditNeverCarriesCredential`、`TestNoCredentialsReachReadResponses` | G1–G4 |
| 控制台角色与 MCP Token 权限阶梯 | `TestPermissionLadder`、`TestConsoleRolePermissions`、`TestConsoleK8sPermissionMapping`、`TestHistoricalMcpTokenDefaultsToNone`、`TestNonePermissionHidesClustersEvenWithWildcard`、`TestEmptyAllowlistMeansNoClusters` | H2–H3 |
| MCP `k8s_*` 默认挂载（0 集群亦挂载，未接线则不挂载） | `TestMCPK8sToolsMountWithoutClusters`、`TestMCPK8sToolsAbsentWhenServiceUnwired`、`TestMCPK8sReadToolsMountWithoutClusters`、`TestMCPWriteToolsMountWithoutClusters` | H1 |
| 0 集群启动 → 动态创建三种认证集群 → 控制台与 MCP 即时联动 | `TestE2EZeroClustersThenThreeAuthTypesGoLive`、`TestE2EAllowedClustersTracksConsoleChanges` | A1、H1 |
| 轮换/启停/删除即时生效且不串集群 | `TestE2ERotationSwitchesTheCredentialImmediately`、`TestE2EDisableAndDeleteFailClosedImmediately`、`TestE2EDynamicClustersStayIsolated` | A1–A2 |
| MCP 无集群连接管理能力（工具层与域层双重） | `TestE2EMCPTokenCannotManageClusters`、`TestMCPTokenIsNotAConsoleSession`、`TestNonAdminRolesCannotReachClusterManagement` | G3、H2 |
| 全链路零凭据泄露（含跨入口审计） | `TestE2ECredentialsNeverReachMCPResponsesOrAudit`、`TestEveryRefusalIsAuditedWithoutCredential`、`TestUnsafeKubeconfigsAreRefusedAtEveryDoor`、`TestExportAfterDynamicCreateCarriesNoClusterCredential` | G1–G4 |
| `insecure_skip_tls_verify` presence：失联集群仅启停跳过探测且保留原 TLS 设置 | `TestClusterAdminDisableDarkInsecureClusterSkipsProbe`、`TestManagerDisableDarkInsecureClusterSkipsProbe`、`TestMergeClusterUpdateTLSFlagPresence` | I12 |
| `insecure_skip_tls_verify` 从跳过校验切回严格校验（探测成功/失败双向） | `TestClusterAdminFlipInsecureToStrict`、`TestClusterAdminTestConnectionFlipInsecureToStrict`、`TestClusterAdminTestConnectionOmitsTLSFlagUsesStored`、`TestManagerFlipInsecureToStrict` | I11 |
| 编辑更新 `api_server`（成功热生效 / 失败不覆写旧端点与活 `Clientset`） | `TestClusterAdminUpdateServerHost`、`TestManagerUpdateServerHost`、`TestClusterAdminUpdateOmitsServerHostKeepsEndpoint`、`TestClusterAdminUpdateRejectsInvalidServerHost`、`TestMergeClusterUpdateServerHostValidation`、`TestManagerTestConnectionEditProbesNewEndpoint` | I13–I15 |
| 集群列表按调用者过滤 | `TestListVisibleFiltersByAllowlist`、`TestConsoleListClustersAllowsEveryK8sRole`、`TestMCPK8sListClustersFiltersByTokenGrant` | A2 |
| 10 类资源列表/详情 | `TestEveryKindIsReachableInBothClusters`（10 类 × 2 集群）、`TestListResourcesRoutesToSelectedCluster`、`TestGetResourceRoutesToSelectedCluster` | A3 |
| Secret / ConfigMap 不可达 | `TestSecretKindIsNeverReachable`、`TestSecretsAreUnreachableByAnyKind` | — |
| Workload → 关联 Pod | `TestWorkloadToPodToEventsToLogsChain`、`TestWorkloadDetailCarriesClusterSpecificImage` | A4–A5 |
| 关联 Events（含集群级跨命名空间） | `TestWorkloadToPodToEventsToLogsChain`、`TestClusterScopedEventsSearchAllNamespaces`、`TestEventsMatchOnlyTheRequestedObject` | A6、F7 |
| Pod 当前/上一次容器日志 | `TestWorkloadToPodToEventsToLogsChain`、`TestPodLogsPreviousRunRequiresATermination`、`TestPodLogsUnknownContainerNamesTheContainer`、`TestReadCappedLogBoundsTheReader`、`TestPodLogTailLinesAreClamped` | A7–A9 |
| 注解过滤（不泄露配置材料） | `TestAnnotationFilterDropsConfigurationMaterial`、`TestAnnotationFilterKeepsOperationalMetadata`、`TestAnnotationFilterRejectsBlankKeys`、`TestAnnotationFilterValueIsNotInspected` | — |
| Workload 改镜像/扩缩容/滚动重启 | `TestUpdateWorkloadImageAcrossKinds`、`TestScaleWorkload`、`TestRestartWorkloadWritesTheAnnotation`、`TestConsoleUpdateWorkloadImage`、`TestMCPUpdateWorkloadImage` | B1–B7 |
| DaemonSet 拒绝扩缩容 | `TestWriteParameterBoundaries` | B8 |
| Ingress 路由与 TLS 替换、保留无关字段 | `TestUpdateIngressChangesRouting`、`TestUpdateIngressChangesTLSReference`、`TestUpdateIngressPreservesUnmanagedFields`、`TestUpdateIngressValidatesRoute`、`TestUpdateIngressRefusesAnUnchangedRoute` | C1–C6 |
| 两套入口（Connect + MCP）对称 | `TestConsoleWritesAreAudited`、`TestMCPWritesAreAudited`、`TestConsoleTroubleshootingChain`、`TestMCPK8sTroubleshootingChain` | H1–H5 |
| `resource_version` 必填与双路径冲突 | `TestWriteRequiresResourceVersion`、`TestStaleResourceVersionIsRefused`、`TestAPIServerConflictIsReported`、`TestConsoleWriteConflict`、`TestMCPWriteConflict`、`TestUpdateIngressConflict` | D1–D5 |
| 权限/参数/未知集群边界 | `TestWriteRequiresWritePermission`、`TestWriteDeniedForClusterOutsideAllowlist`、`TestWriteParameterBoundaries`、`TestParameterBoundaries`、`TestUnknownClusterIsReported`、`TestAuthorizeRequiresClusterID` | H2–H3 |
| API 受理 vs 回读状态 | `TestConsoleWriteResponseCarriesNoCredential`、`TestMCPWriteResponseCarriesNoCredential`（响应分层字段） | B3–B4、C4 |
| 审计完整（操作者/来源/集群/ns/资源/操作/前后值/结果） | `TestWriteAuditCarriesTheCompleteTarget`、`TestAuditEntryCarriesIdentityAndTarget`、`TestDualClusterAuditRowsStayAttributed`、`TestAuditRowCountPerOperation`、`TestRejectedWriteAuditCarriesTheTarget`、`TestRejectedWriteIsAudited` | E1–E2、E7 |
| 按审计原值手动恢复 + 回读确认 | `TestManualRecoveryOfWorkloadImage`、`TestManualRecoveryOfWorkloadReplicas`、`TestManualRecoveryOfIngressRoute`、`TestAuditRowsNeverMixClustersInOneRecovery` | E3–E6 |
| `air` / `tiger` 同名资源隔离 | `TestListResourcesRoutesToSelectedCluster`、`TestGetResourceRoutesToSelectedCluster`、`TestEventsAndLogsNeverReachTheOtherCluster`、`TestWriteIsolatedBetweenClusters`、`TestIngressWriteIsolatedBetweenClusters`、`TestMCPK8sListResourcesIsolatesClusters`、`TestConsoleListResourcesIsolatesClusters` | F1–F10 |
| 审计写入失败不影响已完成操作 | `TestAuditSinkFailureDoesNotFailTheOperation` | — |

## 测试

```bash
go test ./internal/k8s/... ./internal/store/... ./internal/connectapi/... ./internal/mcpserver/...
```

`internal/k8s` 的隔离与安全测试覆盖：

- 三种认证方式（`kubeconfig`、`api_server_token`、`api_server_client_cert`）各自用独立
  `httptest` TLS Server 验证只收到自己的凭据；mTLS 用 `tls.X509KeyPair` 校验配对。
- 同一 kubeconfig 文档内按 `kubeconfig_context` 选中不同 context，路由到不同 API Server 与凭据。
- `kubeconfig_context` 不存在、无 `current-context`、无凭据、文档非法、集群被禁用、
  `api_server` 非法（含 userinfo / query / fragment / 非 http(s)）时 fail-closed。
- 防 LFI/RCE 负向矩阵：含 `exec`、`auth-provider`、`tokenFile`、
  `certificate-authority`、`client-certificate`、`client-key`、`proxy-url` 的 kubeconfig
  全部被拒，且拒绝文本不回显路径或命令；扫描覆盖整个文档（含未被选中 context）。
- 超限文档（>1 MiB）在解析前拒绝。
- 凭据防泄露：对错误串、结构化日志、审计行、集群列表做整体子串扫描。
- `Registry` 热刷新（创建/轮换/停用/重启用/删除）与 `go test -race` 下的并发读写；
  0 集群返回空列表；单条损坏记录不影响其他集群。

T2 的双模拟集群夹具（`internal/k8s/fixture_test.go`）在 `air` 与 `tiger` 中构造**同名** `prod` namespace 与 10 类**同名**资源，内容按集群名标记，因此任何串集群都会在数据里显形而不只是请求日志里。它覆盖：

- 10 类资源 × 2 集群的列表与详情路由隔离（每类都断言未选中的集群**零请求**）。
- Workload → Pod → Events → 当前日志 → 上一次日志的完整排障链路。
- 注解过滤双向用例：允许列表内的运维注解保留，配置材料类 key（含允许前缀下的 `token` / `secret` / `last-applied-configuration`）丢弃。
- 日志字节上限在**读取时**生效（用一个记录消费字节数的 reader 证明，而非只断言返回长度）。
- 参数边界（缺 `cluster_id` / 缺 `namespace` / 集群级带 `namespace` / 未知类型 / 未知集群）均不触达集群。

T3 的写测试使用同一个双集群夹具，但夹具的假 API Server 会**真的执行 PUT 并校验 `resourceVersion` 前置条件**（与真实 API Server 一致，含 protobuf 编解码），因此冲突用例走的是真实路径而不只是本模块自己的版本比对。覆盖：

- 四类写操作 × 两套入口；`air` 写入不影响 `tiger`（同版本、同镜像、且 tiger **零写入**）。
- 两条冲突路径：调用方版本过期（本地比对）与 API Server 返回 `409`（模拟竞态）。两者都返回 `ConflictError` 并附当前版本，且远端对象保持不变。
- 缺 `resource_version`、未知容器、非法副本数、DaemonSet 扩缩容、非法 Ingress 路由（无规则 / 无 path / 非法 pathType / 无后端 / 同时给端口号与名 / 非法 host / TLS 无 secretName）全部在触达集群前拒绝。
- Ingress 字段保留：`ingressClassName`、`labels` 在路由替换后仍在（并断言集群侧存储值，而不只是响应）。
- 手动恢复闭环：从审计行解析 `before`、按原值重新提交、回读确认，Workload 镜像、副本数与 Ingress 路由各验证一次。

T6 补齐的跨切面回归（`internal/k8s/acceptance_regression_test.go`）。T1–T3 逐项验证了每个操作，这个文件补的是评审者否则只能手工检查的横向性质：

- **Events 与日志的零请求隔离**：这两条按名字解析目标的读路径此前没有断言未选集群零请求，而它们恰好是「名字在两个集群都存在」的路径——串集群会静默返回另一集群的数据而不是报错。现在双向断言内容与请求归属。
- **Ingress 写的双向隔离**：既有 workload 隔离测试只写 `air`，因此「总是写第一个集群」的实现也能通过。新测试两个方向各跑一遍，并用变异测试确认它能抓到该 bug（把 `UpdateIngress` 固定为 `air` → `tiger` 子用例失败并指出 air 的 `resourceVersion` 与 host 被改写）。
- **审计完整性单行断言**：既有测试分散断言各字段；新增断言「一行同时具备操作者、来源、集群、namespace、资源、操作、权限、前后值与结果」，因为少任何一项该行都无法用于手动恢复。
- **被拒绝的写仍记录目标**：断言 `result=rejected`、目标集群/namespace/资源齐全，且不带 before/after（被拒的写没有产生变更，带上是误导）。
- **全功能凭据扫描**：驱动两集群 × 10 类型 × 读/写/错误路径，把全部响应、错误与审计行拼成一个 haystack，扫描两个 bearer token、两个 CA、`BEGIN CERTIFICATE` 与 `Bearer `。变异测试（把 token 拼进列表 status）确认它会失败。
- **覆盖表即测试**：`TestEveryKindIsReachableInBothClusters` 遍历 10 类 × 2 集群，未来新增类型若忘记按集群路由会在这里失败。
- **Secret 不可达的正向尝试**：用 `Secret` / `secret` / `Secrets` / `ConfigMap` / `configmap` 五种写法调用公开 API，全部返回 `ErrKindUnsupported`。
- **交错写的审计归属**：`air`/`tiger` 交替写四个操作，断言每行的 `cluster_id`、`resource_kind`、`resource_id` 与 `after` 都对应请求，而非碰巧正确的值。
- **恢复不串集群**：在 `tiger` 有同名对象的前提下恢复 `air`，断言 `tiger` 的镜像与 `resourceVersion` 均未变、零写入。
- **一次操作恰好一行审计**：对 9 个操作逐一断言，防止 MCP 包装层再次产生第二行矛盾记录。
- **审计写入失败不失败操作**：用一个总是失败的 sink，断言写仍被受理且对象真的变更。

测试样本中的 token 与 CA 均为虚构标记值（`MARKER-air-token` / `MARKER-tiger-token` 与自签 CA），`httptest` 服务器使用自签证书；不连接任何真实集群。

### 测试文件清单

上表按「验收要求 → 代表测试」映射；完整覆盖按文件定位如下：

| 文件 | 测试数 | 覆盖内容 |
| --- | --- | --- |
| `internal/k8s/registry_test.go` | 22 | 集群注册、凭据隔离、fail-closed、集群列表过滤、Token 授权 |
| `internal/k8s/principal_test.go` | 13 | 权限阶梯、角色映射、Principal 规范化、匿名主体 |
| `internal/k8s/resource_read_test.go` | 14 | 10 类列表/详情路由隔离、排障链路、参数边界、读取审计 |
| `internal/k8s/workload_write_test.go` | 14 | 三类 workload 写、冲突、隔离、审计前后值、`restarted_at` 回读 |
| `internal/k8s/ingress_write_test.go` | 12 | 路由/TLS 替换、字段保留、校验、审计、`HTTP: nil` 规则不 panic（B2） |
| `internal/k8s/pod_logs_test.go` | 11 | 字节上限（读侧）、行数钳制、上次运行校验、容器解析（含 init 容器） |
| `internal/k8s/annotations_test.go` | 8 | 注解允许列表与敏感标记二次拦截 |
| `internal/k8s/events_test.go` | 3 | `Event.Series.Count` 不被覆写为 1（B4） |
| `internal/k8s/upstream_error_test.go` | 7 | 上游运行期错误分类为受控 sentinel，响应/日志/审计不泄露路径（B3） |
| `internal/k8s/cluster_manager_test.go` | 43 | 凭据留空保留与轮换原子性（失败不覆写）、auth_type 切换清理、创建/更新/删除/测试连接生命周期、admin 独占、审计脱敏、`insecure_skip_tls_verify` presence 语义与 `api_server` 可更新 |
| `internal/k8s/connection_test.go` | 25 | 三种认证方式构建、防 LFI/RCE 安全负向矩阵、集群 id slug 校验、`ProbeConnection`、`Registry` 热刷新与并发安全、0 集群空列表语义 |
| `internal/k8s/manual_recovery_test.go` | 3 | 镜像/副本/Ingress 的手动恢复闭环 |
| `internal/k8s/leak_test.go` | 3 | 错误/日志/审计/响应的凭据扫描 |
| `internal/k8s/acceptance_regression_test.go` | 11 | T6 跨切面回归（见上） |
| `internal/k8s/doc_traceability_test.go` | 4 | 文档可追踪性守卫：引用的测试必须存在、清单计数必须准确、清单必须覆盖全部测试文件、MCP 写工具参数与 Schema 一致（B6） |
| `internal/connectapi/kubernetes_service_test.go` | 17 | Connect 入口：集群列表、权限映射、审计、非 admin 独占 |
| `internal/connectapi/kubernetes_read_service_test.go` | 10 | Connect 只读入口、隔离、参数错误、凭据 |
| `internal/connectapi/kubernetes_write_service_test.go` | 6 | Connect 写入口：镜像/扩缩容/重启/Ingress、冲突 |
| `internal/connectapi/kubernetes_write_auth_test.go` | 4 | Connect 写权限与 `resource_version` 要求 |
| `internal/connectapi/kubernetes_audit_test.go` | 10 | Connect 单次调用恰好一行审计、`CodeAborted→409`、写方法动作映射、越权拒绝仍含目标元数据（B5） |
| `internal/connectapi/kubernetes_cluster_service_test.go` | 43 | 集群连接管理 Admin RPC：三种认证方式创建、列表/详情脱敏、留空保留、轮换失败不覆写、auth_type 切换、测试连接三态、context 解析、非 admin 全 RPC 拒绝与审计、TLS presence 与端点更新 |
| `internal/connectapi/data_service_kubernetes_isolation_test.go` | 5 | `ExportConfig` 零集群凭据、`ImportConfig` 拒绝 `kubernetes_clusters` 顶层键、导出审计与资源分类隔离 |
| `internal/connectapi/kubernetes_audit_r1_test.go` | 7 | 拒权审计记录真实操作者与权限、未知/禁用集群恰好 1 行、`UpdateIngress`/`GetPodLogs` 目标字段补齐、handler 标记判定（R1） |
| `internal/mcpserver/kubernetes_test.go` | 11 | MCP 集群列表、Token 默认 none、0 集群默认挂载与未接线缺失 |
| `internal/mcpserver/kubernetes_read_test.go` | 10 | MCP 只读工具：隔离、授权、审计、错误、0 集群挂载 |
| `internal/mcpserver/kubernetes_write_test.go` | 11 | MCP 写工具：冲突、权限、审计、响应、0 集群挂载 |
| `internal/mcpserver/kubernetes_e2e_scenarios_test.go` | 9 | 0 集群启动 → 动态创建三种认证集群 → 控制台/MCP 即时联动的端到端场景、轮换/启停/删除即时生效、动态双集群隔离、MCP Token 无管理能力、零凭据泄露 |
| `internal/connectapi/kubernetes_cross_entrypoint_test.go` | 5 | 跨入口安全：MCP Token 不是控制台会话、非 admin 角色无法触达集群管理、非法 kubeconfig 全矩阵拒绝、动态创建后导出零凭据、拒绝审计零凭据 |
| `internal/k8s/fixture_test.go` 等 | — | 双集群夹具（两个独立 `httptest` TLS Server、同名 namespace 与 10 类同名资源、假 API Server 执行 PUT 并校验 `resourceVersion`） |

以上共 341 个测试函数。清单本身由 `TestDocTestInventoryCountsAreAccurate` 与 `TestDocCoversEveryKubernetesTestFile` 守卫：新增测试文件若不登记进本表，或计数与文件不符，CI 会失败。

## 回滚

集群连接已不再来自 `config.yaml`。要停用某个集群，在控制台关闭它的启停开关（`Registry` 立即移除，请求 fail-closed，凭据保留）；要彻底停用整个能力，删除全部集群即可——此时 `ListClusters` 返回空列表，MCP 的 `k8s_*` 工具对任何集群都 fail-closed，其余功能不受影响。已写入的 `k8s_permission` / `allowed_clusters` 字段在没有匹配集群时不生效，保留不产生副作用。

## 相关

- [功能说明](./features.md)
- [ADR-0010：Kubernetes 集群连接改由 Web 控制台管理并存于 MongoDB](./adr/0010-kubernetes-clusters-console-mongodb.md) — 本功能的决策、凭据存储取舍与安全边界
- [ADR-0008：Kubernetes 集群凭据只在部署环境、按集群隔离](./adr/0008-kubernetes-credentials-deployment-only.md) — 已被 ADR-0010 替代；「按集群隔离、无隐式回退」要求仍然有效
- [ADR-0001：MongoDB 明文存储 Secret](./adr/0001-plaintext-secrets-in-mongodb.md) — 本功能沿用的凭据存储范式
- [ADR-0006：IP 轮换配置不在 MongoDB 中保存授权材料](./adr/0006-ip-rotation-no-authorization-in-mongodb.md) — 相反取舍的对照：授权材料与凭据的区别
