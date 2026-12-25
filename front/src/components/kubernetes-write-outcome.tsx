import { useQuery } from "@tanstack/react-query"
import {
  CheckCircle2,
  CircleAlert,
  Clock,
  RefreshCw,
  RotateCw,
} from "lucide-react"

import { ApiError } from "@/lib/api"
import {
  getResource,
  isKubernetesVersionConflict,
  kubernetesQueryKeys,
} from "@/lib/kubernetes-api"
import {
  shouldPollRollout,
  workloadRolloutViewFromDetail,
} from "@/lib/kubernetes-write"
import { formatTime } from "@/lib/format"
import { rolloutLabel } from "@/lib/kubernetes-ui"
import type {
  KubernetesKind,
  KubernetesResource,
  KubernetesWriteResult,
} from "@/lib/types"
import { KubernetesStatusBadge } from "@/components/kubernetes-status-badge"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"

// workloadRolloutView derives the polling view from a detail response.
//
// A read detail carries generation on the summary but not observed_generation, so
// the polling decision uses the rollout_status the server already derived from the
// replica counters. That is the honest signal available: "complete" means the
// counters say so, and any other value means the rollout is still moving.
function workloadRolloutView(
  resource: KubernetesResource | undefined
) {
  return workloadRolloutViewFromDetail(resource)
}

