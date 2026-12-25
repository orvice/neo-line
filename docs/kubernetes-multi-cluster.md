# Kubernetes 多集群管理

本页描述 Kubernetes 多集群管理：部署侧的多集群配置与凭据隔离、控制台与 MCP 共享的权限模型、集群列表入口、结构化审计基础、资源只读查询与排障、临时修改与手动恢复，以及管理控制台的只读视图。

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
- Deployment/StatefulSet/DaemonSet 的改镜像、扩缩容（DaemonSet 除外）与滚动重启；现有 Ingress 的路由与 TLS 引用替换；`resource_version` 乐观并发校验、提交后回读与手动恢复闭环（T3）。
- 管理控制台 `/kubernetes` 只读集群浏览器：集群切换防串上下文、10 类资源列表与详情、Workload→Pod 下钻、关联 Events、Pod 容器当前/上一次日志查看器（T4）。

本页同时覆盖 T2 的资源只读查询、关联 Events 与 Pod 容器日志（见「资源只读查询」一节）。

本页还覆盖 T3 的临时修改能力、乐观并发校验、提交后状态回读与手动恢复闭环（见「临时修改」一节）。

本页还覆盖 T4 的管理控制台只读视图、集群切换隔离与日志查看器（见「管理控制台只读视图」一节）。

仍未实现（后续阶段）：

- 管理控制台的写操作表单、diff 确认弹窗、回读/rollout 展示与审计恢复视图（T5）。
- 跨集群端到端回归、中文接入文档与操作者验收指南（T6）。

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

## 管理控制台只读视图（T4）

登录后在顶栏「集群」进入 `/kubernetes`。该页面只读：它消费 T1–T3 的 Connect API，不包含任何写表单、确认弹窗或审计视图（属 T5）。

### 路由

目标全部放在 URL 里，刷新或分享链接会重新打开同一视图：

| URL | 视图 |
| --- | --- |
| `/kubernetes` | 重定向到第一个可用集群 |
| `/kubernetes/:clusterId` | 重定向到该集群的默认资源类型（`Deployment`） |
| `/kubernetes/:clusterId/:kind` | 资源列表；命名空间级类型自动补 `?namespace=` |
| `/kubernetes/:clusterId/:kind/:name?namespace=` | 资源详情 |

四条路由均由 `RequireAuth` 保护：未登录访问会跳转登录页并记住原路径。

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
- `FailedPrecondition`（412）：提示后端未配置集群。
- 集群列表为空：提示后端 `kubernetes.clusters` 未配置或白名单为空。
- 集群没有 namespace：提示命名空间级资源必须指定 namespace。
- 资源列表为空：区分「该集群/namespace 确实没有该类资源」与「搜索无匹配」。

### 范围边界

- 不包含写操作（改镜像、扩缩容、滚动重启、Ingress 路由编辑）、diff 确认弹窗与审计恢复视图——属 T5。
- 不读取 Secret / ConfigMap：前端只调用后端封闭集合内的四个读取 RPC，没有读取配置材料的路径。
- 未引入新的前端依赖：只使用现有的 React 19、TanStack Query、Radix/shadcn 原语与 lucide-react。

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
- **滚动重启**：写入 `spec.template.metadata.annotations["kubectl.kubernetes.io/restartedAt"]`，与 `kubectl rollout restart` 同一机制，因此 GitOps 控制器看到的是普通 spec 变更。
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

T3 的写测试使用同一个双集群夹具，但夹具的假 API Server 会**真的执行 PUT 并校验 `resourceVersion` 前置条件**（与真实 API Server 一致，含 protobuf 编解码），因此冲突用例走的是真实路径而不只是本模块自己的版本比对。覆盖：

- 四类写操作 × 两套入口；`air` 写入不影响 `tiger`（同版本、同镜像、且 tiger **零写入**）。
- 两条冲突路径：调用方版本过期（本地比对）与 API Server 返回 `409`（模拟竞态）。两者都返回 `ConflictError` 并附当前版本，且远端对象保持不变。
- 缺 `resource_version`、未知容器、非法副本数、DaemonSet 扩缩容、非法 Ingress 路由（无规则 / 无 path / 非法 pathType / 无后端 / 同时给端口号与名 / 非法 host / TLS 无 secretName）全部在触达集群前拒绝。
- Ingress 字段保留：`ingressClassName`、`labels` 在路由替换后仍在（并断言集群侧存储值，而不只是响应）。
- 手动恢复闭环：从审计行解析 `before`、按原值重新提交、回读确认，Workload 镜像、副本数与 Ingress 路由各验证一次。

测试样本中的 token 与 CA 均为虚构标记值，`httptest` 服务器使用自签证书；不连接任何真实集群。

## 回滚

从 `config.yaml` 移除 `kubernetes` 段即可：`KubernetesService` 返回 `FailedPrecondition`，MCP 不再注册 `k8s_*` 工具，其余功能不受影响。已写入的 `k8s_permission` / `allowed_clusters` 字段在功能关闭期间不生效，保留不产生副作用。

## 相关

- [功能说明](./features.md)
- [ADR-0006：IP 轮换配置不在 MongoDB 中保存授权材料](./adr/0006-ip-rotation-no-authorization-in-mongodb.md) — 本功能沿用同一「凭据只在部署环境」的原则
