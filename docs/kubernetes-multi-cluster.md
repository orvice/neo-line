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
- 10 类资源的列表与详情、Workload→Pod 关联、关联 Events、Pod 当前/上次容器日志（T2）。

本页同时覆盖 T2 的资源只读查询、关联 Events 与 Pod 容器日志（见「资源只读查询」一节）。

仍未实现（后续阶段）：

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

T2 的双模拟集群夹具（`internal/k8s/fixture_test.go`）在 `air` 与 `tiger` 中构造**同名** `prod` namespace 与 10 类**同名**资源，内容按集群名标记，因此任何串集群都会在数据里显形而不只是请求日志里。它覆盖：

- 10 类资源 × 2 集群的列表与详情路由隔离（每类都断言未选中的集群**零请求**）。
- Workload → Pod → Events → 当前日志 → 上一次日志的完整排障链路。
- 注解过滤双向用例：允许列表内的运维注解保留，配置材料类 key（含允许前缀下的 `token` / `secret` / `last-applied-configuration`）丢弃。
- 日志字节上限在**读取时**生效（用一个记录消费字节数的 reader 证明，而非只断言返回长度）。
- 参数边界（缺 `cluster_id` / 缺 `namespace` / 集群级带 `namespace` / 未知类型 / 未知集群）均不触达集群。

测试样本中的 token 与 CA 均为虚构标记值，`httptest` 服务器使用自签证书；不连接任何真实集群。

## 回滚

从 `config.yaml` 移除 `kubernetes` 段即可：`KubernetesService` 返回 `FailedPrecondition`，MCP 不再注册 `k8s_*` 工具，其余功能不受影响。已写入的 `k8s_permission` / `allowed_clusters` 字段在功能关闭期间不生效，保留不产生副作用。

## 相关

- [功能说明](./features.md)
- [ADR-0006：IP 轮换配置不在 MongoDB 中保存授权材料](./adr/0006-ip-rotation-no-authorization-in-mongodb.md) — 本功能沿用同一「凭据只在部署环境」的原则
