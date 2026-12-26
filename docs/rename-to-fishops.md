# 从 neo-line 升级到 FishOps

仓库与产品已从 `neo-line` 更名为 **FishOps**（GitHub `orvice/neo-line` → `orvice/FishOps`）。本文说明升级、回滚，以及仓库外部署需要调整的清单。

**核心结论：本次更名不需要任何数据迁移。** 数据库、Redis、RPC 路径、Prometheus 指标名等外部契约全部保持不变，因此新旧版本可以在滚动升级期间并存，也可以直接回滚。

## 命名边界

### 已更名

| 对象 | 旧 | 新 |
| --- | --- | --- |
| 产品与仓库名 | neo-line | FishOps |
| Go module | `github.com/orvice/neo-line` | `github.com/orvice/FishOps` |
| 容器内可执行文件 | `/app/neo-line` | `/app/fishops` |
| 后端镜像 | `ghcr.io/orvice/neo-line` | `ghcr.io/orvice/fishops` |
| 前端镜像 | `ghcr.io/orvice/neo-line-front` | `ghcr.io/orvice/fishops-front` |
| 前端 `package.json` name | `neo-line-front` | `fishops-front` |
| 前端默认后端地址 | `http://neo-line:8080` | `http://fishops:8080` |
| 站点默认名称（展示） | `neo-line` | `FishOps` |
| 通知正文前缀 | `[neo-line]` / `[neo-line 证书]` | `[FishOps]` / `[FishOps 证书]` |
| 凭据环境变量（首选） | `NEOLINE_CLOUDSIGMA_*`、`NEOLINE_IP_ROTATION_CREDENTIAL_*` | `FISHOPS_CLOUDSIGMA_*`、`FISHOPS_IP_ROTATION_CREDENTIAL_*` |
| 集成测试环境变量（首选） | `NEOLINE_TEST_MONGO_URI` | `FISHOPS_TEST_MONGO_URI` |
| 示例绑定/密钥路径 | `/etc/neo-line/...` | `/etc/fishops/...` |
| 示例 Dashboard 文件名 | `docs/grafana/neoline-filter-example.json` | `docs/grafana/fishops-filter-example.json` |

镜像名使用小写 `fishops`：Docker 镜像引用不允许大写字母。产品展示名仍是 `FishOps`。

### 有意保留旧标识

这些是**已发布或已持久化的契约**，改动会破坏现有部署。代码与文档中保留了旧拼写，并在定义处注明原因。

| 标识 | 保留值 | 改动后果 |
| --- | --- | --- |
| MongoDB 数据库 | `neo_line` | 指向空库，Server / Monitor / 证书 / 审计全部“消失” |
| MongoDB 集合名 | `servers`、`monitors`、`audit_logs`、`certificate_issuers` 等 | 同上 |
| Connect RPC 路径 | `/neoline.v1.<Service>/<Method>` | 前端、Server 端证书客户端与 MCP 客户端全部调用失败 |
| protobuf 包名 | `neoline.v1` | 与 RPC 路径同源；改名即破坏 `buf breaking` 基线与全部调用方 |
| 生成代码目录 | `proto/neoline/v1`、`pkg/proto/neoline/v1` | 与包名绑定 |
| Prometheus 指标名 | `neoline_*` | 现有 Dashboard、告警规则、recording rules 全部查不到数据 |
| 遥测 `service_name` | `neo-line`（Butterfly `Service`） | 它同时是 Consul 配置键：改动会导致 Consul 后端取不到配置文档 |
| 证书访问 token 前缀 | `nlct_` | 已签发 token 与 Server 侧校验失效 |
| Grafana webhook 派生 Bearer 种子 | `neo-line/grafana-webhook/bearer` | 现有部署的派生 Bearer 立即失效（上游仍持旧值 → 全量 401） |
| Grafana 告警名匹配 | `NeoLineMonitorDown`、`NeoLineNodeTrafficLow` | 来自外部 Grafana 规则，属于输入而非本服务命名 |
| Redis 键前缀 | `neo-line:cache:`、`neo-line:session:`、`neo-line:cert-dist:`、`neo-line:ssh-job:`、`neo-line:grafana-webhook:*` | 丢弃登录会话/缓存/限流计数；滚动升级期间新旧副本各写一套 |
| 默认管理员邮箱 | `admin@neo-line.local` | 启动时会新建第二个管理员而不是轮换现有账号 |
| 浏览器 localStorage 键 | `neo-line.token`、`neo-line-theme`、`neo-line-sidebar-collapsed` | 已登录用户被登出、丢失主题与侧边栏偏好 |
| IP 轮换 User-Agent / 操作头 | `neo-line-ip-rotation/1`、`X-NeoLine-Operation-Id` | 供应商侧可能按 UA/头做白名单或去重 |
| 示例 Dashboard 的 `uid` | `fishops-filter-example`（可自由改动） | 仅影响导入后的 URL，无兼容约束 |

