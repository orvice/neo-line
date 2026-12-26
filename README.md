# FishOps

FishOps 是一个基于 Go 和 Butterfly 应用框架构建的服务器监控服务，用于管理服务器监控配置，并持续检查服务器暴露的网络服务状态。

MongoDB 是监控业务配置和运行状态的主要数据源；Redis 用于登录后签发的 Bearer token 会话存储。

> 本仓库原名 `neo-line`（GitHub `orvice/neo-line`），现已统一更名为 **FishOps**（`orvice/FishOps`）。代码、镜像与文档使用新名称，但数据库名、RPC 路径、Prometheus 指标名等**外部契约保持旧标识不变**。升级与回滚清单见 [从 neo-line 升级](#从-neo-line-升级)。

## 主要能力

- Server / Monitor / Monitor Group 管理
- TCP 端口探测、HTTP/HTTPS URL 探测、TLS Port 握手和证书状态探测
- URL 和 TLS Port 探测支持 TLS 校验配置与自定义 SNI
- Monitor 与 Server 健康状态聚合：`Down > Critical > Warning > Unknown > Healthy`
- 公开状态页、管理后台、站点展示设置
- 可复用通知组（webhook / Telegram / Discord / Mastodon）与分组级告警策略引用
- ACME 证书托管与面向 Server 的证书分发
- 公网 IP 追踪（DDNS 观测）与公网 IP 轮换
- 多集群 Kubernetes 只读/受控写管理
- 可选 S3 / S3 兼容对象存储归档检查结果
- Connect gRPC-Web API 端点：`/api/grpc`
- MCP Streamable HTTP 端点：`/api/mcp`

## 项目结构

- `cmd/server/main.go`：后端入口
- `internal/`：HTTP API、探测器、调度器、存储、告警、归档、MCP server
- `front/`：React + Vite + Tailwind v4 + shadcn/ui 前端
- `proto/`：protobuf 定义
- `pkg/proto/`：Buf 生成代码
- `docs/`：中文项目文档

## 运行要求

- Go `1.27.4`
- MongoDB
- Redis
- Node.js + pnpm（前端开发需要，当前前端声明 `pnpm@10.15.1`）
- Buf（仅修改 protobuf 后重新生成时需要）

## 本地启动

准备 MongoDB 和 Redis，然后基于仓库根目录的 [`config.sample.yaml`](./config.sample.yaml) 创建本地配置文件：

```bash
cp config.sample.yaml config.yaml
```

最小可运行配置只需 MongoDB 和 Redis：

```yaml
store:
  mongo:
    primary:
      uri: "mongodb://localhost:27017"
  redis:
    session:
      addr: "localhost:6379"
      password: ""
      db: 0

mongo:
  client_key: "primary"
  database: "neo_line"

redis:
  session_client_key: "session"

log:
  level: "info"
  format: "text"
```

S3 归档（`store.s3` / `archive`）和 SSH 远程执行（`ssh`）为可选能力，示例见 [`config.sample.yaml`](./config.sample.yaml)，字段说明见下文「配置项」。

启动后端：

```bash
export BUTTERFLY_CONFIG_TYPE=file
export BUTTERFLY_CONFIG_FILE_PATH=$PWD/config.yaml
export ADMIN_EMAIL=admin@neo-line.local
export ADMIN_PASSWORD=change-me
go run ./cmd/server
```

验证：

```bash
curl http://localhost:8080/ping
```

启动前端：

```bash
cd front
pnpm install
VITE_API_TARGET=http://localhost:8080 pnpm dev
```

前端开发服务器默认运行在 `http://localhost:5173`。

## 配置项

服务启动配置通过 Butterfly 从 YAML 文件加载，完整示例见 [`config.sample.yaml`](./config.sample.yaml)。监控业务配置（server / monitor / 通知组等）存储在 MongoDB，不在此文件中。

### 配置文件（YAML）

| 配置组 | 必需 | 说明 |
| --- | --- | --- |
| `store.mongo.<key>` | 是 | Butterfly MongoDB store 配置（`uri` 等），框架按 key 初始化 client |
| `store.redis.<key>` | 是 | Butterfly Redis store 配置（`addr` / `password` / `db`） |
| `store.s3.<key>` | 否 | Butterfly S3 store 配置，启用检查结果归档时需要 |
| `mongo.client_key` / `mongo.database` | 是 | FishOps 使用的 Mongo client key（默认 `primary`）与数据库名（默认 `neo_line`） |
| `redis.session_client_key` | 是 | Bearer token 会话使用的 Redis client key（默认 `session`） |
| `archive.*` | 否 | 检查结果归档：`client_key`、`prefix`、`batch_size`、`flush_interval_seconds`；`client_key` 为空时不启用 |
| `ssh.*` | 否 | SSH 远程执行：`key_path`、`user`、`port`、`known_hosts_path`、`insecure_skip_host_key`；`key_path` 为空时不启用 SSH API 与 MCP SSH 工具 |
| `log.level` / `log.format` | 否 | 日志级别（`debug`/`info`/`warn`/`error`）与格式（`text`/`json`） |

S3 归档字段说明见 [功能说明](./docs/features.md)，SSH 字段说明见 [监控配置文档](./docs/monitoring-configuration.md)。

### 环境变量

| 变量 | 说明 |
| --- | --- |
| `BUTTERFLY_CONFIG_TYPE` | 配置来源；本地通常设为 `file` |
| `BUTTERFLY_CONFIG_FILE_PATH` | `BUTTERFLY_CONFIG_TYPE=file` 时的 YAML 配置文件路径 |
| `ADMIN_EMAIL` | 管理员账号邮箱，默认 `admin@neo-line.local` |
| `ADMIN_PASSWORD` | 管理员密码；设置后启动时会创建或轮换管理员密码 |
| `MCP_AUTH_TOKEN` | `/api/mcp` 静态鉴权 token；为空且 MongoDB 中没有持久化 MCP token 时，MCP 端点开放访问 |
| `FISHOPS_CLOUDSIGMA_<REF>_EMAIL` / `_PASSWORD` | CloudSigma 只读预检的命名凭据（`<REF>` 为引用大写、`-` 换 `_`）；仍接受旧的 `NEOLINE_CLOUDSIGMA_` 前缀 |
| `FISHOPS_IP_ROTATION_CREDENTIAL_<REF>_TOKEN` | 公网 IP 轮换供应商凭据；仍接受旧的 `NEOLINE_IP_ROTATION_CREDENTIAL_` 前缀 |
| `FISHOPS_TEST_MONGO_URI` | 集成测试使用的 MongoDB URI；仍接受旧的 `NEOLINE_TEST_MONGO_URI`，未设置时相关测试跳过 |

凭据类变量优先读取 `FISHOPS_` 前缀；旧的 `NEOLINE_` 前缀仅在新变量缺失时作为回退，因此两套写法同时存在时不会静默取错值。

更多配置项和监控字段见 [监控配置文档](./docs/monitoring-configuration.md)。

## 常用命令

```bash
go fmt ./...
go test ./...
go build ./...
```

```bash
cd front
pnpm build
```

```bash
make proto-lint
make proto
```

## Docker

```bash
docker build -t fishops .
docker build -t fishops-front ./front
```

前端镜像通过 Nginx 提供静态资源，并把 `/api`、`/ping` 反向代理到后端。Connect gRPC-Web API 挂载在 `/api/grpc`，MCP 挂载在 `/api/mcp`。运行时可用 `BACKEND_URL` 覆盖默认后端地址（默认 `http://fishops:8080`）。

预构建镜像由 [`.github/workflows/docker-publish.yml`](./.github/workflows/docker-publish.yml) 发布到 GHCR：

| 镜像 | 说明 |
| --- | --- |
| `ghcr.io/<owner>/fishops` | 后端（当前名称） |
| `ghcr.io/<owner>/fishops-front` | 前端（当前名称） |
| `ghcr.io/<owner>/neo-line` | 后端过渡别名，内容与 `fishops` 相同 |
| `ghcr.io/<owner>/neo-line-front` | 前端过渡别名，内容与 `fishops-front` 相同 |

过渡别名用于让尚未更新镜像引用的部署继续拉到最新版本。所有消费者切到新名称后，删除 `docker-publish.yml` 中带注释的第二个 `images` 条目即可停止发布旧名。

## 从 neo-line 升级

仓库改名本身不需要数据库迁移。以下清单区分「必须调整」与「无需调整」。

### 无需调整（外部契约保持不变）

这些标识是线上契约，重命名**有意保留**旧值：

| 标识 | 保留值 | 原因 |
| --- | --- | --- |
| MongoDB 数据库名 | `neo_line` | 改名会丢失既有配置与历史；`mongo.database` 默认值不变 |
| MongoDB 集合名 | `servers`、`monitors`、`audit_logs` 等 | 同上 |
| Connect RPC 路径 | `/neoline.v1.*Service/*` | 前端、Server 端证书分发客户端与 MCP 客户端都按路径调用，改名即破坏协议 |
| protobuf 包名 | `neoline.v1` | 与 RPC 路径同源，且是生成代码与 `buf breaking` 的基线 |
| Prometheus 指标名 | `neoline_*`（如 `neoline_probe_total`） | 现有 Dashboard、告警规则与 recording rules 依赖这些名字 |
| 证书访问 token 前缀 | `nlct_` | 已签发的 token 与 Server 侧校验逻辑依赖该前缀 |
| Grafana webhook 派生 Bearer 种子 | `neo-line/grafana-webhook/bearer` | 参与 HMAC 派生；改变会让现有部署的派生 Bearer 立即失效 |
| 告警名匹配 | `NeoLineMonitorDown` 等 | 来自 Grafana 告警规则，属于外部输入而非本服务命名 |
| Redis 键前缀 | `neo-line:cache:`、`neo-line:session:`、`neo-line:cert-dist:`、`neo-line:ssh-job:`、`neo-line:grafana-webhook:*` | 改为新前缀会立刻丢弃现有登录会话、缓存与限流计数，且滚动升级期间新旧副本会各写一套 |
| 默认管理员邮箱 | `admin@neo-line.local` | 现有部署的 `users` 文档按该邮箱存在；改名会导致启动时新建第二个管理员 |
| 浏览器 localStorage 键 | `neo-line.token`、`neo-line-theme`、`neo-line-sidebar-collapsed` | 改名会让已登录用户被登出、丢失主题与侧边栏偏好 |
| 前端内部命名 | `neoline.v1` 生成代码、`nlct_` 展示 | 由 proto 与 token 前缀决定 |

### 必须调整（仓库外部署）

| 位置 | 旧值 | 新值 |
| --- | --- | --- |
| 镜像引用 | `ghcr.io/orvice/neo-line` | `ghcr.io/orvice/fishops`（旧名仍发布过渡别名，可暂不切换） |
| 镜像引用（前端） | `ghcr.io/orvice/neo-line-front` | `ghcr.io/orvice/fishops-front` |
| Docker Compose 服务名 | `neo-line` | `fishops`（前端镜像默认 `BACKEND_URL` 已指向 `http://fishops:8080`；沿用旧服务名时显式设置 `BACKEND_URL`） |
| 容器内可执行文件 | `/app/neo-line` | `/app/fishops` |
| 仓库地址 | `github.com/orvice/neo-line` | `github.com/orvice/FishOps`（GitHub 已配置改名重定向，旧 URL 仍可用） |
| Go module | `github.com/orvice/neo-line` | `github.com/orvice/FishOps`（仅影响从本仓库导入代码的下游项目） |
| 凭据环境变量（可选） | `NEOLINE_CLOUDSIGMA_*`、`NEOLINE_IP_ROTATION_CREDENTIAL_*` | `FISHOPS_CLOUDSIGMA_*`、`FISHOPS_IP_ROTATION_CREDENTIAL_*`；旧名仍作为回退生效，可分批迁移 |
| 集成测试环境变量（可选） | `NEOLINE_TEST_MONGO_URI` | `FISHOPS_TEST_MONGO_URI`；旧名仍作为回退生效 |

Linux 上路径大小写敏感：容器内路径已统一为小写 `fishops`，镜像名亦为小写（Docker 镜像名不允许大写）。产品展示名仍为 `FishOps`。

### 升级步骤

1. 先升级镜像引用（或继续使用过渡别名），确认新副本健康：`curl http://<host>:8080/ping` 与 `/metrics` 中 `neoline_*` 指标仍在。
2. 滚动重启。新旧副本共用同一数据库、Redis 前缀与 RPC 路径，可安全并存。
3. 观察一个告警周期，确认 webhook 通知与证书分发正常。
4. 可选：把凭据环境变量迁移到 `FISHOPS_` 前缀，迁移后重启；两套前缀同时存在时以新前缀为准。

### 回滚

1. 把镜像引用改回 `ghcr.io/orvice/neo-line`（或旧 tag）。
2. 重启。**不需要回滚数据库或 Redis**：本次改动没有写入任何新结构的持久化数据，旧版本可直接读取当前数据库。
3. 若已迁移环境变量，新前缀变量对旧版本无效，需同时保留 `NEOLINE_` 前缀的副本，或把变量名改回。

## 文档

- [文档首页](./docs/README.md)
- [从 neo-line 升级](./docs/rename-to-fishops.md)
- [功能说明](./docs/features.md)
- [监控配置](./docs/monitoring-configuration.md)
