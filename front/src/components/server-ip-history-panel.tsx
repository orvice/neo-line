import { useState } from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import {
  AlertTriangle,
  Clock,
  Globe,
  Pencil,
  RefreshCw,
  Save,
  Trash2,
} from "lucide-react"
import { toast } from "sonner"

import { ApiError } from "@/lib/api"
import {
  IP_HISTORY_PAGE_SIZE,
  deleteServerIPTracker,
  getServerIPTracker,
  ipHistoryQueryKeys,
  listServerIPHistory,
  refreshServerIP,
  upsertServerIPTracker,
  type ChangeSourceValue,
  type ServerIPHistoryEntry,
  type ServerIPTracker,
} from "@/lib/ip-history-api"
import { formatRelative, formatTime, isZeroTime } from "@/lib/format"
import { ConfirmDialog } from "@/components/confirm-dialog"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Switch } from "@/components/ui/switch"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table"

// Sampling bounds enforced by the server. Keeping them here lets the form reject
// an out-of-range period before the round trip, with the same message.
const MIN_INTERVAL_SECONDS = 60
const MAX_INTERVAL_SECONDS = 86400
const DEFAULT_INTERVAL_SECONDS = 300

// hostLooksLikeIP mirrors the server's rejection of bare address literals so the
// form can explain the rule up front. The server stays authoritative.
function hostLooksLikeIP(host: string): boolean {
  const value = host.trim().replace(/^\[|\]$/g, "")
  if (value === "") return false
  if (/^\d{1,3}(\.\d{1,3}){3}$/.test(value)) return true
  return value.includes(":")
}

function healthLabel(tracker: ServerIPTracker): {
  text: string
  variant: "default" | "secondary" | "destructive" | "outline"
} {
  switch (tracker.health) {
    case "Healthy":
      return { text: "观测正常", variant: "default" }
    case "Error":
      return { text: "观测失败", variant: "destructive" }
    default:
      return { text: "尚未观测", variant: "outline" }
  }
}

// changeSourceLabel renders the recorded change source. Sampling carries no
// external evidence, so every sampled entry is "unknown"; a source this build
// does not know is also shown as unknown rather than guessed.
function changeSourceLabel(source: ChangeSourceValue): string {
  switch (source) {
    case "Unknown":
      return "未知"
    default:
      return "未知"
  }
}

function AddressList({ addresses, empty }: { addresses: string[]; empty: string }) {
  if (addresses.length === 0) {
    return <span className="text-muted-foreground text-sm">{empty}</span>
  }
  return (
    <div className="flex flex-col gap-1">
      {addresses.map((addr) => (
        <code key={addr} className="bg-muted w-fit rounded px-1.5 py-0.5 text-xs">
          {addr}
        </code>
      ))}
    </div>
  )
}

function AddressDelta({
  previous,
  current,
  family,
}: {
  previous: string[]
  current: string[]
  family: "IPv4" | "IPv6"
}) {
  // A family that never appears on either side is omitted entirely instead of
  // rendering an unlabelled dash, so a pure-IPv6 change does not lead with a
  // meaningless IPv4 row.
  if (previous.length === 0 && current.length === 0) {
    return null
  }
  return (
    <div className="flex flex-col gap-1 text-xs">
      <div className="flex flex-wrap items-center gap-1">
        <Badge variant="outline" className="text-[10px]">
          {family}
        </Badge>
        <span className="text-muted-foreground">变更前</span>
        {previous.length === 0 ? (
          <span className="text-muted-foreground">（无）</span>
        ) : (
          previous.map((addr) => (
            <code key={`p-${addr}`} className="bg-muted rounded px-1.5 py-0.5">
              {addr}
            </code>
          ))
        )}
      </div>
      <div className="flex flex-wrap items-center gap-1">
        <span className="text-muted-foreground">变更后</span>
        {current.length === 0 ? (
          <span className="text-muted-foreground">（无）</span>
        ) : (
          current.map((addr) => (
            <code key={`c-${addr}`} className="bg-muted rounded px-1.5 py-0.5">
              {addr}
            </code>
          ))
        )}
      </div>
    </div>
  )
}