> 这些约束由测试守护：`internal/store/rename_compat_test.go`、`internal/metric/rename_compat_test.go`、`internal/connectapi/rename_compat_test.go`。它们故意让“顺手把名字改完”的改动失败。

## 升级步骤

1. **镜像引用**：把 `ghcr.io/orvice/neo-line` / `-front` 换成 `ghcr.io/orvice/fishops` / `-front`。
   过渡期内旧名仍会随 `main` 一起发布（内容与新名一致），因此也可以先不切换、只升级 tag。
2. **Compose 服务名**：若 compose 里服务名是 `neo-line`，前端镜像默认的 `BACKEND_URL=http://fishops:8080` 会解析不到。两种处理任选其一：
   - 把服务名改成 `fishops`；或
   - 保留旧服务名，显式设置 `BACKEND_URL=http://neo-line:8080`。
3. **滚动重启**。新旧副本共用数据库、Redis 前缀与 RPC 路径，可安全并存；无需停机窗口。
4. **验证**：
   ```bash
   curl http://<host>:8080/ping                    # {"message":"pong"}
   curl -s http://<host>:2223/metrics | grep '^neoline_'   # 指标仍在
   ```
   控制台首页可正常登录、状态页正常渲染即通过。
5. **（可选）迁移凭据环境变量**到 `FISHOPS_` 前缀。新旧前缀同时存在时以新前缀为准，因此可以逐个变量迁移、逐台重启。

## 回滚

1. 镜像引用改回 `ghcr.io/orvice/neo-line`（或旧 tag）。
2. 重启。

**不需要回滚数据库或 Redis**：本次改动没有写入任何新结构的持久化数据，旧版本直接读取当前数据库即可。

若已把凭据变量改名为 `FISHOPS_` 前缀，旧版本不认识该前缀，需要：

- 同时保留一份 `NEOLINE_` 前缀的变量（推荐，双写期间新旧版本都能读）；或
- 把变量名改回 `NEOLINE_` 前缀后再启动旧版本。

## 仓库外部署清单

| 位置 | 需要调整 | 说明 |
| --- | --- | --- |
| Kubernetes Deployment / Compose | 镜像地址 | 旧名仍发布过渡别名，可延后 |
| Compose / K8s Service 名 | `BACKEND_URL` | 见升级步骤 2 |
| 密钥管理（Vault / SOPS / K8s Secret） | `FISHOPS_*` 前缀 | 可选，旧前缀仍生效 |
| CI 流水线 | 测试用 `FISHOPS_TEST_MONGO_URI` | 可选，旧名仍生效 |
| Grafana Dashboard / 告警规则 | 无需调整 | 指标名未变 |
| Prometheus 抓取配置 | 无需调整 | 指标名与 `service_name` 未变 |
| Consul KV | 无需调整 | 配置键仍是 `neo-line` |
| MongoDB / Redis | 无需调整 | 库名与前缀未变 |
| 反向代理 / Ingress | 无需调整 | 路由路径未变 |
| Server 端证书分发客户端 | 无需调整 | RPC 路径未变 |
| 下游 Go 项目（导入本仓库） | module path | 改成 `github.com/orvice/FishOps` |
| 旧仓库 URL 的 CI 引用 | `github.com/orvice/neo-line` | GitHub 已配置改名重定向，仍可用；建议逐步替换 |

## 已知遗留

- `internal/iphistory` 的 `TestWorkerConcurrencyLimitSkipsInsteadOfQueueing` 存在与本次更名无关的偶发失败（改动前后均可复现，约 10–15%）。它依赖 goroutine 调度时序，与本 PR 无关，未在本次范围内修复。
