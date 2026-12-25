# ADR-0010：Kubernetes 集群连接改由 Web 控制台管理并存于 MongoDB

## 状态

已接受（2026-12）。**替代** [ADR-0008](./0008-kubernetes-credentials-deployment-only.md)：0008 的「凭据只在部署环境、按集群隔离」原则在隔离性上仍然成立，但「连接配置只存在于 `config.yaml`、不做 CRUD」这一载体决策已被本 ADR 取代。

## 背景

[ADR-0008](./0008-kubernetes-credentials-deployment-only.md) 把集群连接放在 `config.yaml` 的 `kubernetes.clusters` 段：每集群一个 `kubeconfig_path` 或 `api_server` + 环境变量名，启动时一次性构建不可变 `Registry`。这在首版（单集群、少量集群、运维与开发同人）是正确取舍：凭据不进入数据库，备份泄露不等于集群失控，且「哪个集群用哪份凭据」在部署清单里显式可见。

上线后暴露出四个问题，且都不是「运维不够熟练」能解决的：

1. **新增或切换集群必须改文件 + 重启**。`Registry` 在启动时构建且不可变，任何一次集群变更都是一次服务重启，期间所有集群的浏览与修改能力同时中断。
2. **凭据必须落到宿主机**。`kubeconfig_path` 要求把凭据挂进容器或写在宿主机上，`*_env` 要求把凭据写进部署环境变量。两者都把集群管理员级凭据扩散到了部署系统（编排配置、CI 变量、镜像构建上下文），而这正是 0008 想收敛的暴露面。
3. **验证成本高**。填错一个 context 或漏挂一个文件，表现为「服务起来了但那个集群不可用」，而唯一的修复路径是改文件重启，无法在界面里先试后存。
4. **首个集群的门槛**。0 集群时整个能力被判定为「未配置」而不挂载，管理员无法从界面添加第一个集群 —— 必须先有配置文件才能用界面，顺序是反的。

同时，[ADR-0001](./0001-plaintext-secrets-in-mongodb.md) 已经为证书私钥、ACME account key、EAB 与 Cloudflare Token 建立了「明文存 MongoDB + 读接口永不回显 + 归档与导出不含 Secret」的完整范式，并在生产中运行。Kubernetes 凭据的敏感级别与之相同，沿用同一范式不引入新的信任假设。

## 决策

### 1. 取消 `config.yaml` 静态配置，改为 MongoDB 持久化

- 删除 `internal/k8s/config.go`（`KubernetesConfig` / `ClusterConfig` / `kubeconfig_path` / `kubeconfig_env` / `ca_cert_path` / `ca_cert_env` / `bearer_token_env`）、`cmd/server/main.go` 中的 `k8s.Load` 调用，以及 `config.sample.yaml` 的 `kubernetes` 段。**不保留兼容路径**：同时支持两种来源会让「这个集群到底从哪来」变成需要推断的问题。
- 新增 collection `kubernetes_clusters`，一条文档一个集群：

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `id` | string | 不可变 slug，唯一索引 `uniq_id`；URL 段与 MCP `allowed_clusters` 的取值 |
| `name` | string | 展示名，可改 |
| `auth_type` | string | `kubeconfig` / `api_server_token` / `api_server_client_cert`，三者互斥 |
| `enabled` | bool | 停用后保留凭据但不构建客户端 |
| `server_host` | string | 脱敏 `scheme://host`，落库而非读取时派生，使列表响应无需触碰凭据 |
| `kubeconfig_context` | string | 仅 `kubeconfig` 类型；空 = 文档 `current-context` |
| `insecure_skip_tls_verify` | bool | 仅 `api_server_*` 类型；与 `ca_cert` 互斥 |
| `last_verified_at` | time | 最近一次探测成功时间；nil = 从未验证 |
| `created_at` / `updated_at` | time | 索引 `created_at_desc` 供列表分页 |
| `kubeconfig` / `ca_cert` / `bearer_token` / `client_cert` / `client_key` | string | 凭据，全部 `json:"-"` |

- 索引：`id` 唯一（`uniq_id`）+ `created_at` 降序（`created_at_desc`）。唯一索引是「一个 id 一个集群」的**存储层**保证：没有它，两个并发创建都能通过应用层检查，留下两份凭据争用同一个路由键。

### 2. 凭据存储取舍：沿用 ADR-0001，不引入 KMS / Vault / 字段级加密