function SummaryRow({ label, value }: { label: string; value: React.ReactNode }) {
  return (
    <div className="flex flex-col gap-0.5">
      <span className="text-muted-foreground text-xs">{label}</span>
      <span className="text-sm">{value}</span>
    </div>
  )
}

/**
 * ServerIPHistoryPanel tracks one Server's DDNS host and shows its observed
 * IPv4/IPv6 history.
 *
 * Everything shown here is a DNS observation. It is never the cloud provider's
 * actual address and it never rotates a server IP; the manual refresh only
 * re-runs the DNS lookup.
 *
 * The whole service is admin-only, so a non-admin caller renders a restricted
 * notice and issues no request at all.
 */
export function ServerIPHistoryPanel({
  serverId,
  defaultHost,
  isAdmin,
}: {
  serverId: string
  defaultHost?: string
  isAdmin: boolean
}) {
  if (!isAdmin) {
    return (
      <Card>
        <CardHeader>
          <CardTitle className="flex items-center gap-2 text-base">
            <Globe className="size-4" />
            公网 IP 追踪
          </CardTitle>
          <CardDescription>
            该面板仅管理员可见。公网 IP 观测与历史属于运维数据，不会出现在公开状态页。
          </CardDescription>
        </CardHeader>
      </Card>
    )
  }
  return (
    <ServerIPHistoryPanelInner serverId={serverId} defaultHost={defaultHost} />
  )
}

