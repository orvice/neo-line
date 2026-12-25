import { useQuery } from "@tanstack/react-query"
import { CircleAlert, Info, RefreshCw } from "lucide-react"

import { ApiError } from "@/lib/api"
import { kubernetesQueryKeys, listResourceEvents } from "@/lib/kubernetes-api"
import { eventTypeTone } from "@/lib/kubernetes-ui"
import { formatRelative, formatTime } from "@/lib/format"
import type { KubernetesKind } from "@/lib/types"
import { KubernetesToneBadge } from "@/components/kubernetes-status-badge"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table"

// KubernetesEvents lists the events the API server recorded against one object.
//
// The query names the object's uid as well as its kind and name, so the events of
// a deleted and recreated object with the same name are not mixed in.
export function KubernetesEvents({
  clusterId,
  kind,
  namespace,
  name,
  uid,
}: {
  clusterId: string
  kind: KubernetesKind
  namespace: string
  name: string
  uid: string
}) {
  const eventsQuery = useQuery({
    queryKey: kubernetesQueryKeys.events(clusterId, kind, namespace, name, uid),
    queryFn: () =>
      listResourceEvents({ clusterId, kind, namespace, name, uid }),
    // Events are append-only history; keeping them briefly cached avoids a
    // refetch on every render of a detail page.
    staleTime: 30_000,
  })

  const events = eventsQuery.data?.events ?? []
  // A cluster-scoped object's events live in whichever namespace reported them,
  // so the column only earns its width when the namespace actually varies.
  const showNamespace = events.some(
    (event) => event.namespace !== "" && event.namespace !== namespace
  )

  return (
    <Card>
      <CardHeader className="flex-row items-start justify-between gap-3">
        <div className="flex flex-col gap-1">
          <CardTitle>关联 Events</CardTitle>
          <p className="text-muted-foreground text-sm">
            按 involved object（kind + name + uid）匹配，最近时间倒序
          </p>
        </div>
        <Button
          variant="outline"
          size="icon"
          onClick={() => eventsQuery.refetch()}
          disabled={eventsQuery.isFetching}
          title="刷新 Events"
        >
          <RefreshCw className={eventsQuery.isFetching ? "animate-spin" : ""} />
        </Button>
      </CardHeader>
      <CardContent className="p-0">
        {eventsQuery.isLoading ? (
          <div className="text-muted-foreground p-6 text-sm">加载 Events…</div>
        ) : eventsQuery.isError ? (
          <div className="text-destructive p-6 text-sm">
            {eventsQuery.error instanceof ApiError
              ? eventsQuery.error.message
              : "加载 Events 失败"}
          </div>
        ) : events.length === 0 ? (
          <div className="text-muted-foreground flex flex-col items-center gap-2 p-8 text-center text-sm">
            <Info className="size-6 opacity-40" />
            <p>该资源暂无 Event</p>
            <p className="text-xs">
              没有 Event 不代表没有问题：Event 只保留有限时间（通常 1 小时）
            </p>
          </div>
        ) : (
          <div className="overflow-x-auto">
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead className="w-[92px]">类型</TableHead>
                  <TableHead className="min-w-[140px]">原因</TableHead>
                  <TableHead className="min-w-[280px]">消息</TableHead>
                  {showNamespace ? (
                    <TableHead className="min-w-[100px]">命名空间</TableHead>
                  ) : null}
                  <TableHead className="w-[70px] text-right">次数</TableHead>
                  <TableHead className="min-w-[120px]">最近发生</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {events.map((event, index) => (
                  <TableRow
                    key={`${event.involved_uid}-${event.reason}-${event.last_timestamp ?? index}`}
                  >
                    <TableCell>
                      <KubernetesToneBadge tone={eventTypeTone(event.type)}>
                        {event.type === "Warning" ? (
                          <CircleAlert className="size-3" />
                        ) : null}
                        {event.type || "Normal"}
                      </KubernetesToneBadge>
                    </TableCell>
                    <TableCell className="text-sm font-medium">
                      {event.reason || "—"}
                    </TableCell>
                    <TableCell className="max-w-[520px] text-sm whitespace-normal">
                      {event.message || "—"}
                      {event.reporting_component ? (
                        <div className="text-muted-foreground mt-1 text-xs">
                          来源：{event.reporting_component}
                        </div>
                      ) : null}
                    </TableCell>
                    {showNamespace ? (
                      <TableCell className="text-muted-foreground text-sm">
                        {event.namespace || "—"}
                      </TableCell>
                    ) : null}
                    <TableCell className="text-right text-sm tabular-nums">
                      {event.count}
                    </TableCell>
                    <TableCell
                      className="text-sm whitespace-nowrap"
                      title={formatTime(event.last_timestamp)}
                    >
                      {formatRelative(event.last_timestamp)}
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </div>
        )}
      </CardContent>
    </Card>
  )
}
