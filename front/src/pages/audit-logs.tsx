import { useState, type ReactNode } from "react"
import { useQuery } from "@tanstack/react-query"
import { FileSearch, RefreshCw } from "lucide-react"

import { api, ApiError } from "@/lib/api"
import type { AuditLog, AuditLogQuery } from "@/lib/types"
import { formatDuration, formatTime } from "@/lib/format"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Card, CardContent } from "@/components/ui/card"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table"

type AuditFilters = {
  source: string
  action: string
  resource_type: string
  resource_id: string
  actor_email: string
  token_prefix: string
  success: string
  start_time: string
  end_time: string
}

const defaultFilters: AuditFilters = {
  source: "all",
  action: "",
  resource_type: "",
  resource_id: "",
  actor_email: "",
  token_prefix: "",
  success: "all",
  start_time: "",
  end_time: "",
}

const sourceLabels: Record<string, string> = {
  api: "API",
  mcp: "MCP",
}

const actionLabels: Record<string, string> = {
  read: "读取",
  create: "创建",
  update: "更新",
  delete: "删除",
  // Kubernetes operations. The server writes one action per verb, shared by the
  // console RPC and the MCP tool, so these labels cover both entrypoints.
  list_clusters: "列出集群",
  list_resources: "列出资源",
  get_resource: "读取资源详情",
  list_resource_events: "读取 Events",
  get_pod_logs: "读取容器日志",
  update_workload_image: "修改容器镜像",
  scale_workload: "调整副本数",
  restart_workload: "滚动重启",
  update_ingress: "替换 Ingress 路由",
  // Cluster connection management. The names match internal/k8s/cluster_manager.go
  // exactly: a label keyed on a name the server never writes would render as a raw
  // action string and hide which operation an operator performed.
  create_cluster: "创建集群连接",
  update_cluster: "更新集群连接",
  delete_cluster: "删除集群连接",
  test_cluster_connection: "测试集群连接",
  list_cluster_connections: "列出集群连接",
  get_cluster_connection: "读取集群连接详情",
  parse_kubeconfig_contexts: "解析 kubeconfig Context",
}

const resourceTypeLabels: Record<string, string> = {
  server: "server",
  monitor: "monitor",
  monitor_group: "monitor group",
  notify_group: "notify group",
  mcp_token: "MCP token",
  ssh: "SSH",
  audit_log: "audit log",
  settings: "settings",
  auth: "auth",
  kubernetes_cluster: "Kubernetes",
}

// The Kubernetes audit metadata keys the server writes. They are a contract
// (internal/k8s/audit.go), so they are named here rather than guessed per row.
const k8sMetadataOrder = [
  "cluster_id",
  "namespace",
  "resource_kind",
  "resource_name",
  "operation",
  "permission",
  "source",
  "result",
  "container",
  "previous",
  "bytes",
  "truncated",
  "related_pods",
  "resource_uid",
  // Cluster connection management writes these instead of a resource target. They
  // are ordered after the resource keys so a resource row's layout is unchanged.
  "auth_type",
  "enabled",
  "credential_rotated",
  "server_host",
]

const k8sMetadataLabels: Record<string, string> = {
  cluster_id: "集群",
  namespace: "namespace",
  resource_kind: "资源类型",
  resource_name: "资源名称",
  operation: "操作",
  permission: "调用时权限",
  source: "来源",
  result: "结果",
  container: "容器",
  previous: "上一次运行",
  bytes: "字节数",
  truncated: "是否截断",
  related_pods: "关联 Pod 数",
  resource_uid: "对象 UID",
  auth_type: "连接方式",
  enabled: "启用状态",
  credential_rotated: "是否轮换凭据",
  server_host: "API Server",
  before: "before（原值）",
  after: "after（新值）",
}

// Connection-method values are shown by their product names rather than the
// stored enum, so an audit row reads the way the form does.
const k8sAuthTypeLabels: Record<string, string> = {
  kubeconfig: "Kubeconfig",
  api_server_token: "Bearer Token",
  api_server_client_cert: "mTLS 客户端证书",
}

// A write row is the one an operator acts on when recovering by hand, so it is
// separated from the read-only rows rather than being just another entry.
function isKubernetesWriteAction(action: string): boolean {
  return (
    action === "update_workload_image" ||
    action === "scale_workload" ||
    action === "restart_workload" ||
    action === "update_ingress"
  )
}

function isKubernetesLog(log: AuditLog): boolean {
  return log.resource_type === "kubernetes_cluster"
}

