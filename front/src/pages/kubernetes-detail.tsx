import { Link, Navigate, useParams, useSearchParams } from "react-router-dom"
import { useQuery } from "@tanstack/react-query"
import {
  ArrowLeft,
  ChevronRight,
  LoaderCircle,
  RefreshCw,
} from "lucide-react"

import { ApiError } from "@/lib/api"
import { useAuth } from "@/lib/auth"
import {
  kubernetesKindMeta,
  kubernetesPaths,
  isKubernetesKind,
  rolloutLabel,
} from "@/lib/kubernetes-ui"
import {
  getResource,
  kubernetesQueryKeys,
  listClusters,
} from "@/lib/kubernetes-api"
import { canWriteKubernetes } from "@/lib/kubernetes-write"
import { formatTime } from "@/lib/format"
import type {
  KubernetesContainer,
  KubernetesKind,
  KubernetesResource,
  KubernetesResourceSummary,
} from "@/lib/types"
import { KubernetesClusterBar } from "@/components/kubernetes-cluster-bar"
import { KubernetesEvents } from "@/components/kubernetes-events"
import { KubernetesIngressMutations } from "@/components/kubernetes-ingress-mutations"
import { KubernetesPodLogViewer } from "@/components/kubernetes-pod-logs"
import { KubernetesStatusBadge } from "@/components/kubernetes-status-badge"
import { KubernetesWorkloadMutations } from "@/components/kubernetes-workload-mutations"
import { Badge } from "@/components/ui/badge"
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

// Field is the label/value pair every detail block is built from. A shared row
// primitive keeps ten kind-specific panels visually identical, so an operator
// reads the same layout whichever resource they land on.
function Field({
  label,
  children,
  mono = false,
}: {
  label: string
  children: React.ReactNode
  mono?: boolean
}) {
  // An empty string or a missing value shows an em dash; 0 does not. Testing for
  // falsiness here would turn "desired replicas 0" into "—", which is exactly the
  // scaled-to-zero state an operator is looking for.
  const empty = children === "" || children === null || children === undefined
  return (
    <div className="flex flex-col gap-1">
      <dt className="text-muted-foreground text-xs">{label}</dt>
      <dd className={mono ? "font-mono text-sm break-all" : "text-sm"}>
        {empty ? "—" : children}
      </dd>
    </div>
  )
}

function FieldGrid({ children }: { children: React.ReactNode }) {
  return <dl className="grid gap-4 sm:grid-cols-2 lg:grid-cols-4">{children}</dl>
}

function containerRows(containers: KubernetesContainer[]) {
  return containers.map((container) => (
    <TableRow key={container.name}>
      <TableCell className="font-mono text-sm">{container.name}</TableCell>
      <TableCell className="max-w-[320px] truncate font-mono text-xs" title={container.image}>
        {container.image}
      </TableCell>
      <TableCell>
        <Badge variant={container.ready ? "default" : "outline"}>
          {container.ready ? "就绪" : "未就绪"}
        </Badge>
      </TableCell>
      <TableCell className="text-sm">{container.state || "—"}</TableCell>
      <TableCell className="text-sm">{container.reason || "—"}</TableCell>
      <TableCell className="text-right text-sm tabular-nums">
        {container.restart_count}
      </TableCell>
    </TableRow>
  ))
}

function ContainersTable({
  containers,
  title,
}: {
  containers: KubernetesContainer[]
  title: string
}) {
  if (containers.length === 0) return null
  return (
    <div className="flex flex-col gap-2">
      <h3 className="text-sm font-medium">{title}</h3>
      <div className="overflow-x-auto">
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead className="min-w-[140px]">容器</TableHead>
              <TableHead className="min-w-[240px]">镜像</TableHead>
              <TableHead className="w-[80px]">就绪</TableHead>
              <TableHead className="w-[100px]">状态</TableHead>
              <TableHead className="min-w-[140px]">原因</TableHead>
              <TableHead className="w-[70px] text-right">重启</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>{containerRows(containers)}</TableBody>
        </Table>
      </div>
    </div>
  )
}

