# ADR-0009：IP 轮换自动化的解耦消费、授权与审批分离、发前重查与 MCP 零绕过

> 编号说明：本 ADR 原计划占用 0008，但 0008 已被同期合入的 [Kubernetes 集群凭据](./0008-kubernetes-credentials-deployment-only.md) 使用，故顺延为 0009。编号只是引用键，决策内容不因此改变。

## 状态

已接受（2026-12）。补充 [ADR-0005](./0005-ip-rotation-single-slot-and-unknown-outcome.md)、[ADR-0006](./0006-ip-rotation-no-authorization-in-mongodb.md)、[ADR-0007](./0007-ip-rotation-at-most-once-execution.md)：这三份定义手动换 IP 的槽位互斥、凭据边界与至多一次语义，本 ADR 只说明「自动化如何在不放宽它们的前提下复用同一条执行路径」。

## 背景

ZOO-16 要让可信的 Grafana 告警在满足条件时触发换 IP。这引入了手动路径原本不存在的问题：

1. **触发者不再是人**。手动换 IP 的每一步都由管理员发起；自动化必须自己判断「该不该动」，而误判的代价是真实地把一台生产机器的公网地址换掉。
2. **入口变多**。同一份策略会同时被 Connect Admin API、MCP 工具与后台消费器看到。任何一个入口能绕过授权，整个模型就失效。
3. **判断与动作之间存在时间窗**。从「决定换」到「真正发 POST」可能有秒级到分钟级延迟；期间操作者可能撤销授权、暂停、改配置，告警可能已经恢复。
4. **Webhook 是外部输入**。Grafana 的投递必须快速返回 `202`；把策略评估、通知或 Provider 请求塞进 HTTP 链路会让外部系统的一次超时变成我们的一次状态不确定。

## 决策

### 1. Webhook 接收器与执行彻底解耦

接收器（`internal/grafanawebhook`）**一行不改**。它只做「认证 → 落库 → 返回」。自动化以独立后台 `Consumer` 扫描已落库事件，接收器最多通过一个 `EventSink` 发一个**非阻塞信号**。

- `WakeupSink.DeliverEvent` **永不返回错误**。事件已经durable 落库，报失败只会诱导 Grafana 重投，而重投只会命中去重、不补发通知。
- 信号**合并**（容量 1 的 channel），突发投递不堆积。
- 游标是**性能提示，不是正确性机制**：丢失、回退或争用只会重复扫描，而重复评估同一生命周期是 no-op。权威防线是周期唯一占坑。
- 因此本 ADR 与 T2/T3 的实施共同满足一个可验证的性质：入站路径的假 Provider POST 命中严格为 `0`（验收场景 10）。

**代价**：多一次数据库往返与一个后台 goroutine。**换来**：Webhook 的可用性与延迟完全不依赖策略引擎、通知器或 Provider 的健康。

### 2. 显式自动授权与人工审批是两条互斥的路径

`mode=automatic` 与 `mode=require_approval` 不是「同一条路的松紧档」，而是两种不同的授权来源：

- **`automatic`** 依赖 `AutoAuthorization`：独立文档、绑定 `IPRotationConfig.revision`、可选过期、可随时撤销。它与策略**正交**，因此撤销不会丢失已配的匹配规则，配置一变更则立即失配（派生状态，非存储字段）。
- **`require_approval`** 依赖 `ApprovalRequest`：一个告警生命周期至多一张单，创建时冻结配置版本、期望 IP 与脱敏摘要；`pending` 是唯一非终态，终态不可逆。
- 两者都**不放宽任何手动不变量**：同一槽位互斥、同一 `(server_id, idempotency_key)` 唯一、同一当前 IP 前置条件。自动化的区别只在**溯源**（`Trigger`、`policy_revision`、告警标识、`approval_id`），不在约束。

**为什么授权与策略必须是两份文档**：如果自动授权是策略的一个字段，那么「撤销授权」就变成「改策略」，一次写操作同时改变了「能做什么」与「被允许做」两件事，审计无法区分，且任何策略写入（哪怕只是改一条匹配规则）都可能意外重置或保留授权。拆开后，撤销授权是一次独立、可单独审计的人类行为。

**为什么审批通过不要求 admin**：若审批也需要 admin，`require_approval` 就退化成 admin 单人操作，「四眼原则」不再存在。审批是 `execute`，配置策略是 `configure`，两者分离才使「配的人不批、批的人不配」成为可强制的结构。

