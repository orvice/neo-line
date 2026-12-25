import { useEffect, useMemo, useState } from "react"
import { useQuery } from "@tanstack/react-query"
import {
  ArrowDownToLine,
  CircleAlert,
  Clock,
  Copy,
  FileText,
  RefreshCw,
  ScrollText,
} from "lucide-react"
import { toast } from "sonner"

import { ApiError } from "@/lib/api"
import { getPodLogs, kubernetesQueryKeys } from "@/lib/kubernetes-api"
import { containerStateLabel, formatBytes } from "@/lib/kubernetes-ui"
import { formatTime } from "@/lib/format"
import type { KubernetesContainer } from "@/lib/types"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import { Label } from "@/components/ui/label"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select"
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs"

// The tail-line choices. They mirror the server's clamp (200 default, 2000 cap),
// so an operator can pick "everything the API allows" without guessing a number.
const tailLineOptions = [100, 200, 500, 1000, 2000]

// A previous-run read is refused with a sentinel whose text explains why. Two
// phrasings reach here: this feature's own sentinel ("has no previous run to
// read") and the API server's ("previous terminated container ... not found",
// which happens when the termination status was reaped but the restart count
// remains). Both are the same fact, so both map to the same hint. The caller only
// applies this when a previous read was actually requested, so matching the word
// "previous" is not over-broad here.
function isNoPreviousRunError(message: string): boolean {
  return /previous/i.test(message)
}

function ContainerStateBadge({ container }: { container: KubernetesContainer }) {
  const tone = container.ready
    ? "text-emerald-700 dark:text-emerald-400"
    : container.state === "waiting"
      ? "text-amber-700 dark:text-amber-400"
      : "text-red-700 dark:text-red-400"
  return (
    <span className={`text-xs ${tone}`}>
      {containerStateLabel(container.state, container.reason)}
    </span>
  )
}