// renderK8sMetadataValue turns one metadata value into its display text.
//
// The cluster-management row stores auth_type as the server's enum and enabled /
// credential_rotated as booleans. Rendering those raw would make an operator read
// "api_server_client_cert" and "true" instead of the words the form used.
function renderK8sMetadataValue(key: string, value: string): string {
  if (value === "") return "—"
  if (key === "auth_type") return k8sAuthTypeLabels[value] ?? value
  if (key === "enabled" || key === "credential_rotated") {
    return value === "true" ? "是" : value === "false" ? "否" : value
  }
  return value
}

export function AuditLogsPage() {
  const [filters, setFilters] = useState<AuditFilters>(defaultFilters)
  const [pageToken, setPageToken] = useState("")

  const query = buildQuery(filters, pageToken)
  const { data, isLoading, isError, error, refetch, isFetching } = useQuery({
    queryKey: ["audit-logs", query],
    queryFn: () => api.listAuditLogs(query),
  })

  const logs = data?.logs ?? []

  function updateFilter<K extends keyof AuditFilters>(
    key: K,
    value: AuditFilters[K]
  ) {
    setFilters((current) => ({ ...current, [key]: value }))
    setPageToken("")
  }

  function resetFilters() {
    setFilters(defaultFilters)
    setPageToken("")
  }

  return (
    <div className="animate-enter flex flex-col gap-6">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <div className="flex items-center gap-2">
            <FileSearch className="text-brand size-5" />
            <h1 className="text-2xl font-semibold">审计日志</h1>
          </div>
          <p className="text-muted-foreground text-sm">
            Connect API 与 MCP tool 调用记录
          </p>
        </div>
        <Button
          variant="outline"
          size="icon"
          onClick={() => refetch()}
          disabled={isFetching}
          title="刷新"
        >
          <RefreshCw className={isFetching ? "animate-spin" : ""} />
        </Button>
      </div>

      <Card>
        <CardContent className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
          <FilterField label="来源">
            <Select
              value={filters.source}
              onValueChange={(value) => updateFilter("source", value)}
            >
              <SelectTrigger className="w-full">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="all">全部来源</SelectItem>
                <SelectItem value="api">API</SelectItem>
                <SelectItem value="mcp">MCP</SelectItem>
              </SelectContent>
            </Select>
          </FilterField>
          <FilterField label="结果">
            <Select
              value={filters.success}
              onValueChange={(value) => updateFilter("success", value)}
            >
              <SelectTrigger className="w-full">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="all">全部结果</SelectItem>
                <SelectItem value="success">成功</SelectItem>
                <SelectItem value="failed">失败</SelectItem>
              </SelectContent>
            </Select>
          </FilterField>
          <FilterField label="动作 / Tool">
            <Input
              value={filters.action}
              onChange={(e) => updateFilter("action", e.target.value)}
              placeholder="read / ssh_exec / update_ingress"
            />
          </FilterField>
          <FilterField label="资源类型">
            <Input
              value={filters.resource_type}
              onChange={(e) => updateFilter("resource_type", e.target.value)}
              placeholder="server / kubernetes_cluster"
            />
          </FilterField>
          <FilterField label="资源 ID">
            <Input
              value={filters.resource_id}
              onChange={(e) => updateFilter("resource_id", e.target.value)}
              placeholder="srv_..."
            />
          </FilterField>
          <FilterField label="用户邮箱">
            <Input
              value={filters.actor_email}
              onChange={(e) => updateFilter("actor_email", e.target.value)}
              placeholder="admin@example.com"
            />
          </FilterField>
          <FilterField label="Token 前缀">
            <Input
              value={filters.token_prefix}
              onChange={(e) => updateFilter("token_prefix", e.target.value)}
              placeholder="mcp_xxxx"
            />
          </FilterField>
          <div className="flex items-end gap-2">
            <Button variant="outline" onClick={resetFilters} className="w-full">
              重置筛选
            </Button>
          </div>
          <FilterField label="开始时间">
            <Input
              type="datetime-local"
              value={filters.start_time}
              onChange={(e) => updateFilter("start_time", e.target.value)}
            />
          </FilterField>
          <FilterField label="结束时间">
            <Input
              type="datetime-local"
              value={filters.end_time}
              onChange={(e) => updateFilter("end_time", e.target.value)}
            />
          </FilterField>
        </CardContent>
      </Card>

      <Card className="py-0">
        <CardContent className="px-0">
          {isLoading ? (
            <div className="text-muted-foreground p-8 text-center text-sm">
              加载中…
            </div>
          ) : isError ? (
            <div className="text-destructive p-8 text-center">
              {error instanceof ApiError ? error.message : "加载失败"}
            </div>
          ) : logs.length === 0 ? (
            <div className="text-muted-foreground flex flex-col items-center gap-2 p-10 text-center">
              <FileSearch className="size-8 opacity-50" />
              暂无审计日志
            </div>
          ) : (
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>时间</TableHead>
                  <TableHead>来源 / 动作</TableHead>
                  <TableHead>调用方</TableHead>
                  <TableHead>资源</TableHead>
                  <TableHead>结果</TableHead>
                  <TableHead>目标 / 错误</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {logs.map((log) => (
                  <AuditRow key={log.id} log={log} />
                ))}
              </TableBody>
            </Table>
          )}
        </CardContent>
      </Card>

      <div className="flex items-center justify-end gap-2">
        <Button
          variant="outline"
          disabled={!pageToken || isFetching}
          onClick={() => setPageToken("")}
        >
          返回第一页
        </Button>
        <Button
          variant="outline"
          disabled={!data?.next_page_token || isFetching}
          onClick={() => setPageToken(data?.next_page_token ?? "")}
        >
          下一页
        </Button>
      </div>
    </div>
  )
}