function ServerIPHistoryPanelInner({
  serverId,
  defaultHost,
}: {
  serverId: string
  defaultHost?: string
}) {
  const queryClient = useQueryClient()
  const [editing, setEditing] = useState(false)
  const [deleting, setDeleting] = useState(false)
  const [operationFilter, setOperationFilter] = useState("")
  // Paging state carries the filter it belongs to. A page token is only
  // meaningful under the filter that produced it, so switching the filter
  // simply stops matching and the first page is used, with no reset effect and
  // no render where a stale token is sent with a new filter.
  const [paging, setPaging] = useState<{
    filter: string
    token: string
    stack: string[]
  }>({ filter: "", token: "", stack: [] })
  const activeFilter = operationFilter.trim()
  const pageToken = paging.filter === activeFilter ? paging.token : ""
  const pageTokens = paging.filter === activeFilter ? paging.stack : []

  const [host, setHost] = useState("")
  const [enabled, setEnabled] = useState(true)
  const [intervalSeconds, setIntervalSeconds] = useState(
    String(DEFAULT_INTERVAL_SECONDS)
  )

  const trackerQuery = useQuery({
    queryKey: ipHistoryQueryKeys.tracker(serverId),
    queryFn: () => getServerIPTracker(serverId),
    enabled: Boolean(serverId),
  })
  const tracker = trackerQuery.data

  const historyQuery = useQuery({
    queryKey: ipHistoryQueryKeys.history(serverId, activeFilter, pageToken),
    queryFn: () =>
      listServerIPHistory({
        serverId,
        pageSize: IP_HISTORY_PAGE_SIZE,
        pageToken,
        operationId: activeFilter,
      }),
    enabled: Boolean(serverId),
  })
  const entries = historyQuery.data?.entries ?? []
  const nextPageToken = historyQuery.data?.next_page_token ?? ""

  const invalidate = () => {
    queryClient.invalidateQueries({
      queryKey: ipHistoryQueryKeys.tracker(serverId),
    })
    queryClient.invalidateQueries({
      queryKey: ["server-ip-history", serverId],
    })
  }

  const saveMutation = useMutation({
    mutationFn: () =>
      upsertServerIPTracker({
        serverId,
        ddnsHost: host.trim(),
        enabled,
        intervalSeconds: Number.parseInt(intervalSeconds, 10) || 0,
      }),
    onSuccess: () => {
      invalidate()
      setEditing(false)
      toast.success("追踪配置已保存")
    },
    onError: (err) => {
      toast.error(err instanceof ApiError ? err.message : "保存失败")
    },
  })

  const deleteMutation = useMutation({
    mutationFn: () => deleteServerIPTracker(serverId),
    onSuccess: () => {
      invalidate()
      setDeleting(false)
      setEditing(false)
      toast.success("已停止追踪该 Server")
    },
    onError: (err) => {
      toast.error(err instanceof ApiError ? err.message : "删除失败")
    },
  })

  // The refresh mutation never clears the displayed addresses on failure: a
  // failed lookup is a recorded observation carrying the previous values, and a
  // transport error leaves the last successful query result on screen.
  const refreshMutation = useMutation({
    mutationFn: () => refreshServerIP(serverId),
    onSuccess: (result) => {
      queryClient.setQueryData(
        ipHistoryQueryKeys.tracker(serverId),
        result.tracker
      )
      invalidate()
      if (result.tracker.health === "Error") {
        toast.error(
          `刷新失败：${result.tracker.last_error ?? "解析失败"}（最后有效地址已保留）`
        )
        return
      }
      toast.success(result.changed ? "观测已刷新，检测到地址变化" : "观测已刷新，地址未变化")
    },
    onError: (err) => {
      // Keep the previously observed addresses visible and say so explicitly.
      const message = err instanceof ApiError ? err.message : "刷新失败"
      toast.error(`${message}（最后有效地址仍为上次成功观测值）`)
      queryClient.invalidateQueries({
        queryKey: ipHistoryQueryKeys.tracker(serverId),
      })
    },
  })

  const startEditing = () => {
    setHost(tracker?.ddns_host ?? suggestHost(defaultHost) ?? "")
    setEnabled(tracker?.enabled ?? true)
    setIntervalSeconds(
      String(tracker?.interval_seconds || DEFAULT_INTERVAL_SECONDS)
    )
    setEditing(true)
  }

  const hostError = (() => {
    const value = host.trim()
    if (value === "") return "请输入 DDNS 主机名"
    if (hostLooksLikeIP(value)) return "DDNS 主机必须是域名，不能是 IP 地址"
    return undefined
  })()

  const intervalError = (() => {
    const parsed = Number.parseInt(intervalSeconds, 10)
    if (Number.isNaN(parsed)) return "请输入采样间隔"
    if (parsed < MIN_INTERVAL_SECONDS || parsed > MAX_INTERVAL_SECONDS) {
      return `采样间隔需在 ${MIN_INTERVAL_SECONDS}–${MAX_INTERVAL_SECONDS} 秒之间`
    }
    return undefined
  })()

  const health = tracker ? healthLabel(tracker) : undefined
  const hasLastValidAddresses = Boolean(
    tracker &&
      (tracker.ipv4_addresses.length > 0 || tracker.ipv6_addresses.length > 0)
  )

  return (
    <div className="flex flex-col gap-4">
      <Card>
        <CardHeader>
          <div className="flex flex-wrap items-start justify-between gap-2">
            <div>
              <CardTitle className="flex items-center gap-2 text-base">
                <Globe className="size-4" />
                公网 IP 追踪（DDNS 观测）
              </CardTitle>
              <CardDescription>
                仅记录 DNS 解析观测值，不代表云端实际公网地址。手动刷新只重新观测
                DNS，不触发换 IP。
              </CardDescription>
            </div>
            <div className="flex flex-wrap items-center gap-2">
              {tracker && (
                <Button
                  size="sm"
                  variant="outline"
                  onClick={() => refreshMutation.mutate()}
                  disabled={refreshMutation.isPending || !tracker.ddns_host}
                  title="立即重新观测该 DDNS 主机（不触发换 IP）"
                >
                  <RefreshCw
                    className={refreshMutation.isPending ? "animate-spin" : ""}
                  />
                  {refreshMutation.isPending ? "刷新中…" : "立即刷新观测"}
                </Button>
              )}
              <Button size="sm" onClick={startEditing} disabled={editing}>
                <Pencil />
                {tracker ? "编辑配置" : "配置追踪"}
              </Button>
            </div>
          </div>
        </CardHeader>
        <CardContent className="flex flex-col gap-4">
          {trackerQuery.isLoading ? (
            <div className="text-muted-foreground py-6 text-center text-sm">
              <RefreshCw className="mx-auto size-4 animate-spin" />
            </div>
          ) : trackerQuery.isError ? (
            <div className="text-destructive py-4 text-sm">
              {trackerQuery.error instanceof ApiError
                ? trackerQuery.error.message
                : "加载追踪配置失败"}
            </div>
          ) : !tracker && !editing ? (
            <div className="text-muted-foreground flex flex-col items-center gap-2 py-8 text-center">
              <Globe className="size-8 opacity-50" />
              尚未配置 DDNS 追踪。点击右上角「配置追踪」开始。
            </div>
          ) : editing ? (
            <form
              className="flex flex-col gap-3"
              onSubmit={(e) => {
                e.preventDefault()
                if (hostError) {
                  toast.error(hostError)
                  return
                }
                if (intervalError) {
                  toast.error(intervalError)
                  return
                }
                saveMutation.mutate()
              }}
            >
              <div className="flex flex-col gap-1.5">
                <Label htmlFor="ip-tracker-host">DDNS 主机名</Label>
                <Input
                  id="ip-tracker-host"
                  value={host}
                  onChange={(e) => setHost(e.target.value)}
                  placeholder="例如：home.example.com"
                  autoFocus
                />
                {hostError ? (
                  <span className="text-destructive text-xs">{hostError}</span>
                ) : (
                  <span className="text-muted-foreground text-xs">
                    必须是域名。纯 IPv4/IPv6 地址会被拒绝。
                  </span>
                )}
              </div>
              <div className="flex flex-col gap-1.5">
                <Label htmlFor="ip-tracker-interval">采样间隔（秒）</Label>
                <Input
                  id="ip-tracker-interval"
                  type="number"
                  min={MIN_INTERVAL_SECONDS}
                  max={MAX_INTERVAL_SECONDS}
                  value={intervalSeconds}
                  onChange={(e) => setIntervalSeconds(e.target.value)}
                />
                {intervalError ? (
                  <span className="text-destructive text-xs">{intervalError}</span>
                ) : (
                  <span className="text-muted-foreground text-xs">
                    {MIN_INTERVAL_SECONDS}–{MAX_INTERVAL_SECONDS} 秒，默认{" "}
                    {DEFAULT_INTERVAL_SECONDS} 秒；实际调度还会跟随 DNS TTL。
                  </span>
                )}
              </div>
              <div className="flex items-center gap-2">
                <Switch
                  id="ip-tracker-enabled"
                  checked={enabled}
                  onCheckedChange={setEnabled}
                />
                <Label htmlFor="ip-tracker-enabled" className="text-sm">
                  启用后台自动采样
                </Label>
              </div>
              <span className="text-muted-foreground text-xs">
                停用后仅保留手动刷新。修改主机名会清空该主机此前的观测地址。
              </span>
              <div className="flex flex-wrap items-center gap-2">
                <Button type="submit" size="sm" disabled={saveMutation.isPending}>
                  <Save />
                  {saveMutation.isPending ? "保存中…" : "保存"}
                </Button>
                <Button
                  type="button"
                  size="sm"
                  variant="outline"
                  onClick={() => setEditing(false)}
                  disabled={saveMutation.isPending}
                >
                  取消
                </Button>
                {tracker && (
                  <Button
                    type="button"
                    size="sm"
                    variant="ghost"
                    className="text-destructive"
                    onClick={() => setDeleting(true)}
                  >
                    <Trash2 />
                    停止追踪
                  </Button>
                )}
              </div>
            </form>
          ) : (
            tracker && (
              <div className="flex flex-col gap-4">
                <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
                  <SummaryRow
                    label="DDNS 主机"
                    value={
                      <code className="bg-muted rounded px-1.5 py-0.5 text-xs">
                        {tracker.ddns_host}
                      </code>
                    }
                  />
                  <SummaryRow
                    label="后台采样"
                    value={tracker.enabled ? "已启用" : "已停用"}
                  />
                  <SummaryRow
                    label="观测健康"
                    value={
                      health && <Badge variant={health.variant}>{health.text}</Badge>
                    }
                  />
                  <SummaryRow
                    label="连续失败"
                    value={`${tracker.consecutive_failures} 次`}
                  />
                </div>

                <div className="grid gap-3 sm:grid-cols-2">
                  <div className="rounded-md border p-3">
                    <div className="text-muted-foreground mb-1 text-xs">
                      最后有效 IPv4
                    </div>
                    <AddressList
                      addresses={tracker.ipv4_addresses}
                      empty="暂无有效观测"
                    />
                  </div>
                  <div className="rounded-md border p-3">
                    <div className="text-muted-foreground mb-1 text-xs">
                      最后有效 IPv6
                    </div>
                    <AddressList
                      addresses={tracker.ipv6_addresses}
                      empty="暂无有效观测"
                    />
                  </div>
                </div>

                {tracker.health === "Error" && (
                  <div className="border-destructive/40 bg-destructive/5 flex items-start gap-2 rounded-md border p-3 text-sm">
                    <AlertTriangle className="text-destructive mt-0.5 size-4 shrink-0" />
                    <div className="flex flex-col gap-0.5">
                      <span className="font-medium">最近一次观测失败</span>
                      <span className="text-muted-foreground text-xs">
                        {tracker.last_error || "未提供错误摘要"}
                        {hasLastValidAddresses
                          ? "。上方展示的仍是最后一次成功观测的地址，未被覆盖。"
                          : "。该主机尚未有过成功观测。"}
                      </span>
                    </div>
                  </div>
                )}

                <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
                  <SummaryRow
                    label="最近观测"
                    value={formatRelative(tracker.last_observed_at)}
                  />
                  <SummaryRow
                    label="最近成功"
                    value={formatRelative(tracker.last_success_at)}
                  />
                  <SummaryRow
                    label="观测 TTL"
                    value={
                      tracker.last_ttl_seconds > 0
                        ? `${tracker.last_ttl_seconds} 秒`
                        : "-"
                    }
                  />
                  <SummaryRow
                    label="下次采样"
                    value={
                      isZeroTime(tracker.next_sample_at)
                        ? "-"
                        : formatTime(tracker.next_sample_at)
                    }
                  />
                </div>
              </div>
            )
          )}
        </CardContent>
      </Card>

      <Card>
        <CardHeader>
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div>
              <CardTitle className="flex items-center gap-2 text-base">
                <Clock className="size-4" />
                观测历史
              </CardTitle>
              <CardDescription>
                仅在地址集合首次建立或实际变化时记录。重复采样不会追加记录，历史不可手工编辑。
              </CardDescription>
            </div>
            <div className="flex items-center gap-2">
              <Input
                className="h-8 w-52"
                placeholder="按 operation_id 过滤"
                value={operationFilter}
                onChange={(e) => setOperationFilter(e.target.value)}
              />
            </div>
          </div>
        </CardHeader>
        <CardContent className="px-0">
          {historyQuery.isLoading ? (
            <div className="text-muted-foreground p-6 text-center text-sm">
              <RefreshCw className="mx-auto size-4 animate-spin" />
            </div>
          ) : historyQuery.isError ? (
            <div className="text-destructive p-6 text-center text-sm">
              {historyQuery.error instanceof ApiError
                ? historyQuery.error.message
                : "加载历史失败"}
            </div>
          ) : entries.length === 0 ? (
            <div className="text-muted-foreground p-8 text-center text-sm">
              {activeFilter
                ? "该 operation_id 下暂无历史记录"
                : "暂无历史记录"}
            </div>
          ) : (
            <>
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>观测时间</TableHead>
                    <TableHead>地址变化</TableHead>
                    <TableHead>TTL</TableHead>
                    <TableHead>来源</TableHead>
                    <TableHead>operation_id</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {entries.map((entry: ServerIPHistoryEntry) => (
                    <TableRow key={entry.id}>
                      <TableCell className="text-muted-foreground align-top text-sm whitespace-nowrap">
                        {formatTime(entry.observed_at)}
                      </TableCell>
                      <TableCell className="align-top">
                        <div className="flex flex-col gap-2">
                          <AddressDelta
                            previous={entry.previous_ipv4}
                            current={entry.current_ipv4}
                            family="IPv4"
                          />
                          {(entry.previous_ipv6.length > 0 ||
                            entry.current_ipv6.length > 0) && (
                            <AddressDelta
                              previous={entry.previous_ipv6}
                              current={entry.current_ipv6}
                              family="IPv6"
                            />
                          )}
                        </div>
                      </TableCell>
                      <TableCell className="text-muted-foreground align-top text-sm">
                        {entry.ttl_seconds > 0 ? `${entry.ttl_seconds} 秒` : "-"}
                      </TableCell>
                      <TableCell className="align-top text-sm">
                        <Badge variant="outline">
                          {changeSourceLabel(entry.change_source)}
                        </Badge>
                      </TableCell>
                      <TableCell className="text-muted-foreground align-top text-xs">
                        {entry.operation_id ? (
                          <code className="bg-muted rounded px-1.5 py-0.5">
                            {entry.operation_id}
                          </code>
                        ) : (
                          "—"
                        )}
                      </TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
              <div className="flex items-center justify-between gap-2 px-6 py-3">
                <span className="text-muted-foreground text-xs">
                  本页 {entries.length} 条
                </span>
                <div className="flex items-center gap-2">
                  <Button
                    size="sm"
                    variant="outline"
                    disabled={pageTokens.length === 0}
                    onClick={() => {
                      const stack = pageTokens.slice(0, -1)
                      setPaging({
                        filter: activeFilter,
                        token: stack.length ? stack[stack.length - 1] : "",
                        stack,
                      })
                    }}
                  >
                    上一页
                  </Button>
                  <Button
                    size="sm"
                    variant="outline"
                    disabled={!nextPageToken}
                    onClick={() => {
                      if (!nextPageToken) return
                      const stack = [...pageTokens, nextPageToken]
                      setPaging({ filter: activeFilter, token: nextPageToken, stack })
                    }}
                  >
                    下一页
                  </Button>
                </div>
              </div>
            </>
          )}
        </CardContent>
      </Card>

      <ConfirmDialog
        open={deleting}
        onOpenChange={setDeleting}
        title="停止追踪该 Server"
        description="将删除该 Server 的 DDNS 追踪配置。已记录的历史会在保留期（默认 365 天）后过期。"
        confirmText="停止追踪"
        pending={deleteMutation.isPending}
        onConfirm={() => deleteMutation.mutate()}
      />
    </div>
  )
}

// suggestHost pre-fills a non-IP server.host as a convenience. An IP host is not
// a valid DDNS name, so it is left empty instead of pre-filling an error.
function suggestHost(host?: string): string | undefined {
  const value = host?.trim()
  if (!value || hostLooksLikeIP(value)) return undefined
  return value
}