- 凭据以**明文字段**存入 `kubernetes_clusters`，与 [ADR-0001](./0001-plaintext-secrets-in-mongodb.md) 对证书私钥与 DNS Token 的处理一致。
- 凭据字段全部标记 `json:"-"`：唯一能让凭据离开进程的路径是显式读取该字段的代码，而不是结构体 dump、JSON 编码或由该值拼出的日志行。
- 读接口**只返回布尔派生值**：`credential_configured` 与 `ca_configured`。集群详情、列表、状态响应中不存在任何可承载 kubeconfig、token 或 client key 的字段 —— 这是类型层的保证，不是「记得脱敏」的约定。
- **MongoDB 与备份视为高敏感存储**：与 0001 相同的运维假设。数据库读取权限即集群控制权限，因此数据库与备份的访问路径必须与对象存储归档区分权限。
- **S3 archiver 仍只归档 `monitor_results`**，绝不接收集群凭据。
- **`DataService` 配置导出/导入明确不含集群连接**：`configio.Export` 不读取 `kubernetes_clusters`，导入端对含 `kubernetes_clusters` / `kubernetes` 顶层键的文档按 `DisallowUnknownFields` 拒绝（静默忽略会让操作者以为集群跟着配置迁移了）。
- **不引入 envelope encryption**：若未来引入，需迁移现有字段并更新读取路径，届时另开 ADR。

### 3. 运行期热刷新 `Registry`

- `Registry` 改为 `sync.RWMutex` 保护，新增 `NewRegistry` / `LoadRecords` / `Upsert` / `Remove` / `Status`。
- 创建、更新、凭据轮换、启停、删除后立即 `Upsert` / `Remove`，**无需重启**。进行中的请求用旧连接完成，下一个请求即见新配置 —— 这是有意的：一个已授权的请求不该因为中途的凭据轮换而失败。
- 每集群仍独立 `rest.Config` 与 `Clientset`，**不回退**宿主机 `~/.kube/config` 或 `KUBECONFIG`。0008 的隔离性要求原样保留。
- 0 集群是**正常初始状态**而非「能力未配置」：`ListClusters` 返回空列表（不是 `FailedPrecondition`），MCP 的九个 `k8s_*` 工具默认挂载，管理员可从界面添加第一个集群。仅在 Kubernetes 能力**完全未接线**（服务为 nil）时才返回 `PreconditionFailed` 且不注册工具。

### 4. 三种互斥连接方式

每个集群必须且只能选择一种。跨类型混填字段返回 `ErrAuthTypeConflict` 而非「忽略多余字段」：携带两种身份的提交会让服务端猜测该出示哪一个。

1. **Kubeconfig**：上传或粘贴完整文档；可选 `kubeconfig_context`，指定不存在的 context **fail-closed**，不回退 `current-context`。
2. **API Server + Bearer Token**：`api_server` + 可选 CA + `bearer_token`。
3. **API Server + Client Cert（mTLS）**：`api_server` + 可选 CA + `client_cert` + `client_key`，用 `tls.X509KeyPair` 校验配对。

### 5. 安全边界（强制，均为结构性保证）