function FilterField({
  label,
  children,
}: {
  label: string
  children: ReactNode
}) {
  return (
    <div className="flex flex-col gap-1.5">
      <Label className="text-xs">{label}</Label>
      {children}
    </div>
  )
}

// K8sAuditDetail renders the Kubernetes metadata of one audit row.
//
// It is the manual-recovery surface: an operator reads `before` here and retypes
// that value into the console. There is deliberately no "revert" button — the spec
// is explicit that recovery is a deliberate human action against the object's
// current state, not a replay of a logged value that may since be stale.
function K8sAuditDetail({ log }: { log: AuditLog }) {
  const metadata = log.metadata ?? {}
  const isWrite = isKubernetesWriteAction(log.action)

  // Known keys in a fixed order, then anything unexpected, so the panel reads the
  // same way for every row and a new metadata key is still shown rather than
  // silently dropped.
  const orderedKeys = [
    ...k8sMetadataOrder.filter((key) => metadata[key] !== undefined),
    ...Object.keys(metadata).filter(
      (key) =>
        !k8sMetadataOrder.includes(key) && key !== "before" && key !== "after"
    ),
  ]

  const before = metadata["before"]
  const after = metadata["after"]

  return (
    <div className="bg-surface-recessed flex flex-col gap-3 rounded-md p-3">
      <dl className="grid gap-2 sm:grid-cols-2 lg:grid-cols-3">
        {orderedKeys.map((key) => (
          <div key={key} className="flex flex-col gap-0.5">
            <dt className="text-muted-foreground text-xs">
              {k8sMetadataLabels[key] ?? key}
            </dt>
            <dd className="font-mono text-xs break-all">
              {renderK8sMetadataValue(key, metadata[key])}
            </dd>
          </div>
        ))}
      </dl>

      {isWrite && (before !== undefined || after !== undefined) ? (
        <div className="flex flex-col gap-1.5">
          <span className="text-muted-foreground text-xs">
            修改前后值（按 before 手动恢复，不提供一键回滚）
          </span>
          <div className="flex flex-col gap-1.5 sm:flex-row sm:gap-3">
            <div className="flex min-w-0 flex-1 flex-col gap-0.5">
              <span className="text-muted-foreground text-xs">before</span>
              <code className="bg-destructive/10 rounded px-2 py-1 text-xs break-all whitespace-pre-wrap">
                {before || "—"}
              </code>
            </div>
            <div className="flex min-w-0 flex-1 flex-col gap-0.5">
              <span className="text-muted-foreground text-xs">after</span>
              <code className="rounded bg-emerald-500/10 px-2 py-1 text-xs break-all whitespace-pre-wrap">
                {after || "—"}
              </code>
            </div>
          </div>
        </div>
      ) : null}

      {metadata["result"] === "rejected" ? (
        <p className="text-destructive text-xs">
          该操作被拒绝（未写入集群）。{log.error ? `原因：${log.error}` : ""}
        </p>
      ) : null}
    </div>
  )
}