// KubernetesPodLogViewer reads one container's log.
//
// Every input that changes what the server returns (cluster, namespace, pod,
// container, current/previous, tail lines) is part of the query key, so switching
// any of them fetches that exact log instead of showing a neighbour's cached
// text. The viewer never polls: a log is read when asked for, because a crashing
// container's log can be large and an operator wants a stable page to read.
export function KubernetesPodLogViewer({
  clusterId,
  namespace,
  podName,
  containers,
  initContainers,
}: {
  clusterId: string
  namespace: string
  podName: string
  containers: KubernetesContainer[]
  initContainers: KubernetesContainer[]
}) {
  // Init containers run before the app containers and cannot be read as "current"
  // logs once the pod is running, so they are only offered when there is nothing
  // else to read (a pod stuck initialising is exactly the case an operator needs).
  const readable = useMemo(() => {
    if (containers.length > 0) return containers
    return initContainers
  }, [containers, initContainers])

  const [container, setContainer] = useState(readable[0]?.name ?? "")
  const [previous, setPrevious] = useState(false)
  const [tailLines, setTailLines] = useState(200)

  // A pod that is replaced or navigated to a sibling changes the container list;
  // keeping the old name would request a container that no longer exists.
  useEffect(() => {
    if (readable.length === 0) {
      if (container !== "") setContainer("")
      return
    }
    if (!readable.some((entry) => entry.name === container)) {
      setContainer(readable[0].name)
    }
  }, [readable, container])

  const selected = readable.find((entry) => entry.name === container)
  // A container that never restarted has no previous run; the server refuses the
  // read, so the switch says why before the request is even made.
  const previousAvailable = (selected?.restart_count ?? 0) > 0

  // The requested mode is clamped rather than trusted: an effect that resets the
  // switch runs after render, so a render would otherwise still fire the read the
  // server is guaranteed to refuse. Deriving the effective value means the request
  // never leaves with a mode the container cannot satisfy.
  const effectivePrevious = previous && previousAvailable

  // Turning the previous switch on for a container that has none would produce a
  // guaranteed error; reset it when the container changes.
  useEffect(() => {
    if (previous && !previousAvailable) setPrevious(false)
  }, [previous, previousAvailable])

  const logsQuery = useQuery({
    queryKey: kubernetesQueryKeys.podLogs(
      clusterId,
      namespace,
      podName,
      container,
      effectivePrevious,
      tailLines
    ),
    queryFn: () =>
      getPodLogs({
        clusterId,
        namespace,
        podName,
        container,
        previous: effectivePrevious,
        tailLines,
      }),
    enabled: container !== "",
  })

  const logs = logsQuery.data
  const errorMessage =
    logsQuery.error instanceof ApiError
      ? logsQuery.error.message
      : logsQuery.isError
        ? "读取日志失败"
        : ""
  // A previous-run read the UI allowed but the cluster still refused (a restart
  // count with the termination status reaped) lands here.
  const noPreviousRun = effectivePrevious && isNoPreviousRunError(errorMessage)

  async function copyLog() {
    if (!logs?.content) return
    try {
      await navigator.clipboard.writeText(logs.content)
      toast.success("日志已复制到剪贴板")
    } catch {
      toast.error("复制失败，请手动选择日志内容")
    }
  }

  if (readable.length === 0) {
    return (
      <Card>
        <CardHeader>
          <CardTitle>容器日志</CardTitle>
        </CardHeader>
        <CardContent>
          <div className="text-muted-foreground flex flex-col items-center gap-2 py-8 text-center text-sm">
            <FileText className="size-6 opacity-40" />
            <p>该 Pod 没有可读取的容器</p>
          </div>
        </CardContent>
      </Card>
    )
  }

  return (
    <Card>
      <CardHeader className="gap-3">
        <div className="flex flex-wrap items-start justify-between gap-3">
          <div className="flex flex-col gap-1">
            <CardTitle>容器日志</CardTitle>
            <p className="text-muted-foreground text-sm">
              选择容器与运行实例；「上一次运行」用于排查 CrashLoopBackOff
            </p>
          </div>
          <div className="flex items-center gap-2">
            <Button
              variant="outline"
              size="sm"
              onClick={copyLog}
              disabled={!logs?.content}
              title="复制当前日志内容"
            >
              <Copy className="size-4" />
              复制
            </Button>
            <Button
              variant="outline"
              size="sm"
              onClick={() => logsQuery.refetch()}
              disabled={logsQuery.isFetching}
              title="重新读取日志"
            >
              <RefreshCw
                className={logsQuery.isFetching ? "size-4 animate-spin" : "size-4"}
              />
              刷新
            </Button>
          </div>
        </div>

        <div className="flex flex-wrap items-end gap-4">
          <div className="flex min-w-[200px] flex-col gap-1.5">
            <Label htmlFor="k8s-log-container">容器</Label>
            <Select value={container} onValueChange={setContainer}>
              <SelectTrigger id="k8s-log-container" className="w-full">
                <SelectValue placeholder="选择容器" />
              </SelectTrigger>
              <SelectContent>
                {readable.map((entry) => (
                  <SelectItem key={entry.name} value={entry.name}>
                    {entry.name}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
            {selected ? <ContainerStateBadge container={selected} /> : null}
          </div>

          <div className="flex flex-col gap-1.5">
            <Label>运行实例</Label>
            <Tabs
              value={previous ? "previous" : "current"}
              onValueChange={(value) => setPrevious(value === "previous")}
            >
              <TabsList>
                <TabsTrigger value="current">当前运行</TabsTrigger>
                <TabsTrigger
                  value="previous"
                  disabled={!previousAvailable}
                  title={
                    previousAvailable
                      ? "读取上一次已终止运行的日志"
                      : "该容器尚未重启，没有上一次运行日志"
                  }
                >
                  上一次运行
                </TabsTrigger>
              </TabsList>
            </Tabs>
          </div>

          <div className="flex flex-col gap-1.5">
            <Label htmlFor="k8s-log-tail">行数</Label>
            <Select
              value={String(tailLines)}
              onValueChange={(value) => setTailLines(Number(value))}
            >
              <SelectTrigger id="k8s-log-tail" className="w-[120px]">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {tailLineOptions.map((option) => (
                  <SelectItem key={option} value={String(option)}>
                    最近 {option} 行
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
        </div>
      </CardHeader>

      <CardContent className="flex flex-col gap-3">
        {!previousAvailable && selected ? (
          <div className="text-muted-foreground flex items-start gap-2 rounded-md bg-muted px-3 py-2 text-sm">
            <CircleAlert className="mt-0.5 size-4 shrink-0" />
            <span>
              容器 <span className="font-mono">{selected.name}</span> 尚未重启（
              restart_count = {selected.restart_count}），因此没有上一次运行日志。
            </span>
          </div>
        ) : null}

        <div className="text-muted-foreground flex flex-wrap items-center gap-x-4 gap-y-1 text-xs">
          <span className="inline-flex items-center gap-1">
            <ScrollText className="size-3.5" />
            {logs ? `${logs.line_count} 行` : "—"}
          </span>
          <span className="inline-flex items-center gap-1">
            <ArrowDownToLine className="size-3.5" />
            {logs ? formatBytes(logs.byte_size) : "—"}
          </span>
          {logsQuery.dataUpdatedAt ? (
            <span className="inline-flex items-center gap-1">
              <Clock className="size-3.5" />
              读取于 {formatTime(new Date(logsQuery.dataUpdatedAt).toISOString())}
            </span>
          ) : null}
          {logs?.truncated ? (
            <Badge variant="outline" className="gap-1">
              <CircleAlert className="size-3" />
              已截断：服务端上限 1 MiB
            </Badge>
          ) : null}
        </div>

        {logs?.truncated ? (
          <div className="rounded-md bg-amber-500/10 px-3 py-2 text-sm text-amber-700 dark:text-amber-400">
            日志达到服务端 1 MiB 上限，只显示前 1 MiB。需要更早的内容时请减少行数或改用
            <span className="font-mono"> since_seconds </span>
            窗口（需在 MCP / API 侧指定）。
          </div>
        ) : null}

        {logsQuery.isLoading ? (
          <div className="text-muted-foreground rounded-md bg-surface-recessed p-6 text-center text-sm">
            读取日志…
          </div>
        ) : logsQuery.isError ? (
          noPreviousRun ? (
            <div className="flex flex-col gap-2 rounded-md bg-amber-500/10 px-3 py-3 text-sm text-amber-700 dark:text-amber-400">
              <div className="flex items-center gap-2 font-medium">
                <CircleAlert className="size-4" />
                没有上一次运行日志
              </div>
              <p className="text-xs">
                该容器没有已终止的上一次运行可读，因此无法查看 previous 日志。服务端原文：
                <span className="font-mono"> {errorMessage}</span>
              </p>
            </div>
          ) : (
            <div className="text-destructive rounded-md bg-destructive/10 px-3 py-3 text-sm">
              {errorMessage}
            </div>
          )
        ) : logs && logs.content ? (
          <pre className="max-h-[520px] overflow-auto rounded-md bg-surface-recessed p-3 font-mono text-xs leading-relaxed whitespace-pre-wrap">
            {logs.content}
          </pre>
        ) : (
          <div className="text-muted-foreground rounded-md bg-surface-recessed p-6 text-center text-sm">
            该容器暂无日志输出
          </div>
        )}
      </CardContent>
    </Card>
  )
}