- **禁止服务端本地文件路径与环境变量名**：API、UI 与 proto 中不存在 `kubeconfig_path`、`ca_cert_path`、`*_env` 之类的字段。提交路径 = 让服务端读取提交者指定的文件（LFI）；提交环境变量名 = 让提交者导出从未打算给它看的 Secret。
- **禁止 `exec` / `auth-provider` / `tokenFile` / 本地证书路径**：安全扫描覆盖**整个** `clientcmdapi.Config`（所有 clusters 与 authInfos，不只选中 context），拒绝非空 `certificate-authority`、`tokenFile`、`client-certificate`、`client-key`、非 nil `Exec` / `AuthProvider`、`proxy-url`、impersonation 与 extensions。仅接受内联材料（`*-data`、`token`、内联证书对）。错误文本不回显被拒的路径或命令。
- **`api_server` 与 kubeconfig `server` 只接受 http/https**，禁止 userinfo / query / fragment；文档大小上限 1 MiB（解析前拒绝）。
- **凭据只写不回显**：见第 2 节。编辑时凭据字段留空 = 保留原凭据；填写 = 轮换，**校验失败不覆写旧凭据**（MongoDB 与内存 `Clientset` 均不动）。
- **`insecure_skip_tls_verify` 具备 presence 语义**（proto3 `optional bool`）：未传 = 保持已存值且不触发探测；显式传与已存值不同的值 = 一次 TLS 变更，校验与 `ca_cert` 互斥并执行在线探测。这保证「失联集群仅改名/启停」不会被迫探测，也不会静默篡改 TLS 设置。
- **`api_server` 可更新但需探测**：编辑时提交与已存 `server_host` 不同的非空地址 = 一次连接变更，严格校验 URL 形状并执行在线探测，失败不覆写旧 `server_host` 与内存 `Clientset`。
- **集群连接管理严格限 `admin`**：`KubernetesClusterService` 是独立于 `KubernetesService` 的 proto 服务，因此 `requiresAdmin` 拦截器能**结构性**地拒绝 `k8s_operator` / `k8s_viewer`，而不必在每个 handler 里重复判断。领域层 `Principal.AuthorizeManagement()` 再判一次（`Source==mcp` 一律拒绝、非 `admin` 一律拒绝），使第二个入口无法遗漏。
- **MCP 不暴露任何集群连接/凭据管理工具**：九个 `k8s_*` 工具全是资源读写；MCP Token 无法调用 `KubernetesClusterService`（它根本不是控制台会话）。
- **错误 / 日志 / 审计只记录固定 sentinel 与脱敏元数据**：client-go 的原始错误嵌入 host、路径乃至响应体，因此被就地丢弃，只保留 sentinel。审计行 `resource_type=kubernetes_cluster`，元数据仅 `auth_type`、`enabled`、`credential_rotated`、脱敏 `server_host` 与操作名，每次管理调用**恰好一行**。
- **删除集群不静默改写 MCP Token**：`Registry` 立即移除后，原 Token 的 `allowed_clusters` 中该项自动 fail-closed。静默编辑另一对象的授权会隐藏这次变更。

## 后果

- **集群变更不再需要重启**，且凭据不再需要落到宿主机或部署环境变量 —— 0008 的主要暴露面（部署清单、CI 变量、镜像构建上下文）被消除。
- **代价：数据库成为集群凭据的权威存储**。MongoDB 与备份的读取权限等价于集群控制权限，这是与 ADR-0001 相同的、已被接受的取舍。部署方必须按此假设保护数据库访问路径。
- **代价：失去「部署清单里显式可见」的性质**。0008 的一大优点是「哪个集群用哪份凭据」写在版本化的部署配置里。改为数据库后，集群清单只能从界面或数据库查询，不再随代码评审流转。补偿手段是审计日志（每次增删改轮换都留痕）与「凭据只写不回显」；如果未来需要「基础设施即代码」式的集群清单，应另开 ADR 讨论声明式同步，而不是退回文件配置。
- **`Registry` 的并发安全成为必须**：热刷新意味着读路径与写路径并发访问同一 map。`RWMutex` + 「已构建的 `*Cluster` 字段不可变」共同保证：一次请求要么看到旧连接、要么看到新连接，不会看到半个。
- **启动装载需容错**：单条损坏记录只让该集群不可用（记入 `failures` 并在 `Status` 中报告 sentinel），不阻断启动。否则一个坏文档会让管理员无法打开那个能修好它的界面。
- **既有测试夹具必须迁移**：`internal/k8s`、`internal/connectapi`、`internal/mcpserver` 中依赖临时 kubeconfig 文件的夹具改为内联记录，业务断言不变。
- **本 ADR 之后，任何新增的集群凭据形态都必须遵守第 5 节**：尤其「不引入服务端路径/环境变量名」与「读接口只有布尔派生值」。新增一个可回显凭据的字段会一次性作废整条边界。

## 参考

- [Kubernetes 多集群管理 — 运维与验收](../kubernetes-multi-cluster.md)
- [ADR-0001：MongoDB 明文存储证书与 DNS Secret](./0001-plaintext-secrets-in-mongodb.md) — 本 ADR 沿用的凭据存储范式
- [ADR-0006：IP 轮换配置不在 MongoDB 中保存授权材料](./0006-ip-rotation-no-authorization-in-mongodb.md) — 相反取舍的对照：授权材料与凭据的区别
- [ADR-0008：Kubernetes 集群凭据只在部署环境、按集群隔离](./0008-kubernetes-credentials-deployment-only.md) — 被本 ADR 替代；其「按集群隔离、无隐式回退」要求仍然有效
