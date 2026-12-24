# ADR-0006：IP 轮换配置不在 MongoDB 中保存授权材料

## 状态

已接受（2026-12）。对 IP 轮换配置修订 [ADR-0001](./0001-plaintext-secrets-in-mongodb.md)：ADR-0001 对证书与 DNS Secret 的决定不变，不适用于本 ADR 的范围。

## 背景

T2 初版沿用 ADR-0001，允许 `ip_rotation_configs` 保存内联 `credential`，端点 URL 也可在 query 或 path 中带 token。这样任何能读取数据库、备份、导出或普通查询结果的人，都能直接向供应商发起「更换公网 IP」这一有副作用的请求。换 IP 的影响面大于证书或 DNS 账户的只读场景，因此需要更严格的规则。

## 决策

- `ip_rotation_configs` **不保存任何具授权能力的值**。授权只能通过 `credential_ref`（引用名，非 Secret）提供，Secret 在执行时由受保护的 `CredentialResolver`（默认 `EnvCredentialResolver`，来自部署环境的 Secret 存储）解析。
- **拒绝内联秘密**：Protobuf 中移除 `IPRotationConfigSecrets.credential` 与 `IPRotationConfig.credential_configured`（字段号保留）；存储层 `IPRotationConfig.InlineCredential` 仅作输入陷阱（`bson:"-"`，从不序列化），非空时写入返回 `ErrIPRotationInlineSecret`。
- 存储的 `endpoint_url` 只是 **位置**：`iprotation.ValidateStoredEndpoint` 拒绝 userinfo、query、fragment、path 参数（`;`）与形似 token 的 path 段（≥16 字符且字母数字混合，或 ≥32 字符的不透明段）。需要把 token 放在 URL 中的供应商不在首版范围内。
- 同一规则在 `Factory.ProviderFor` 再次执行：不合规的已存端点不会被使用（`ErrEndpointCarriesSecret`）。
- **遗留数据**：启动时 `ScrubLegacyIPRotationSecrets` 删除历史文档中的 `credential` 与不合规 `endpoint_url`，把配置置为 `enabled=false` 并递增 `revision`（使旧授权快照失效）；需管理员重新填写合规端点与 `credential_ref` 才能重新启用。
- 读取接口、导出、日志、审计与普通查询只使用脱敏视图：`IPRotationConfig` 的 `fmt` / `slog` / JSON 不含端点，`AuditMetadata()` 是写入审计日志的唯一视图（`server_id`、`provider_kind`、`enabled`、`revision`、`endpoint_host`、`credential_ref`）。

## 后果

- 数据库、备份或导出泄露不会泄露可用于触发换 IP 的凭据；攻击者还需要部署环境中的 Secret。
- 部署需要为每台 Server 配置环境变量，例如 `NEOLINE_IP_ROTATION_CREDENTIAL_TW1_TOKEN`；引用无法解析时 fail-closed，不发送请求，也不会回退到其他 Server 的凭据。
- 路径启发式有误判可能（例如包含长且含数字的路径段）；真正的保证是「授权只走 `credential_ref`」这一约定与测试。
- 其他模块（证书、DNS、通知）的 Secret 策略不受影响。

## 参考

- [Server IP 轮换 — 数据模型与契约](../server-ip-rotation.md)
- [ADR-0001：MongoDB 明文存储 Secret](./0001-plaintext-secrets-in-mongodb.md)
- [ADR-0005：IP 轮换的单槽位互斥与不明结果](./0005-ip-rotation-single-slot-and-unknown-outcome.md)
