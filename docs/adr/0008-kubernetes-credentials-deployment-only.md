# ADR-0008：Kubernetes 集群凭据只在部署环境、按集群隔离

## 状态

**已被替代（由 [ADR-0010](./0010-kubernetes-clusters-console-mongodb.md) 替代，2026-12）。**

本 ADR 的**隔离性原则仍然有效**并被 ADR-0010 原样保留：每集群独立 `rest.Config` 与 `Clientset`、绝不回退 `~/.kube/config` 或 `KUBECONFIG`、指定的 context 不存在时 fail-closed 不回退、凭据不进入响应/错误/日志/审计、集群摘要只暴露脱敏 `server_host`。

被替代的是**载体决策**：「集群连接只存在于 `config.yaml` 的 `kubernetes.clusters`，不写入 MongoDB，不做 CRUD」。ADR-0010 改为「Web 控制台管理 + MongoDB `kubernetes_clusters` 持久化 + 运行期热刷新 `Registry`」，原因是静态配置要求每次集群变更都改文件并重启服务、要求把集群管理员级凭据挂进宿主机或部署环境变量，且 0 集群时无法从界面添加第一个集群。凭据存储取舍沿用 [ADR-0001](./0001-plaintext-secrets-in-mongodb.md)（明文存 MongoDB + 读接口永不回显 + 归档与导出不含凭据）。

**本文件保留不删**：`internal/store/ip_rotation_automation_doc_test.go` 校验其存在，且多处代码注释以 ADR-0008 指代「凭据不得进入响应/错误/日志/审计」这条至今有效的规则。下文为原始内容，仅状态一节被更新。

---

## 原始状态（历史记录）

已接受（2026-12）。与 [ADR-0006](./0006-ip-rotation-no-authorization-in-mongodb.md) 同一原则，适用于新增的 Kubernetes 多集群管理。

## 背景

NeoLine 需要在已登录的管理控制台和 MCP 入口提供多集群 Kubernetes 管理。与证书、DNS、IP 轮换不同，Kubernetes 凭据本身通常就是**集群管理员**级别的能力：持有它即可读写集群内任意资源。一旦这类凭据进入 MongoDB、导出文件、备份或普通查询结果，数据库读取权限就等于集群控制权限。

同时，多集群意味着多个凭据并存。任何「默认 kubeconfig」或「共享 client」的回退路径都会让一个集群静默使用另一个集群的凭据，或使用部署宿主机上开发者个人的 `~/.kube/config`。这类错误不会报错，只会把写操作发到错误的集群。

## 决策

- **集群连接是运行时基础设施配置**，只存在于 `config.yaml` 的 `kubernetes.clusters`，不写入 MongoDB。集群列表由配置派生，不做 CRUD。
- 每个集群**必须且只能**声明一个凭据来源：
  - `kubeconfig_path`（+ 可选 `kubeconfig_context`）
  - `kubeconfig_env`（环境变量中的完整 kubeconfig 文档）
  - `api_server` + `ca_cert_*` + `bearer_token_env`
- 同时声明多个来源、缺少 `id`、`id` 重复、未声明任何来源 → **启动即失败**。猜测优先级会让请求发往操作者未预期的集群。
- 每集群构建独立 `rest.Config` 与 `Clientset`。**不读取** `KUBECONFIG` 环境变量，**不读取** `~/.kube/config`，不共享 client。
- 单集群凭据缺失或非法（文件不存在、context 不存在、环境变量未设置、无凭据、文档非法）只让**该集群**不可用：服务照常启动，该集群请求 fail-closed 且不出现在集群列表中。
- **不回退**：指定的 context 不存在时不会改用 `current-context`；缺少 `current-context` 时不会猜测某个 context。
- 缺少任何认证手段（无 token、无客户端证书、无 exec/auth provider）的 REST config 被拒绝。某些集群接受匿名请求，静默以匿名身份成功正是本 ADR 要排除的「凭据缺失」场景。
- **错误只用固定 sentinel**。client-go 的原始错误会嵌入 kubeconfig 路径，因此被就地丢弃，只保留 sentinel 与集群 id。凭据、kubeconfig 内容、`kubeconfig_path` 与宿主机路径不得进入响应、错误、结构化日志、审计记录或测试样本。
- 集群摘要只暴露 `id`、展示名与 `server_host`（去掉 userinfo、path、query、fragment 的 `scheme://host`）。

## 后果

- 数据库、备份或导出泄露不会泄露集群凭据；攻击者还需要部署环境的挂载文件或 Secret。
- 部署需要为每集群挂载独立 kubeconfig（或注入独立环境变量）。这是有意的运维成本：它让「哪个集群用哪份凭据」在部署清单里显式可见。
- 运维误配（如两个集群指向同一 kubeconfig）不会被代码阻止——代码只能保证每个集群只用自己声明的来源，不能判断两份凭据是否恰好相同。真正的保证是「无隐式回退」这一约定与测试。
- 单集群故障不再等于服务故障，代价是「配置错了但服务起来了」；因此启动日志与集群列表都会明确反映每个集群是否可用（只含集群 id 与 sentinel，不含路径）。
- 后续阶段（资源读取、临时修改）必须经由同一 `Registry` / `Authorizer`，否则会绕过本 ADR 的隔离保证。

## 参考

- [Kubernetes 多集群管理 — 基础能力](../kubernetes-multi-cluster.md)
- [ADR-0006：IP 轮换配置不在 MongoDB 中保存授权材料](./0006-ip-rotation-no-authorization-in-mongodb.md)
- [ADR-0001：MongoDB 明文存储 Secret](./0001-plaintext-secrets-in-mongodb.md)
