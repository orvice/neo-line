# ADR-0005：IP 轮换的单槽位互斥与不明结果

## 状态

已接受（2026-12）

## 背景

更换公网 IPv4 的 HTTP POST 可能在超时或响应丢失后仍已生效。若此时允许新的轮换，或继续信任旧 IP，会导致重复更换、记录与真实地址不一致。多个副本和重试也可能重复提交同一请求。

## 决策

- 每台 Server 同时最多一个进行中的 `IPRotationOperation`，状态为 `accepted` 或 `outcome_unknown`；由 `ip_rotation_operations` 上对 `server_id` 的 **partial unique index** 在数据库层强制，而不是依赖应用内检查。
- `outcome_unknown` 是独立、占槽的状态：只能经 Provider 查询解决为 `changed` / `unchanged`，或在恢复耗尽后进入终态 `recovery_failed`。
- 幂等键按 Server 作用域唯一，请求参数以 SHA-256 指纹比较；重放返回原操作，参数不一致则拒绝。
- 当前 IP 带可信度。`outcome_unknown` 与 `recovery_failed` 使其变为 `unverified`，只有管理员重新确认才能恢复 `confirmed`，之后才能再次轮换。
- 当前 IP 校验在获得槽位之后进行，状态迁移先写 IP、后释放槽位，因此无需事务（不依赖 MongoDB 副本集）也能避免陈旧 IP 的提交。
- 不使用 CertificateOperation 的 lease 机制：本阶段不定义执行者模型，后续 worker 如需领取操作应单独设计。

## 后果

- 一个无法解决的不明结果会一直阻塞该 Server，直到恢复流程终结它并由管理员确认 IP；这是有意为之的保守行为。
- 状态与槽位定义集中在 `internal/iprotation`，存储索引与过滤条件由同一份定义生成，避免漂移。
- 「写 IP → 更新操作」两步之间进程中断会留下领先于操作的 IP 记录；恢复 worker 必须幂等重放终态迁移。

## 参考

- [Server IP 轮换 — 数据模型与契约](./../server-ip-rotation.md)
- [ADR-0001：MongoDB 明文存储 Secret](./0001-plaintext-secrets-in-mongodb.md)
