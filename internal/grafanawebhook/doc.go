// Package grafanawebhook 冻结 Grafana 告警事件领域契约，并提供纯内存、零外部
// 依赖的解析、信号分类、可信 Server 映射与脱敏能力。
//
// 本包是 KON-299（Plane ZOO-13）串行链路的第一环，只负责“接收语义”的定义与
// 归一化，不负责持久化、HTTP 入口与对外查询接口：
//
//   - 持久化与单调生命周期状态机：Stage 2（KON-301）
//   - HTTP 入口、认证、限流与防重放：Stage 3（KON-303）
//   - 只读 Admin Connect RPC 与 MCP 工具：Stage 4（KON-313）
//   - 中文运维文档与全量回归：Stage 5（KON-302）
//
// # 生命周期与信号
//
// 事件同时携带两个正交字段，任何下游消费方都必须同时判断：
//
//	signal_kind：metric_alert | no_data | collection_error
//	state      ：firing | resolved | no_data | collection_error
//
// 其中 state=firing 只可能由 signal_kind=metric_alert 的原始 firing 载荷产生。
// Grafana 的 DatasourceNoData / DatasourceError 等异常信号会被归类为
// no_data / collection_error，结构上不可能落入 firing，因此不会被误判为
// “低流量”。IsActionableAlert() 是唯一允许触发自动化动作的判定入口。
//
// # 确定性标识
//
// episode_id 由 (source_id, fingerprint, starts_at_utc) 确定，同一告警周期的
// 重复 firing 与最终 resolved 共享同一 episode_id。event_id / dedup_key 由
// (episode_id, state) 确定，因此重复投递必然命中同一事件键，天然幂等。
//
// # 可信 Server 映射
//
// 只允许两条白名单路径：labels.server_id 直连，或 grafana_server_mappings
// 显式别名表（例如 labels.node=tw1）。两条路径都必须实查 servers 集合确认
// 目标 Server 存在；严禁按 Server.Name / Server.Host 模糊匹配，也严禁自动
// 创建 Server。冲突、未命中或目标已删除时 server_id 置空，只保留脱敏原因码，
// 且 IsActionableAlert() 恒为 false。
//
// # 脱敏
//
// 本包只产出白名单字段：脱敏标签、截断后的 summary、纯数值 values、
// 载荷 SHA-256。任何请求头密钥、原始请求体、URL query 与 userinfo 都不会
// 进入事件结构；调用方不得把原始载荷另存到事件里。
//
// # 判定入口
//
// IsActionableAlert 是唯一允许触发自动化动作的判定入口，要求
// state=firing、signal_kind=metric_alert、mapping_status=resolved 同时成立。
// ShouldNotify 在其之上再要求 disposition=created，且只对指标告警的
// firing / resolved 返回 true：无数据与采集错误即使结束也不通知。
//
// # 确定性标识
//
//	fingerprint：优先 Grafana 提供值；缺失时 syn_<sha256(排序后 labels, rule_uid)[:24]>
//	episode_id ：gaep_<sha256(source_id, fingerprint, starts_at_utc)[:24]>
//	dedup_key  ：gadk_<sha256(episode_id, state)[:24]>
//	event_id   ：gaev_<sha256(episode_id, state[, ends_at])[:24]>
//
// 由于 resolved 的 event_id 关联 ends_at，同一周期以不同 endsAt 重复投递
// resolved 会得到不同 event_id；存储层必须额外按 dedup_key 判定重复。
//
// # 分页约定
//
// page_size 默认 50、上限 200（NormalizePageSize）；page_token 为不透明
// 游标（EncodePageToken / DecodePageToken），非法 token 返回
// ErrInvalidPageToken。该约定与 internal/store 一致，EventQuery 的实现方
// 必须遵守。
//
// # 脱敏细节
//
// 标签白名单见 defaultLabelAllowlist；命中敏感词（authorization、bearer、
// cookie、secret、password、api_key、token、private_key、credential、
// signature、hmac、session 等）的键或值整条丢弃；URL 剥离 userinfo 与
// query；summary 上限 512 字符，标签值上限 256 字符；values 只保留纯数值，
// 最多 32 条。请求头密钥与原始请求体永不进入事件，仅保留 payload_sha256。
package grafanawebhook
