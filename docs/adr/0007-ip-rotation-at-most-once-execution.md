# ADR-0007：IP 轮换的至多一次执行与预检确认

## 状态

已接受（2026-12）。补充 [ADR-0005](./0005-ip-rotation-single-slot-and-unknown-outcome.md)：ADR-0005 决定「每台 Server 一个槽位、不明结果占槽」，本 ADR 决定「谁来发送、如何保证只发送一次、何时算成功」。

## 背景

T3 需要一个真正执行换 IP 的后台路径。HTTP POST 有副作用且不可撤销：重复发送会让一台机器在一分钟内被换两次地址，导致正在运行的服务、DNS 记录与操作历史全部错位。同时，HTTP 200 只代表供应商受理了请求，不代表地址已经变化，更不代表业务已经恢复——如果直接把 2xx 当成功，管理员会看到「成功」而实际网站已经不可访问。

T1/T2 只定义了状态机与 Provider，没有执行者，也没有「谁批准了这次操作」的记录。

## 决策

### 至多一次投递

- 执行意图在发送 **之前** 持久化：操作创建时 `execution_state = pending_dispatch`；执行器用 compare-and-set 把它改为 `dispatching`，**只有赢得这次比较的副本才发送 POST**。
- 跨副本、重启、租约接管都依赖这一次比较，而不是进程内锁或「先查再发」。
- `dispatching` 标记永不回退为可发送。标记超过租约（默认 120 秒）后，执行器只做 **只读观察**（转入 `verifying` 在完整验证窗口内持续查询 DNS / HTTPS GET，绝不因首次查到旧地址而提前宣称未变化并释放槽位；超窗仍未确认地址变化则转为 `outcome_unknown` 继续占槽，等待管理员核查或标记 `recovery_failed`）。
- 不引入 Provider 级重试，也不使用 `Idempotency-Key` 头（`net/http` 会因此把 POST 视为可重试）。

### 成功等于已验证

- Provider 的 2xx 只记为 `provider_accepted`，不是成功；若供应商不回传新 IP（`response_ip_field` 为空）且配置了 `ddns_hostname`，同样进入 `verifying` 在验证窗口内观测地址变化与业务恢复。
- 换 IP 后分别记录四类验证：`provider_accepted`、`public_ip_changed`、`ddns_converged`、`service_recovered`。全部 `passed` 或 `skipped` 才进入 `changed`。
- 地址已变但验证未通过 → `service_unrecovered`（终态，当前 IP 记为 `confirmed` 的新地址，业务需要人工介入）。
- 验证可以重试（DDNS 传播、证书切换都需要时间），换 IP 请求永不重试。

### 预检确认

- 提交必须携带由真实人类管理员认证会话（`source = api`）预检产生的 `IPRotationConfirmation`：短期（默认 120 秒）、一次性、绑定 Server、当前 IPv4、配置版本与确认人。
- 执行前再核对一次配置版本、确认有效期与当前 IP；任何变化或过期都拒绝发送（并带 `pending_dispatch` CAS 守卫防止干扰已在途的 `dispatching` 操作）。
- MCP `preflight_ip_rotation` 只做只读预检，不签发可执行确认；MCP 提交必须携带人类管理员认证会话签发的 `confirmation_id` 且匹配 `confirmed_by`，token 不能自行授权；`authorization.authorized_by` 与 `actor` 分开记录，历史能回答「谁批准、谁执行」。

### 槽位是轮换组，不是 Server

- 互斥键由 `rotation_group` 决定（未设置时为 `server:<server_id>`）。同一台物理机的多个逻辑入口（例如 TW1 与 VN1 指向同一台机器）必须共享一个组，否则数据库层无法阻止它们各自发起换 IP。
- 上线前必须人工确认「同一服务器只有一个执行入口，或同一机器的入口已归入同一 `rotation_group`」。

## 后果

- 执行器是唯一能发送换 IP 请求的路径；API、MCP 与界面都只创建操作。
- 崩溃后可能出现「POST 已发但结果未记录」，此时地址可信度降为 `unverified`，需要人工确认，而不是自动重试。这是刻意选择：宁可让人确认一次，也不要赌一次重复换 IP。
- 验证目标（DDNS、业务 HTTPS）不配置时，成功判定只剩「地址变化」，语义会变宽；文档要求运维按需配置。
- 集成测试必须使用真实 MongoDB 才能验证 compare-and-set 与 partial unique index；未设置 `NEOLINE_TEST_MONGO_URI` 时这些测试会被跳过，因此交付验收必须显式运行它们。