// KubernetesWriteOutcomePanel renders a completed write in two explicit layers:
// what the API server accepted, and what the object looks like right now.
//
// The split is the whole point of the response contract. A merged view would let
// an operator read "updated" and assume the rollout finished; these two panels make
// it obvious that acceptance is instant and convergence is not.
export function KubernetesWriteOutcomePanel({
  clusterId,
  kind,
  namespace,
  name,
  result,
  conflict: conflictProp,
  onReload,
}: {
  clusterId: string
  kind: KubernetesKind
  namespace: string
  name: string
  // result is absent when the write itself was refused, which is the conflict case.
  result?: KubernetesWriteResult
  // conflict is set when the write was refused for a stale resource_version. It
  // renders the same ConflictNotice a failed read-back does, so a write conflict and
  // a read conflict look identical to the operator: explain, offer reload, never
  // retry.
  conflict?: boolean
  // onReload discards the write result and refetches the object, which is how the
  // operator gets a fresh resource_version to try again with.
  onReload: () => void
}) {
  const outcome = result?.outcome
  const namespaced = namespace !== ""

  // The read-back query uses the detail page's exact key, so it updates that
  // page's cache instead of creating a parallel truth.
  //
  // It is disabled unless there is an accepted outcome. In a pure conflict state
  // (conflict && !outcome) nothing was written, so there is nothing to read back —
  // and fetching would be actively harmful: the detail page's cache would refresh,
  // its resource_version would move, and the mutation form would overwrite the
  // operator's draft before they chose to abandon it. The ConflictNotice's reload
  // button is the only path that refreshes, which is what makes "the operator
  // decides when to discard the draft" true rather than aspirational.
  const liveQuery = useQuery({
    queryKey: kubernetesQueryKeys.resource(clusterId, kind, namespace, name),
    queryFn: () =>
      getResource({
        clusterId,
        kind,
        namespace: namespaced ? namespace : undefined,
        name,
      }),
    enabled: Boolean(outcome),
    refetchInterval: (query) =>
      shouldPollRollout(workloadRolloutView(query.state.data)) ? 4000 : false,
  })

  const live: KubernetesResource | undefined = liveQuery.data ?? outcome?.object
  const liveWorkload = live?.workload
  const liveRollout = workloadRolloutView(live)
  const conflict = Boolean(conflictProp) || isKubernetesVersionConflict(liveQuery.error)

  // A write refused for a stale version never produced an outcome, so there is no
  // "accepted" layer to show. Rendering only the conflict notice is the honest
  // shape: the change did not happen, and the one offered next step is reload.
  if (conflict && !outcome) {
    return (
      <Card>
        <CardHeader className="flex-col items-start gap-1">
          <CardTitle>本次变更未写入</CardTitle>
          <p className="text-muted-foreground text-sm">
            资源已被其他操作修改，提交的 resource_version 已过期。
          </p>
        </CardHeader>
        <CardContent>
          <ConflictNotice onReload={onReload} />
        </CardContent>
      </Card>
    )
  }

  // Without an outcome and without a conflict there is nothing to report.
  if (!outcome) return null

  return (
    <div className="flex flex-col gap-4">
      {/* Layer 1: what the API accepted. */}
      <Card>
        <CardHeader className="flex-row items-start justify-between gap-3">
          <div className="flex flex-col gap-1">
            <CardTitle className="flex items-center gap-2">
              <CheckCircle2 className="size-4 text-emerald-600 dark:text-emerald-400" />
              API 已受理
            </CardTitle>
            <p className="text-muted-foreground text-sm">
              写入已被 API Server 接受。这不代表 rollout 已完成，也不代表流量已切换。
            </p>
          </div>
          <Button
            variant="outline"
            size="icon"
            onClick={onReload}
            title="重新加载最新状态"
          >
            <RotateCw className="size-4" />
          </Button>
        </CardHeader>
        <CardContent className="flex flex-col gap-3">
          <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
            <Stat label="受理结果" value={outcome.accepted ? "已受理" : "未受理"} />
            <Stat label="resourceVersion" value={outcome.resource_version} mono />
            <Stat label="generation" value={String(outcome.generation)} />
            <Stat
              label="observedGeneration"
              value={String(outcome.observed_generation)}
            />
          </div>
          {outcome.note ? (
            <p className="text-muted-foreground bg-muted rounded-md px-3 py-2 text-xs">
              {outcome.note}
            </p>
          ) : null}
          {result && result.changes.length > 0 ? (
            <div className="flex flex-col gap-1">
              <span className="text-muted-foreground text-xs">
                服务端记录的字段变更
              </span>
              <div className="flex flex-col divide-y rounded-md border">
                {result.changes.map((change) => (
                  <div key={change.field} className="px-3 py-2 text-xs">
                    <code className="font-medium break-all">{change.field}</code>
                    <div className="text-muted-foreground mt-1 flex flex-col gap-0.5 font-mono">
                      <span className="break-all">{change.before || "—"}</span>
                      <span className="text-emerald-700 break-all dark:text-emerald-400">
                        → {change.after || "—"}
                      </span>
                    </div>
                  </div>
                ))}
              </div>
            </div>
          ) : null}
        </CardContent>
      </Card>

      {/* Layer 2: the object as it is now, read back independently. */}
      <Card>
        <CardHeader className="flex-row items-start justify-between gap-3">
          <div className="flex flex-col gap-1">
            <CardTitle className="flex items-center gap-2">
              <Clock className="size-4" />
              回读的当前状态
            </CardTitle>
            <p className="text-muted-foreground text-sm">
              {liveWorkload
                ? "副本与 rollout 进度取自回读；流量是否生效请自行验证。"
                : "已保存的路由与 TLS 取自回读；流量是否生效请自行验证。"}
            </p>
          </div>
          <Button
            variant="outline"
            size="icon"
            onClick={() => liveQuery.refetch()}
            disabled={liveQuery.isFetching}
            title="立即回读"
          >
            <RefreshCw
              className={liveQuery.isFetching ? "size-4 animate-spin" : "size-4"}
            />
          </Button>
        </CardHeader>
        <CardContent className="flex flex-col gap-3">
          {conflict ? (
            <ConflictNotice onReload={onReload} />
          ) : liveQuery.isError ? (
            <div className="text-destructive flex flex-col gap-1 text-sm">
              <span className="flex items-center gap-1.5">
                <CircleAlert className="size-4" />
                回读失败
              </span>
              <span className="text-xs">
                {liveQuery.error instanceof ApiError
                  ? liveQuery.error.message
                  : "请稍后重试"}
              </span>
            </div>
          ) : liveWorkload && liveRollout ? (
            <>
              <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
                <Stat
                  label="副本进度"
                  value={`${liveRollout.readyReplicas}/${liveRollout.desiredReplicas} ready`}
                />
                <Stat
                  label="Rollout 状态"
                  value={rolloutLabel(liveWorkload.rollout_status)}
                />
                <Stat
                  label="当前镜像"
                  value={
                    liveWorkload.containers
                      .map((container) => `${container.name}: ${container.image}`)
                      .join("；") || "—"
                  }
                  mono
                />
                <Stat
                  label="回读时间"
                  value={
                    liveQuery.dataUpdatedAt
                      ? formatTime(new Date(liveQuery.dataUpdatedAt).toISOString())
                      : "—"
                  }
                />
              </div>
              <div className="flex flex-wrap items-center gap-2">
                <span className="text-muted-foreground text-xs">对象状态</span>
                <KubernetesStatusBadge status={live?.summary.status ?? ""} />
                {shouldPollRollout(liveRollout) ? (
                  <span className="text-muted-foreground text-xs">
                    rollout 进行中，每 4 秒自动回读；完成后停止
                  </span>
                ) : (
                  <span className="text-muted-foreground text-xs">rollout 已收敛</span>
                )}
              </div>
            </>
          ) : live?.ingress ? (
            <div className="flex flex-col gap-2">
              <div className="grid gap-3 sm:grid-cols-2">
                <Stat
                  label="IngressClass"
                  value={live.ingress.ingress_class_name || "—"}
                />
                <Stat
                  label="LoadBalancer"
                  value={live.ingress.load_balancer_ingress.join(", ") || "—"}
                  mono
                />
              </div>
              <div className="flex flex-col gap-1">
                <span className="text-muted-foreground text-xs">
                  已保存的路由与 TLS
                </span>
                <pre className="bg-surface-recessed overflow-x-auto rounded-md p-3 font-mono text-xs whitespace-pre-wrap">
                  {renderStoredRoute(live.ingress)}
                </pre>
              </div>
            </div>
          ) : (
            <p className="text-muted-foreground text-sm">回读结果为空</p>
          )}
          <p className="text-muted-foreground text-xs">
            本接口不声明流量已切换；请操作者自行验证。
          </p>
        </CardContent>
      </Card>
    </div>
  )
}