// RelatedPods is the workload → pod drill-down. Each row links straight into the
// pod detail, which is the path an operator takes when a workload is unhealthy.
function RelatedPods({
  clusterId,
  pods,
}: {
  clusterId: string
  pods: KubernetesResourceSummary[]
}) {
  return (
    <div className="flex flex-col gap-2">
      <h3 className="text-sm font-medium">关联 Pod（{pods.length}）</h3>
      {pods.length === 0 ? (
        <p className="text-muted-foreground text-sm">
          未解析到关联 Pod。可能尚未创建副本，或该工作负载的 selector 不匹配任何 Pod。
        </p>
      ) : (
        <div className="overflow-x-auto">
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead className="min-w-[220px]">Pod</TableHead>
                <TableHead className="min-w-[140px]">状态</TableHead>
                <TableHead className="min-w-[120px]">节点</TableHead>
                <TableHead className="w-[80px]" />
              </TableRow>
            </TableHeader>
            <TableBody>
              {pods.map((pod) => (
                <TableRow key={pod.uid || pod.name}>
                  <TableCell>
                    <Link
                      to={kubernetesPaths.detail(
                        clusterId,
                        "Pod",
                        pod.name,
                        pod.namespace
                      )}
                      className="hover:text-primary font-mono text-sm"
                    >
                      {pod.name}
                    </Link>
                  </TableCell>
                  <TableCell>
                    <KubernetesStatusBadge status={pod.status} />
                  </TableCell>
                  <TableCell className="text-muted-foreground text-sm">
                    {pod.node_name || "—"}
                  </TableCell>
                  <TableCell className="text-right">
                    <Button asChild variant="ghost" size="sm">
                      <Link
                        to={kubernetesPaths.detail(
                          clusterId,
                          "Pod",
                          pod.name,
                          pod.namespace
                        )}
                      >
                        查看 Pod
                        <ChevronRight className="size-3.5" />
                      </Link>
                    </Button>
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </div>
      )}
    </div>
  )
}

function WorkloadPanel({
  clusterId,
  resource,
}: {
  clusterId: string
  resource: KubernetesResource
}) {
  const workload = resource.workload
  if (!workload) return null
  return (
    <div className="flex flex-col gap-5">
      <FieldGrid>
        <Field label="期望副本">{workload.desired_replicas}</Field>
        <Field label="就绪副本">{workload.ready_replicas}</Field>
        <Field label="可用副本">{workload.available_replicas}</Field>
        <Field label="已更新副本">{workload.updated_replicas}</Field>
        <Field label="更新策略">{workload.strategy || "—"}</Field>
        <Field label="Rollout 状态">{rolloutLabel(workload.rollout_status)}</Field>
        <Field label="Selector" mono>
          {workload.selector || "—"}
        </Field>
        <Field label="Generation">{resource.summary.generation}</Field>
      </FieldGrid>
      <ContainersTable containers={workload.containers} title="容器" />
      <RelatedPods clusterId={clusterId} pods={resource.related_pods} />
    </div>
  )
}

function PodPanel({
  clusterId,
  resource,
}: {
  clusterId: string
  resource: KubernetesResource
}) {
  const pod = resource.pod
  if (!pod) return null
  return (
    <div className="flex flex-col gap-5">
      <FieldGrid>
        <Field label="Phase">{pod.phase || "—"}</Field>
        <Field label="节点" mono>
          {pod.node_name || "—"}
        </Field>
        <Field label="Pod IP" mono>
          {pod.pod_ip || "—"}
        </Field>
        <Field label="Host IP" mono>
          {pod.host_ip || "—"}
        </Field>
        <Field label="QoS">{pod.qos_class || "—"}</Field>
        <Field label="重启次数">{pod.restart_count}</Field>
        <Field label="Owner">
          {pod.owner_kind ? `${pod.owner_kind} / ${pod.owner_name}` : "—"}
        </Field>
        <Field label="命名空间" mono>
          {resource.summary.namespace || "—"}
        </Field>
      </FieldGrid>

      <ContainersTable containers={pod.containers} title="容器" />
      <ContainersTable containers={pod.init_containers} title="Init 容器" />

      {pod.conditions.length > 0 ? (
        <div className="flex flex-col gap-2">
          <h3 className="text-sm font-medium">Conditions</h3>
          <div className="overflow-x-auto">
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead className="min-w-[140px]">类型</TableHead>
                  <TableHead className="w-[80px]">状态</TableHead>
                  <TableHead className="min-w-[140px]">原因</TableHead>
                  <TableHead className="min-w-[220px]">消息</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {pod.conditions.map((condition) => (
                  <TableRow key={condition.type}>
                    <TableCell className="font-mono text-sm">
                      {condition.type}
                    </TableCell>
                    <TableCell>
                      <Badge
                        variant={
                          condition.status === "True" ? "default" : "outline"
                        }
                      >
                        {condition.status}
                      </Badge>
                    </TableCell>
                    <TableCell className="text-sm">
                      {condition.reason || "—"}
                    </TableCell>
                    <TableCell className="max-w-[420px] text-sm whitespace-normal">
                      {condition.message || "—"}
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </div>
        </div>
      ) : null}

      {resource.summary.namespace ? (
        // Keyed on the pod so drilling from one pod to another starts the viewer
        // fresh: container, current/previous and the fetched log all belong to the
        // pod that was on screen, and carrying any of them over would show one
        // pod's log under another pod's name.
        <KubernetesPodLogViewer
          key={`${clusterId}/${resource.summary.namespace}/${resource.summary.name}`}
          clusterId={clusterId}
          namespace={resource.summary.namespace}
          podName={resource.summary.name}
          containers={pod.containers}
          initContainers={pod.init_containers}
        />
      ) : null}
    </div>
  )
}

function ServicePanel({ resource }: { resource: KubernetesResource }) {
  const service = resource.service
  if (!service) return null
  return (
    <div className="flex flex-col gap-5">
      <FieldGrid>
        <Field label="类型">{service.type || "—"}</Field>
        <Field label="ClusterIP" mono>
          {service.cluster_ip || "—"}
        </Field>
        <Field label="External IPs" mono>
          {service.external_ips.join(", ")}
        </Field>
        <Field label="LoadBalancer" mono>
          {service.load_balancer_ingress.join(", ")}
        </Field>
        <Field label="Selector" mono>
          {service.selector
            ? Object.entries(service.selector)
                .map(([key, value]) => `${key}=${value}`)
                .join(", ")
            : "—"}
        </Field>
      </FieldGrid>
      <div className="flex flex-col gap-2">
        <h3 className="text-sm font-medium">端口</h3>
        {service.ports.length === 0 ? (
          <p className="text-muted-foreground text-sm">未声明端口</p>
        ) : (
          <div className="overflow-x-auto">
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>名称</TableHead>
                  <TableHead>协议</TableHead>
                  <TableHead className="text-right">端口</TableHead>
                  <TableHead className="text-right">TargetPort</TableHead>
                  <TableHead className="text-right">NodePort</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {service.ports.map((port, index) => (
                  <TableRow key={`${port.name}-${port.port}-${index}`}>
                    <TableCell className="font-mono text-sm">
                      {port.name || "—"}
                    </TableCell>
                    <TableCell className="text-sm">{port.protocol}</TableCell>
                    <TableCell className="text-right text-sm tabular-nums">
                      {port.port}
                    </TableCell>
                    <TableCell className="text-right text-sm tabular-nums">
                      {port.target_port || "—"}
                    </TableCell>
                    <TableCell className="text-right text-sm tabular-nums">
                      {port.node_port || "—"}
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </div>
        )}
      </div>
    </div>
  )
}

function IngressPanel({ resource }: { resource: KubernetesResource }) {
  const ingress = resource.ingress
  if (!ingress) return null
  return (
    <div className="flex flex-col gap-5">
      <FieldGrid>
        <Field label="IngressClass">{ingress.ingress_class_name || "—"}</Field>
        <Field label="LoadBalancer" mono>
          {ingress.load_balancer_ingress.join(", ")}
        </Field>
      </FieldGrid>

      <div className="flex flex-col gap-2">
        <h3 className="text-sm font-medium">路由规则</h3>
        {ingress.rules.length === 0 ? (
          <p className="text-muted-foreground text-sm">未声明路由规则</p>
        ) : (
          <div className="overflow-x-auto">
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead className="min-w-[160px]">Host</TableHead>
                  <TableHead className="min-w-[140px]">Path</TableHead>
                  <TableHead className="w-[100px]">PathType</TableHead>
                  <TableHead className="min-w-[200px]">后端 Service / 端口</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {ingress.rules.flatMap((rule, ruleIndex) =>
                  rule.paths.length === 0
                    ? [
                        <TableRow key={`${rule.host}-${ruleIndex}-empty`}>
                          <TableCell className="font-mono text-sm">
                            {rule.host || "*"}
                          </TableCell>
                          <TableCell className="text-muted-foreground text-sm">
                            —
                          </TableCell>
                          <TableCell className="text-muted-foreground text-sm">
                            —
                          </TableCell>
                          <TableCell className="text-muted-foreground text-sm">
                            该 host 未声明 path
                          </TableCell>
                        </TableRow>,
                      ]
                    : rule.paths.map((path, pathIndex) => (
                        <TableRow
                          key={`${rule.host}-${ruleIndex}-${path.path}-${pathIndex}`}
                        >
                          <TableCell className="font-mono text-sm">
                            {rule.host || "*"}
                          </TableCell>
                          <TableCell className="font-mono text-sm">
                            {path.path || "/"}
                          </TableCell>
                          <TableCell className="text-sm">
                            {path.path_type || "—"}
                          </TableCell>
                          <TableCell className="font-mono text-sm">
                            {path.backend
                              ? `${path.backend.service_name}:${
                                  path.backend.service_port_name ||
                                  path.backend.service_port
                                }`
                              : "—"}
                          </TableCell>
                        </TableRow>
                      ))
                )}
              </TableBody>
            </Table>
          </div>
        )}
      </div>

      <div className="flex flex-col gap-2">
        <h3 className="text-sm font-medium">TLS 引用</h3>
        {ingress.tls.length === 0 ? (
          <p className="text-muted-foreground text-sm">未配置 TLS</p>
        ) : (
          <div className="overflow-x-auto">
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead className="min-w-[220px]">Hosts</TableHead>
                  <TableHead className="min-w-[180px]">Secret 引用名</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {ingress.tls.map((block, index) => (
                  <TableRow key={`${block.secret_name}-${index}`}>
                    <TableCell className="font-mono text-sm">
                      {block.hosts.join(", ") || "—"}
                    </TableCell>
                    <TableCell className="font-mono text-sm">
                      {block.secret_name || "—"}
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </div>
        )}
        <p className="text-muted-foreground text-xs">
          这里只显示 Secret 的引用名；Secret 内容不会被读取或返回。
        </p>
      </div>
    </div>
  )
}

function NodePanel({ resource }: { resource: KubernetesResource }) {
  const node = resource.node
  if (!node) return null
  return (
    <div className="flex flex-col gap-5">
      <FieldGrid>
        <Field label="就绪">
          <Badge variant={node.ready ? "default" : "destructive"}>
            {node.ready ? "Ready" : "NotReady"}
          </Badge>
        </Field>
        <Field label="可调度">
          {node.unschedulable ? "已 cordon（不可调度）" : "可调度"}
        </Field>
        <Field label="Kubelet" mono>
          {node.kubelet_version || "—"}
        </Field>
        <Field label="容器运行时">{node.container_runtime || "—"}</Field>
        <Field label="OS">{node.os_image || "—"}</Field>
        <Field label="CPU">{node.capacity_cpu || "—"}</Field>
        <Field label="内存">{node.capacity_memory || "—"}</Field>
        <Field label="Pod 上限">{node.capacity_pods || "—"}</Field>
      </FieldGrid>

      {node.addresses.length > 0 ? (
        <div className="flex flex-col gap-2">
          <h3 className="text-sm font-medium">地址</h3>
          <div className="flex flex-wrap gap-2">
            {node.addresses.map((address) => (
              <Badge
                key={`${address.type}-${address.address}`}
                variant="outline"
                className="font-mono"
              >
                {address.type}: {address.address}
              </Badge>
            ))}
          </div>
        </div>
      ) : null}

      {node.conditions.length > 0 ? (
        <div className="flex flex-col gap-2">
          <h3 className="text-sm font-medium">Conditions</h3>
          <div className="overflow-x-auto">
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead className="min-w-[160px]">类型</TableHead>
                  <TableHead className="w-[80px]">状态</TableHead>
                  <TableHead className="min-w-[140px]">原因</TableHead>
                  <TableHead className="min-w-[220px]">消息</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {node.conditions.map((condition) => (
                  <TableRow key={condition.type}>
                    <TableCell className="font-mono text-sm">
                      {condition.type}
                    </TableCell>
                    <TableCell>
                      <Badge
                        variant={
                          condition.status === "True" ? "default" : "outline"
                        }
                      >
                        {condition.status}
                      </Badge>
                    </TableCell>
                    <TableCell className="text-sm">
                      {condition.reason || "—"}
                    </TableCell>
                    <TableCell className="max-w-[420px] text-sm whitespace-normal">
                      {condition.message || "—"}
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </div>
        </div>
      ) : null}
    </div>
  )
}

function JobDetailPanel({ resource }: { resource: KubernetesResource }) {
  const job = resource.job
  if (!job) return null
  return (
    <div className="flex flex-col gap-5">
      <FieldGrid>
        <Field label="Active">{job.active}</Field>
        <Field label="Succeeded">{job.succeeded}</Field>
        <Field label="Failed">{job.failed}</Field>
        <Field label="Completions">{job.completions}</Field>
        <Field label="Parallelism">{job.parallelism}</Field>
        <Field label="开始时间">{formatTime(job.start_time)}</Field>
        <Field label="完成时间">{formatTime(job.completion_time)}</Field>
      </FieldGrid>
    </div>
  )
}

export function KubernetesDetailPage() {
  const params = useParams()
  const [searchParams] = useSearchParams()
  const { user } = useAuth()
  // The server enforces this; mirroring it hides a control that is guaranteed to
  // fail rather than letting an operator discover the denial by clicking.
  const canWrite = canWriteKubernetes(user?.role)

  const clusterId = params.clusterId ?? ""
  const rawKind = params.kind ?? ""
  const name = params.name ?? ""
  const namespaceParam = searchParams.get("namespace") ?? ""

  // A URL segment is untrusted input: anything outside the closed kind set sends
  // the operator back to the browser rather than producing a request the server
  // would reject.
  const kind = isKubernetesKind(rawKind) ? rawKind : undefined
  const meta = kind ? kubernetesKindMeta(kind) : undefined

  // A cluster-scoped kind must be requested with an empty namespace: the server
  // rejects one it would otherwise silently ignore, and a URL carrying `?namespace=`
  // on a Node is a link someone assembled by hand.
  const namespace = meta?.namespaced ? namespaceParam : ""

  const clustersQuery = useQuery({
    queryKey: kubernetesQueryKeys.clusters,
    queryFn: listClusters,
    staleTime: 60_000,
  })

  const resourceQuery = useQuery({
    queryKey: kubernetesQueryKeys.resource(
      clusterId,
      kind ?? "",
      namespace,
      name
    ),
    queryFn: () =>
      getResource({
        clusterId,
        kind: kind as KubernetesKind,
        namespace: namespace || undefined,
        name,
      }),
    enabled: kind !== undefined && clusterId !== "" && name !== "",
  })

  if (!kind || clusterId === "" || name === "") {
    return <Navigate to="/kubernetes" replace />
  }

  const resource = resourceQuery.data
  // The confirmation dialog must name the cluster, not just its id: the id is what
  // the request carries, the name is what the operator recognises.
  const clusterName =
    clustersQuery.data?.find((entry) => entry.id === clusterId)?.name ?? clusterId
  // The server's own namespace is authoritative: a namespaced object always has
  // one, and trusting it means a detail URL that omitted the query parameter still
  // queries events in the right namespace instead of failing or going cluster-wide.
  const resolvedNamespace = resource?.summary.namespace ?? namespace

  return (
    <div className="animate-enter flex flex-col gap-6">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <Button asChild variant="ghost" size="sm" className="-ml-2 w-fit">
          <Link
            to={kubernetesPaths.list(
              clusterId,
              kind,
              resolvedNamespace || undefined
            )}
          >
            <ArrowLeft />
            返回 {meta?.label ?? kind} 列表
          </Link>
        </Button>
        <div className="flex items-center gap-2">
          {resolvedNamespace ? (
            <Badge variant="secondary" className="font-mono">
              {resolvedNamespace}
            </Badge>
          ) : (
            <Badge variant="secondary">集群级</Badge>
          )}
          <Badge variant="outline" className="font-mono">
            {kind}
          </Badge>
          <Button
            variant="outline"
            size="icon"
            onClick={() => resourceQuery.refetch()}
            disabled={resourceQuery.isFetching}
            title="刷新"
          >
            <RefreshCw
              className={resourceQuery.isFetching ? "animate-spin" : ""}
            />
          </Button>
        </div>
      </div>

      <KubernetesClusterBar
        clusters={clustersQuery.data ?? []}
        clusterId={clusterId}
        namespace={resolvedNamespace}
        kind={kind}
      />

      {resourceQuery.isLoading ? (
        <Card>
          <CardContent className="text-muted-foreground flex items-center gap-2 py-10 text-sm">
            <LoaderCircle className="size-4 animate-spin" />
            加载资源详情…
          </CardContent>
        </Card>
      ) : resourceQuery.isError ? (
        <Card>
          <CardContent className="text-destructive flex flex-col gap-2 py-10 text-sm">
            <span>
              {resourceQuery.error instanceof ApiError &&
              resourceQuery.error.status === 404
                ? "该资源已不存在"
                : resourceQuery.error instanceof ApiError
                  ? resourceQuery.error.message
                  : "加载资源详情失败"}
            </span>
            <span className="text-muted-foreground text-xs">
              集群 {clusterId} · {kind}{" "}
              {resolvedNamespace ? `${resolvedNamespace}/` : ""}
              {name}
            </span>
            {resourceQuery.error instanceof ApiError &&
            resourceQuery.error.status === 404 ? (
              <span className="text-muted-foreground text-xs">
                对象可能已被删除或重建（例如 Pod 被控制器替换）。请返回列表重新选择。
              </span>
            ) : null}
          </CardContent>
        </Card>
      ) : resource ? (
        <>
          <div className="flex flex-wrap items-start justify-between gap-3">
            <div className="flex min-w-0 flex-col gap-2">
              <div className="flex flex-wrap items-center gap-3">
                <h1 className="truncate font-mono text-2xl font-semibold">
                  {resource.summary.name}
                </h1>
                <KubernetesStatusBadge status={resource.summary.status} />
              </div>
              <div className="text-muted-foreground flex flex-wrap gap-x-4 gap-y-1 text-sm">
                <span>{kind}</span>
                {resource.summary.namespace ? (
                  <span className="font-mono">{resource.summary.namespace}</span>
                ) : (
                  <span>集群级</span>
                )}
                <span>创建于 {formatTime(resource.summary.created_at)}</span>
                <span className="font-mono">
                  resourceVersion {resource.summary.resource_version}
                </span>
              </div>
              {resource.summary.labels &&
              Object.keys(resource.summary.labels).length > 0 ? (
                <div className="flex flex-wrap gap-1.5">
                  {Object.entries(resource.summary.labels).map(([key, value]) => (
                    <Badge key={key} variant="outline" className="font-mono text-xs">
                      {key}={value}
                    </Badge>
                  ))}
                </div>
              ) : null}
            </div>
          </div>

          <Card>
            <CardHeader>
              <CardTitle>{meta?.label ?? kind} 详情</CardTitle>
            </CardHeader>
            <CardContent className="flex flex-col gap-5">
              {kind === "Deployment" ||
              kind === "StatefulSet" ||
              kind === "DaemonSet" ? (
                <WorkloadPanel clusterId={clusterId} resource={resource} />
              ) : null}
              {kind === "Job" ? (
                <>
                  <JobDetailPanel resource={resource} />
                  <ContainersTable
                    containers={resource.workload?.containers ?? []}
                    title="Job 模板声明的容器"
                  />
                  <RelatedPods
                    clusterId={clusterId}
                    pods={resource.related_pods}
                  />
                </>
              ) : null}
              {kind === "CronJob" ? (
                <>
                  <WorkloadPanel clusterId={clusterId} resource={resource} />
                  <FieldGrid>
                    <Field label="Schedule" mono>
                      {resource.cron_job?.schedule || "—"}
                    </Field>
                    <Field label="时区">
                      {resource.cron_job?.time_zone || "—"}
                    </Field>
                    <Field label="挂起">
                      {resource.cron_job?.suspend ? "已挂起" : "未挂起"}
                    </Field>
                    <Field label="并发策略">
                      {resource.cron_job?.concurrency_policy || "—"}
                    </Field>
                    <Field label="最近调度">
                      {formatTime(resource.cron_job?.last_schedule_time)}
                    </Field>
                    <Field label="活跃 Job">
                      {resource.cron_job?.active ?? 0}
                    </Field>
                  </FieldGrid>
                </>
              ) : null}
              {kind === "Pod" ? (
                <PodPanel clusterId={clusterId} resource={resource} />
              ) : null}
              {kind === "Service" ? <ServicePanel resource={resource} /> : null}
              {kind === "Ingress" ? <IngressPanel resource={resource} /> : null}
              {kind === "Node" ? <NodePanel resource={resource} /> : null}
              {kind === "Namespace" ? (
                <FieldGrid>
                  <Field label="Phase">
                    {resource.namespace_info?.phase || resource.summary.status}
                  </Field>
                  <Field label="名称" mono>
                    {resource.summary.name}
                  </Field>
                </FieldGrid>
              ) : null}
            </CardContent>
          </Card>

          {/* The mutation panel sits between the read-only detail and the
              annotations: an operator reads the current state, then acts on it,
              without scrolling past metadata first.

              It is keyed on the object's identity only, never on its version: a
              write triggers a refetch, and remounting on the new version would
              throw away the outcome panel the operator is reading. The draft
              fields re-sync from the object through effects instead. */}
          {kind === "Deployment" ||
          kind === "StatefulSet" ||
          kind === "DaemonSet" ? (
            <KubernetesWorkloadMutations
              key={`${clusterId}/${resource.summary.namespace ?? ""}/${resource.summary.name}`}
              clusterId={clusterId}
              clusterName={clusterName}
              resource={resource}
              canWrite={canWrite}
              onReload={() => resourceQuery.refetch()}
            />
          ) : null}
          {kind === "Ingress" ? (
            <KubernetesIngressMutations
              key={`${clusterId}/${resource.summary.namespace ?? ""}/${resource.summary.name}`}
              clusterId={clusterId}
              clusterName={clusterName}
              resource={resource}
              canWrite={canWrite}
              onReload={() => resourceQuery.refetch()}
            />
          ) : null}

          {resource.annotations &&
          Object.keys(resource.annotations).length > 0 ? (
            <Card>
              <CardHeader>
                <CardTitle>注解（已过滤敏感项）</CardTitle>
              </CardHeader>
              <CardContent className="flex flex-col gap-1">
                {Object.entries(resource.annotations).map(([key, value]) => (
                  <div key={key} className="flex flex-col gap-0.5 text-sm">
                    <span className="font-mono text-xs break-all">{key}</span>
                    <span className="text-muted-foreground break-all">{value}</span>
                  </div>
                ))}
              </CardContent>
            </Card>
          ) : null}

          <KubernetesEvents
            clusterId={clusterId}
            kind={kind}
            namespace={resolvedNamespace}
            name={name}
            uid={resource.summary.uid}
          />
        </>
      ) : null}
    </div>
  )
}