function AuditRow({ log }: { log: AuditLog }) {
  const [expanded, setExpanded] = useState(false)
  const k8s = isKubernetesLog(log)
  const hasMetadata = log.metadata && Object.keys(log.metadata).length > 0
  const canExpand = k8s && hasMetadata

  return (
    <>
      <TableRow className={canExpand ? "cursor-pointer" : undefined}>
        <TableCell className="text-muted-foreground text-sm whitespace-nowrap">
          {formatTime(log.occurred_at)}
        </TableCell>
        <TableCell>
          <div className="flex flex-col gap-1">
            <div className="flex flex-wrap items-center gap-1.5">
              <Badge variant="secondary">
                {sourceLabels[log.source] ?? log.source}
              </Badge>
              <code className="bg-muted rounded px-1.5 py-0.5 text-xs">
                {actionLabels[log.action] ?? log.action}
              </code>
              {k8s && isKubernetesWriteAction(log.action) ? (
                <Badge variant="outline" className="bg-amber-500/10">
                  写操作
                </Badge>
              ) : null}
            </div>
            {log.method && (
              <span className="text-muted-foreground text-xs">
                {log.method}
                {log.status_code ? ` ${log.status_code}` : ""}
              </span>
            )}
            {canExpand ? (
              <button
                type="button"
                onClick={() => setExpanded((current) => !current)}
                className="text-primary w-fit text-xs hover:underline"
              >
                {expanded ? "收起 Kubernetes 审计详情" : "展开 Kubernetes 审计详情"}
              </button>
            ) : null}
          </div>
        </TableCell>
        <TableCell>
          <ActorCell log={log} />
        </TableCell>
        <TableCell>
          <div className="flex flex-col gap-1">
            <span className="text-sm">
              {resourceTypeLabels[log.resource_type ?? ""] ??
                log.resource_type ??
                "-"}
            </span>
            {k8s ? (
              // The cluster id is the row's resource_id, but the namespace and
              // object name are what identify the target; both come from metadata
              // so the list is scannable without expanding.
              <span className="text-muted-foreground font-mono text-xs">
                {[
                  log.metadata?.["resource_kind"],
                  log.metadata?.["namespace"]
                    ? `${log.metadata["namespace"]}/${log.metadata["resource_name"] ?? ""}`
                    : log.metadata?.["resource_name"],
                ]
                  .filter(Boolean)
                  .join(" · ") || log.resource_id}
              </span>
            ) : log.resource_id ? (
              <code className="text-muted-foreground text-xs">{log.resource_id}</code>
            ) : null}
          </div>
        </TableCell>
        <TableCell>
          <div className="flex flex-col gap-1">
            <Badge
              variant={log.success ? "secondary" : "destructive"}
              className="w-fit"
            >
              {log.success ? "成功" : "失败"}
            </Badge>
            <span className="text-muted-foreground text-xs tabular-nums">
              {formatDuration(log.duration_ms)}
            </span>
          </div>
        </TableCell>
        <TableCell className="max-w-[360px]">
          <div className="flex flex-col gap-1">
            <span className="truncate font-mono text-xs">{log.path || "-"}</span>
            {log.error && (
              <span className="text-destructive line-clamp-2 text-xs">
                {log.error}
              </span>
            )}
            {(log.remote_ip || log.user_agent) && (
              <span className="text-muted-foreground truncate text-xs">
                {[log.remote_ip, log.user_agent].filter(Boolean).join(" · ")}
              </span>
            )}
          </div>
        </TableCell>
      </TableRow>
      {canExpand && expanded ? (
        <TableRow className="hover:bg-transparent">
          <TableCell colSpan={6} className="p-2">
            <K8sAuditDetail log={log} />
          </TableCell>
        </TableRow>
      ) : null}
    </>
  )
}

function ActorCell({ log }: { log: AuditLog }) {
  if (log.actor_email || log.actor_id) {
    return (
      <div className="flex flex-col gap-1">
        <span className="text-sm">{log.actor_email || log.actor_id}</span>
        {log.actor_id && log.actor_email && (
          <code className="text-muted-foreground text-xs">{log.actor_id}</code>
        )}
      </div>
    )
  }
  if (log.token_prefix) {
    return (
      <code className="bg-muted rounded px-1.5 py-0.5 text-xs">
        {log.token_prefix}…
      </code>
    )
  }
  return <span className="text-muted-foreground text-sm">-</span>
}

function buildQuery(filters: AuditFilters, pageToken: string): AuditLogQuery {
  return {
    page_size: 50,
    page_token: pageToken || undefined,
    source: filters.source === "all" ? undefined : filters.source,
    action: trimmed(filters.action),
    resource_type: trimmed(filters.resource_type),
    resource_id: trimmed(filters.resource_id),
    actor_email: trimmed(filters.actor_email),
    token_prefix: trimmed(filters.token_prefix),
    success:
      filters.success === "all" ? undefined : filters.success === "success",
    start_time: localDateTimeToISO(filters.start_time),
    end_time: localDateTimeToISO(filters.end_time),
  }
}

function trimmed(value: string): string | undefined {
  const next = value.trim()
  return next || undefined
}

function localDateTimeToISO(value: string): string | undefined {
  if (!value) return undefined
  const date = new Date(value)
  return Number.isNaN(date.getTime()) ? undefined : date.toISOString()
}