// renderStoredRoute renders the Ingress routing the cluster actually saved, using
// the same line shape as the confirmation dialog so the two can be compared
// directly.
function renderStoredRoute(
  ingress: NonNullable<KubernetesResource["ingress"]>
): string {
  const lines: string[] = []
  for (const rule of ingress.rules) {
    if (rule.paths.length === 0) {
      lines.push(`${rule.host || "*"}  （无 path）`)
      continue
    }
    for (const path of rule.paths) {
      const backend = path.backend
        ? `${path.backend.service_name}:${path.backend.service_port_name || path.backend.service_port || "?"}`
        : "（无后端）"
      lines.push(
        `${rule.host || "*"}${path.path || "/"} ${path.path_type} → ${backend}`
      )
    }
  }
  for (const block of ingress.tls) {
    lines.push(
      `TLS ${block.hosts.join(",") || "（无 host）"} → ${block.secret_name || "（无 secretName）"}`
    )
  }
  return lines.join("\n")
}

// ConflictNotice is the deliberate dead end for a concurrent change: it explains
// what happened and offers only "reload", never "retry". A retry would resubmit the
// same stale version, or a silently refreshed one that discards the other
// operator's change.
export function ConflictNotice({ onReload }: { onReload: () => void }) {
  return (
    <div className="flex flex-col gap-2 rounded-md bg-amber-500/10 px-3 py-3 text-sm text-amber-700 dark:text-amber-400">
      <span className="flex items-center gap-1.5 font-medium">
        <CircleAlert className="size-4" />
        资源已被其他操作修改
      </span>
      <p className="text-xs">
        提交时携带的 resource_version 已过期，本次变更<strong>未</strong>写入。为避免覆盖他人的修改，请重新加载最新状态后再决定是否提交。
      </p>
      <div>
        <Button variant="outline" size="sm" onClick={onReload}>
          <RefreshCw className="size-4" />
          重新加载最新状态
        </Button>
      </div>
    </div>
  )
}

function Stat({
  label,
  value,
  mono = false,
}: {
  label: string
  value: string
  mono?: boolean
}) {
  return (
    <div className="flex flex-col gap-1">
      <span className="text-muted-foreground text-xs">{label}</span>
      <span className={mono ? "font-mono text-sm break-all" : "text-sm break-all"}>
        {value || "—"}
      </span>
    </div>
  )
}