### 3. 发前二次重查（TOCTOU 闭合）

`executor` 新增可选 `AutomationGuard`，在 `ClaimIPRotationDispatch` **之前**、`preconditionFailure` **之后**调用，重查：周期仍活动、同机无新增断采、全局/单机暂停、策略仍为 `automatic` 且 `policy_revision` 未变、显式授权仍有效、审批单仍 `approved`、事件未超期。

- 拦截时以 `status=failed` + `error_code=automation_blocked` + `expected_execution_state=pending_dispatch` 结束：**绝不发送 POST，也绝不消耗 dispatch 标记**，槽位随即释放。
- **nil guard 为 fail-closed**：自动化操作在无法重查授权时不会被派发。
- **手动路径完全不经过该护栏**，字节级不变。

**为什么不只在决策时检查一次**：决策与派发之间的窗口里，操作者撤销授权的意图必须立即生效。只检查一次意味着「撤销后仍可能发出一次请求」，这与「撤销立即生效」的承诺直接冲突。

### 4. MCP 零绕过是类型级保证

MCP 只注册 5 个只读工具，且它们拿到的是 `store.IPRotationPolicyReadStore` —— 一个**没有任何写方法**的接口投影。写策略、授予/撤销自动授权、审批裁决在类型上不可达，而不是靠「记得不要调用」。

此外保留并回归断言旧工具的原契约：即便某 Server 已配 `mode=automatic` 且存在有效 `AutoAuthorization`，旧 `submit_ip_rotation` 缺少人类 `confirmed_by` 时**依然被拒绝且零操作**；旧 `preflight_ip_rotation` 依然不签发 `confirmation_id`。

**为什么不只是「不注册写工具」**：不注册是一个注册表事实，改一行就可能破；投影是编译期事实。两者都做，是因为它们防的是不同的错误——前者防误注册，后者防误实现。

### 5. 默认关闭由策略层而非配置层保证

`ip_rotation_policy.disabled` 是 opt-out 开关（缺省为 `false`，即自动化面可用）。默认关闭的真正保证在三层，且缺一不动作：

1. **无策略文档即 `disabled`**（`Mode` 零值是空字符串，不是某个启用值）；
2. `automatic` 还需要绑定当前 revision 的有效显式授权；
3. 全局与单机暂停随时压过一切策略。

**为什么不把配置开关也做成默认关闭**：那样会让「本部署不支持自动化」与「支持但没人配置」不可区分，而这两者对运维是不同的结论（前者需要改配置重启，后者只需配一台 Server）。可用性不是动作。

## 后果

- 新增 7 个集合（6 个策略集合 + 1 个消费器游标），与既有集合完全独立；`drop` 即可回滚数据，无需迁移。
- 启动顺序与停机顺序成为**正确性的一部分**：`AutomationGuardSlot` / `WakeupSinkSlot` 都是晚绑定，未填充前 fail-closed；停机必须先排空消费器再等执行器，否则新提交会让等待无限延长。
- 自动化增加一个后台 goroutine 与每 30 秒一次扫描（可被唤醒信号提前）。空闲时是无谓的查询成本，这是解耦的代价。
- 审计面扩大：策略、授权、暂停、审批、预演全部落 `audit_logs`（`resource_type=ip_rotation_policy`），动作词区分 `grant`/`revoke`/`pause`/`execute`/`preflight`，使「暂停」不会与「改配置」混同。
- 已知边界：`internal/grafanawebhook` 的事件保留策略决定消费器能回溯多久；若事件在消费前被 TTL 清理，该生命周期不会动作（fail-closed，符合预期但可能造成「告警有了却没换 IP」的困惑，运维需查看决策审计确认原因）。

## 参考

- [自动化策略与审批 — 领域模型、存储、引擎与入口边界](../ip-rotation-automation-policy.md)
- [Server IP 轮换 — 契约、执行与运维](../server-ip-rotation.md)
- [Grafana 告警 Webhook 接收](../grafana-webhook-receiver.md)
- [ADR-0005：IP 轮换的单槽位互斥与不明结果](./0005-ip-rotation-single-slot-and-unknown-outcome.md)
- [ADR-0006：IP 轮换配置不在 MongoDB 中保存授权材料](./0006-ip-rotation-no-authorization-in-mongodb.md)
- [ADR-0007：IP 轮换的至多一次执行与预检确认](./0007-ip-rotation-at-most-once-execution.md)
