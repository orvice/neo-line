# Kubernetes 多集群管理 — 基础能力（T1）

本页描述 Kubernetes 多集群管理首版底座：部署侧的多集群配置与凭据隔离、控制台与 MCP 共享的权限模型、集群列表入口，以及结构化审计基础。资源读取、临时修改与控制台界面分别在后续阶段交付。

## 范围

本阶段已实现：

- `config.yaml` 的 `kubernetes.clusters` 静态配置，每集群独立凭据。
- 每集群独立的 Kubernetes `Clientset`，凭据不跨集群复用，不回退宿主机 `~/.kube/config`。
- 控制台与 MCP 共享的 `Principal` / `Authorizer`（`k8s:read` / `k8s:write` + 集群白名单）。
- `McpToken` 扩展 `k8s_permission`（`none` / `read` / `write`）与 `allowed_clusters`。
- Connect API `KubernetesService.ListClusters`。
- MCP 工具 `k8s_list_clusters`。
- K8s 领域操作的统一审计元数据。

本阶段未实现（后续阶段）：

- 10 类资源的列表/详情、关联 Events、Pod 当前/上次容器日志（T2）。
- Workload 与现有 Ingress 的临时修改、`resource_version` 并发校验、回读与 rollout（T3）。
- 管理控制台 Kubernetes 页面（T4 / T5）。

## 部署配置

集群连接属于基础设施配置，只存在于运行时配置文件，不写入 MongoDB。

```yaml
kubernetes:
  clusters:
    - id: "air"
      name: "Air"
      enabled: true
      kubeconfig_path: "/etc/neo-line/kubeconfig/air"
      kubeconfig_context: "air-admin"
    - id: "tiger"
      name: "Tiger"
      kubeconfig_path: "/etc/neo-line/kubeconfig/tiger"
    - id: "edge"
      kubeconfig_env: "NEOLINE_KUBERNETES_EDGE_KUBECONFIG"
    - id: "parts"
      api_server: "https://parts.example.test:6443"
      ca_cert_env: "NEOLINE_KUBERNETES_PARTS_CA"
      bearer_token_env: "NEOLINE_KUBERNETES_PARTS_TOKEN"
```

### 字段

| 字段 | 说明 |
| --- | --- |
| `id` | 必填，请求中显式指定的集群目标，全配置内唯一 |
| `name` | 展示名，省略时使用 `id` |
| `enabled` | 省略即启用；`false` 时该集群不加载凭据 |
| `kubeconfig_path` | 该集群专属的 kubeconfig 文件路径 |
| `kubeconfig_context` | 可选，指定 kubeconfig 内的 context；省略时用 `current-context` |
| `kubeconfig_env` | 环境变量名，其值为该集群的完整 kubeconfig 文档 |
| `api_server` | API Server 地址（不允许含 userinfo） |
| `ca_cert_path` | 集群 CA 的本地 PEM 文件 |
| `ca_cert_data` | base64 编码的 PEM CA |
| `ca_cert_env` | 环境变量名，其值为 base64 编码的 PEM CA |
| `bearer_token_env` | 环境变量名，其值为 bearer token |

### 互斥来源

`kubeconfig_path`、`kubeconfig_env`、`api_server` 三者**必须且只能**声明一个。同时声明多个视为配置错误，服务启动即失败：猜测优先级会让请求静默发往操作者未预期的集群。

`api_server` 来源还必须配置 `bearer_token_env`；`ca_cert_*` 三者按 `ca_cert_data` → `ca_cert_env` → `ca_cert_path` 的顺序取第一个非空值。

### 启动期失败与运行期失败

- **启动即失败**：缺少 `id`、`id` 重复、未声明任何来源、同时声明多个来源。
- **仅该集群不可用**：kubeconfig 文件缺失或非法、指定的 context 不存在、环境变量未设置、凭据缺失。服务照常启动，该集群的请求 fail-closed，且不会出现在集群列表中。

### 凭据隔离约束

- 每集群构建独立 REST config 与 `Clientset`；不存在共享或复用的凭据。
- 不读取 `KUBECONFIG` 环境变量，也不读取 `~/.kube/config`。缺少凭据时直接失败，不回退。
- `kubeconfig_context` 指定的 context 不存在时报错，不会改用 `current-context` 或其他 context。
- 凭据、kubeconfig 内容、`kubeconfig_path` 与宿主机路径**不得**出现在响应、错误、结构化日志、审计记录或测试样本中。错误只用固定 sentinel（见 `internal/k8s/errors.go`），client-go 原始错误（含路径）被就地丢弃。
- 集群摘要只暴露 `id`、展示名与 `server_host`；`server_host` 是去掉 userinfo、path、query、fragment 后的 `scheme://host`。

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

调用者没有任何 Kubernetes 权限时返回 `PermissionDenied`，而不是空列表，以便区分「未授权」与「没有配置集群」。未配置任何集群时返回 `FailedPrecondition`。

### MCP

工具 `k8s_list_clusters` 返回与 Connect API 相同的脱敏摘要。仅在存在已配置集群时注册；未配置 Kubernetes 的部署不注册该工具，避免把「能力缺失」误认为「权限不足」。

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

`resource_type` 固定为 `kubernetes_cluster`，`resource_id` 为集群 id。被拒绝的调用同样记录：谁能看到哪些集群、谁尝试了被拒的操作，正是运维需要的证据。

审计写入失败只记日志，不影响已完成的用户操作。

MCP 的 Kubernetes 工具**只**由领域服务写审计，不再叠加通用 MCP 审计包装，避免一次调用产生两行互相矛盾的记录（一行有集群与资源，一行只有工具名）。

## 测试

```bash
go test ./internal/k8s/... ./internal/store/... ./internal/connectapi/... ./internal/mcpserver/...
```

`internal/k8s` 的隔离测试覆盖：

- 两集群各自独立 kubeconfig 与独立 `httptest.Server`，验证各自只收到自己的凭据。
- 同一 kubeconfig 文档内按 `kubeconfig_context` 选中不同 context，路由到不同 API Server 与凭据。
- `kubeconfig_path` 缺失、`kubeconfig_context` 不存在、无 `current-context`、无凭据、文档非法、集群被禁用、环境变量未设置时 fail-closed。
- 缺失配置时**不**回退宿主机 `~/.kube/config`（测试会在 HOME 放一份有效 kubeconfig，并断言其从未被访问）。
- 环境变量来源（`kubeconfig_env` 与 `api_server` + `ca_cert_*` + `bearer_token_env`）同样隔离。
- 凭据防泄露：对错误串、结构化日志、审计行、集群列表做整体子串扫描。

测试样本中的 token 与 CA 均为虚构标记值，`httptest` 服务器使用自签证书；不连接任何真实集群。

## 回滚

从 `config.yaml` 移除 `kubernetes` 段即可：`KubernetesService` 返回 `FailedPrecondition`，MCP 不再注册 `k8s_*` 工具，其余功能不受影响。已写入的 `k8s_permission` / `allowed_clusters` 字段在功能关闭期间不生效，保留不产生副作用。

## 相关

- [功能说明](./features.md)
- [ADR-0006：IP 轮换配置不在 MongoDB 中保存授权材料](./adr/0006-ip-rotation-no-authorization-in-mongodb.md) — 本功能沿用同一「凭据只在部署环境」的原则
