import { useEffect, useMemo, useState } from "react"
import {
  Link,
  Navigate,
  useNavigate,
  useParams,
  useSearchParams,
} from "react-router-dom"
import { useQuery } from "@tanstack/react-query"
import {
  Boxes,
  ChevronRight,
  Database,
  Layers,
  LoaderCircle,
  Plus,
  RefreshCw,
  Search,
  ServerCog,
  ShieldAlert,
} from "lucide-react"

import { ApiError } from "@/lib/api"
import { useAuth } from "@/lib/auth"
import {
  defaultKubernetesKind,
  isKubernetesKind,
  kubernetesKindMeta,
  kubernetesKinds,
  kubernetesPaths,
} from "@/lib/kubernetes-ui"
import { kubernetesQueryKeys, listClusters, listResources } from "@/lib/kubernetes-api"
import { formatRelative, formatTime } from "@/lib/format"
import type {
  KubernetesCluster,
  KubernetesKind,
  KubernetesResourceSummary,
} from "@/lib/types"
import { KubernetesClusterBar } from "@/components/kubernetes-cluster-bar"
import { KubernetesStatusBadge } from "@/components/kubernetes-status-badge"
import { TableSkeleton } from "@/components/table-skeleton"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Card, CardContent } from "@/components/ui/card"
import { Input } from "@/components/ui/input"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table"

// The extra fact column only exists for the kinds that have one. A Service has no
// image and a Namespace has no node, so rendering the column anyway would be four
// empty cells per row and a table that implies missing data.
function extraColumn(kind: KubernetesKind): { header: string } | null {
  switch (kind) {
    case "Pod":
      return { header: "节点" }
    case "Deployment":
    case "StatefulSet":
    case "DaemonSet":
    case "Job":
    case "CronJob":
      return { header: "镜像" }
    default:
      return null
  }
}

function ExtraCell({ row }: { row: KubernetesResourceSummary }) {
  if (row.kind === "Pod") {
    return (
      <span className="text-muted-foreground text-sm">
        {row.node_name || "未调度"}
      </span>
    )
  }
  if (row.images.length === 0) {
    return <span className="text-muted-foreground">—</span>
  }
  const [first, ...rest] = row.images
  return (
    <div className="min-w-[160px] max-w-[280px]">
      <div className="truncate font-mono text-xs" title={first}>
        {first}
      </div>
      {rest.length > 0 ? (
        <div
          className="text-muted-foreground truncate text-xs"
          title={rest.join("\n")}
        >
          +{rest.length} 个容器镜像
        </div>
      ) : null}
    </div>
  )
}

// KubernetesPage is the cluster browser.
//
// The cluster, kind and namespace all live in the URL, so a refreshed or shared
// link reopens exactly the same view. That is also the anti-bleed mechanism: a
// cluster switch is a navigation to a URL that names no namespace, so the
// previous cluster's namespace and detail state cannot survive it.
export function KubernetesPage() {
  const params = useParams()
  const { user } = useAuth()
  const clusterId = params.clusterId ?? ""
  const rawKind = params.kind ?? ""
  const isAdmin = user?.role === "admin"

  const clustersQuery = useQuery({
    queryKey: kubernetesQueryKeys.clusters,
    queryFn: listClusters,
    staleTime: 60_000,
  })

  const clusters = clustersQuery.data ?? []
  const cluster = clusters.find((entry) => entry.id === clusterId)

  // Landing on /kubernetes without a cluster: send the operator to a concrete
  // cluster so the URL always names what is being looked at.
  if (clustersQuery.isSuccess && clusters.length > 0) {
    if (!clusterId) {
      return <Navigate to={kubernetesPaths.cluster(clusters[0].id)} replace />
    }
    if (!cluster) {
      // The URL names a cluster this session may not use (permissions changed, or
      // a stale bookmark). Falling back to a usable cluster beats a dead page.
      return <Navigate to={kubernetesPaths.cluster(clusters[0].id)} replace />
    }
    if (!rawKind) {
      return (
        <Navigate
          to={kubernetesPaths.list(clusterId, defaultKubernetesKind)}
          replace
        />
      )
    }
  }

  return (
    <div className="animate-enter flex flex-col gap-6">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="flex flex-col gap-1">
          <div className="flex items-center gap-2">
            <Boxes className="text-brand size-5" />
            <h1 className="text-2xl font-semibold">Kubernetes</h1>
          </div>
          <p className="text-muted-foreground text-sm">
            多集群资源浏览、排障与临时修改。每个请求显式指定集群，命名空间级资源显式指定 namespace。
          </p>
        </div>
        {/* Cluster connection management decides which clusters exist at all, so
            the entry is shown only to admin. A k8s_operator or k8s_viewer keeps
            full access to cluster resources and sees no management affordance. */}
        {isAdmin ? (
          <Button asChild variant="outline" size="sm">
            <Link to={kubernetesPaths.clusters}>
              <ServerCog className="size-4" />
              管理集群
            </Link>
          </Button>
        ) : null}
      </div>

      {clustersQuery.isLoading ? (
        <Card>
          <CardContent className="text-muted-foreground flex items-center gap-2 py-10 text-sm">
            <LoaderCircle className="size-4 animate-spin" />
            加载可访问集群…
          </CardContent>
        </Card>
      ) : clustersQuery.isError ? (
        <ClusterError error={clustersQuery.error} />
      ) : clusters.length === 0 ? (
        <Card>
          <CardContent className="text-muted-foreground flex flex-col items-center gap-3 py-14 text-center text-sm">
            <Database className="size-8 opacity-40" />
            <div className="flex flex-col gap-1">
              <p className="text-foreground font-medium">还没有可用的集群</p>
              {isAdmin ? (
                <p className="max-w-md text-xs">
                  集群连接保存在 MongoDB 中，添加后立即生效，无需重启服务。
                  第一个集群添加完成后，本页的集群浏览与 MCP 的 k8s_* 工具即可使用。
                </p>
              ) : (
                <p className="max-w-md text-xs">
                  当前没有可访问的集群。集群连接由管理员在「管理集群」中添加；
                  若已存在集群，请确认你的账号已被授予相应集群的访问权限。
                </p>
              )}
            </div>
            {isAdmin ? (
              <Button asChild size="sm">
                <Link to={kubernetesPaths.clusters}>
                  <Plus className="size-4" />
                  添加集群
                </Link>
              </Button>
            ) : null}
          </CardContent>
        </Card>
      ) : cluster && isKubernetesKind(rawKind) ? (
        <KubernetesResourceList
          clusters={clusters}
          cluster={cluster}
          kind={rawKind}
        />
      ) : null}
    </div>
  )
}

// ClusterError distinguishes the ways a cluster list can fail, because they need
// different actions: a missing role, an unconfigured feature, and a real error.
//
// Only PermissionDenied has a distinct numeric status (403). "Not configured" is
// FailedPrecondition, which the shared Connect error normalizer folds into 500
// along with genuine server errors, so it is recognised by its message rather
// than by a status code that would never match. The message is a fixed sentinel
// from the backend, not user data.
function ClusterError({ error }: { error: unknown }) {
  const status = error instanceof ApiError ? error.status : 0
  const message = error instanceof ApiError ? error.message : ""
  const notConfigured =
    /not configured|kubernetes is not configured/i.test(message)
  return (
    <Card>
      <CardContent className="flex flex-col gap-2 py-10 text-sm">
        <div className="text-destructive flex items-center gap-2 font-medium">
          <ShieldAlert className="size-4" />
          {status === 403
            ? "当前账号没有 Kubernetes 访问权限"
            : notConfigured
              ? "后端 Kubernetes 能力未接线"
              : "加载集群列表失败"}
        </div>
        <p className="text-muted-foreground">
          {message || "请稍后重试"}
        </p>
        <p className="text-muted-foreground text-xs">
          {status === 403
            ? "控制台角色需为 admin、k8s_operator（读写）或 k8s_viewer（只读）。"
            : notConfigured
              ? "这是部署侧的接线问题，请联系运维确认后端已启用 Kubernetes 能力；集群连接本身由管理员在「管理集群」中添加。"
              : "可刷新重试；若持续失败请检查后端与集群连通性。"}
        </p>
      </CardContent>
    </Card>
  )
}

function KubernetesResourceList({
  clusters,
  cluster,
  kind,
}: {
  clusters: KubernetesCluster[]
  cluster: KubernetesCluster
  kind: KubernetesKind
}) {
  const navigate = useNavigate()
  const [searchParams] = useSearchParams()
  const namespaceParam = searchParams.get("namespace") ?? ""
  const [search, setSearch] = useState("")

  const meta = kubernetesKindMeta(kind)
  const namespaced = meta?.namespaced ?? false
  const clusterId = cluster.id

  // The namespace list is the Namespace kind, so it is cached once per cluster and
  // shared by every namespaced kind and by the picker.
  const namespacesQuery = useQuery({
    queryKey: kubernetesQueryKeys.resources(clusterId, "Namespace", ""),
    queryFn: () => listResources({ clusterId, kind: "Namespace" }),
    staleTime: 60_000,
  })

  const namespaceNames = useMemo(
    () => (namespacesQuery.data?.resources ?? []).map((row) => row.name),
    [namespacesQuery.data]
  )

  // A namespaced kind needs a namespace; the server rejects an empty one. A
  // namespace that is not in this cluster's list is treated as absent, not passed
  // through: that is the guard against a URL naming another cluster's namespace,
  // where the request would fail — or worse, silently show a same-named
  // namespace's objects as if they were this cluster's.
  const namespaceKnown = namespaceParam !== "" && namespaceNames.includes(namespaceParam)
  const effectiveNamespace = !namespaced
    ? ""
    : namespaceKnown
      ? namespaceParam
      : namespaceNames.includes("default")
        ? "default"
        : (namespaceNames[0] ?? "")

  // Write the resolved namespace into the URL so the view's real target is
  // shareable. replace keeps the back button on the previous view instead of on
  // the transient namespace-less URL. The guard makes this converge after one
  // navigation.
  useEffect(() => {
    if (effectiveNamespace === "") return
    if (namespaceParam === effectiveNamespace) return
    navigate(kubernetesPaths.list(clusterId, kind, effectiveNamespace), {
      replace: true,
    })
  }, [clusterId, kind, namespaceParam, effectiveNamespace, navigate])

  // A search term is only meaningful for the kind it was typed against: the
  // results change entirely, so carrying the term over would show "no matches"
  // and look like the new kind is empty.
  useEffect(() => {
    setSearch("")
  }, [kind, effectiveNamespace])

  const resourcesQuery = useQuery({
    queryKey: kubernetesQueryKeys.resources(clusterId, kind, effectiveNamespace),
    queryFn: () =>
      listResources({
        clusterId,
        kind,
        namespace: namespaced ? effectiveNamespace : undefined,
      }),
    // A namespaced kind must not fire before a namespace is resolved: the request
    // would be rejected by the server's target validation.
    enabled: !namespaced || effectiveNamespace !== "",
  })

  const rows = resourcesQuery.data?.resources ?? []
  const filtered = useMemo(() => {
    const query = search.trim().toLowerCase()
    if (!query) return rows
    return rows.filter(
      (row) =>
        row.name.toLowerCase().includes(query) ||
        row.images.some((image) => image.toLowerCase().includes(query)) ||
        row.status.toLowerCase().includes(query)
    )
  }, [rows, search])

  function pickKind(next: KubernetesKind) {
    // A kind change keeps the namespace when the new kind is also namespaced:
    // retyping it on every tab switch would be busywork. Switching to a
    // cluster-scoped kind drops it, because the server rejects a namespace it
    // would otherwise ignore.
    navigate(
      kubernetesPaths.list(
        clusterId,
        next,
        kubernetesKindMeta(next)?.namespaced ? effectiveNamespace : undefined
      )
    )
  }

  const extra = extraColumn(kind)
  const namespacePending =
    namespaced && namespacesQuery.isLoading && effectiveNamespace === ""
  const missingNamespace = namespaced && effectiveNamespace === ""

  return (
    <div className="flex flex-col gap-4">
      <KubernetesClusterBar
        clusters={clusters}
        clusterId={clusterId}
        namespace={effectiveNamespace}
        kind={kind}
      />

      <nav className="flex flex-wrap gap-2">
        {kubernetesKinds.map((entry) => (
          <button
            key={entry.kind}
            type="button"
            onClick={() => pickKind(entry.kind)}
            title={entry.description}
            className={
              entry.kind === kind
                ? "bg-card text-foreground shadow-xs ring ring-hairline rounded-md px-3 py-1.5 text-sm font-medium transition"
                : "text-muted-foreground hover:bg-accent hover:text-foreground rounded-md px-3 py-1.5 text-sm font-medium transition"
            }
          >
            {entry.label}
          </button>
        ))}
      </nav>

      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex flex-wrap items-center gap-2">
          <Input
            placeholder="搜索名称、状态或镜像…"
            value={search}
            onChange={(event) => setSearch(event.target.value)}
            className="max-w-xs"
            aria-label="搜索资源"
          />
          <span className="text-muted-foreground text-sm">
            {filtered.length}
            {filtered.length !== rows.length ? ` / ${rows.length}` : ""} 个
            {meta?.label ?? kind}
          </span>
        </div>
        <div className="flex items-center gap-2">
          <Badge variant="secondary" className={namespaced ? "font-mono" : undefined}>
            {namespaced ? effectiveNamespace || "未选择 namespace" : "集群级"}
          </Badge>
          <Button
            variant="outline"
            size="icon"
            onClick={() => resourcesQuery.refetch()}
            disabled={resourcesQuery.isFetching || missingNamespace}
            title="刷新"
          >
            <RefreshCw className={resourcesQuery.isFetching ? "animate-spin" : ""} />
          </Button>
        </div>
      </div>

      <Card>
        <CardContent className="p-0">
          {namespacePending ? (
            <TableSkeleton columns={extra ? 5 : 4} rows={6} />
          ) : missingNamespace ? (
            <div className="text-muted-foreground flex flex-col items-center gap-2 p-10 text-center text-sm">
              <Layers className="size-8 opacity-40" />
              <p>该集群没有可选的命名空间</p>
              <p className="text-xs">
                命名空间级资源必须指定 namespace；请先在集群中创建命名空间。
              </p>
            </div>
          ) : resourcesQuery.isLoading ? (
            <TableSkeleton columns={extra ? 5 : 4} rows={6} />
          ) : resourcesQuery.isError ? (
            <div className="text-destructive flex flex-col gap-2 p-6 text-sm">
              <span>
                {resourcesQuery.error instanceof ApiError
                  ? resourcesQuery.error.message
                  : `加载 ${meta?.label ?? kind} 失败`}
              </span>
              <span className="text-muted-foreground text-xs">
                集群 {cluster.name}（{clusterId}）
                {namespaced ? ` · namespace ${effectiveNamespace}` : " · 集群级"}
              </span>
            </div>
          ) : filtered.length === 0 ? (
            <div className="text-muted-foreground flex flex-col items-center gap-2 p-10 text-center text-sm">
              <Search className="size-8 opacity-40" />
              <p>
                {rows.length === 0
                  ? `该集群${namespaced ? ` namespace ${effectiveNamespace} ` : ""}没有 ${meta?.label ?? kind}`
                  : "没有匹配搜索条件的资源"}
              </p>
            </div>
          ) : (
            <div className="overflow-x-auto">
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead className="min-w-[220px]">名称</TableHead>
                    <TableHead className="min-w-[150px]">状态</TableHead>
                    {extra ? (
                      <TableHead className="min-w-[160px]">{extra.header}</TableHead>
                    ) : null}
                    <TableHead className="min-w-[110px]">创建时间</TableHead>
                    <TableHead className="w-[80px]" />
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {filtered.map((row) => {
                    const detailPath = kubernetesPaths.detail(
                      clusterId,
                      row.kind,
                      row.name,
                      row.namespace
                    )
                    return (
                      <TableRow key={row.uid || `${row.namespace}/${row.name}`}>
                        <TableCell className="font-medium">
                          <Link
                            to={detailPath}
                            className="hover:text-primary flex min-w-0 flex-col gap-0.5"
                          >
                            <span className="truncate font-mono text-sm">
                              {row.name}
                            </span>
                            {row.labels && Object.keys(row.labels).length > 0 ? (
                              <span className="text-muted-foreground truncate text-xs">
                                {Object.entries(row.labels)
                                  .slice(0, 3)
                                  .map(([key, value]) => `${key}=${value}`)
                                  .join(" · ")}
                              </span>
                            ) : null}
                          </Link>
                        </TableCell>
                        <TableCell>
                          <KubernetesStatusBadge status={row.status} />
                        </TableCell>
                        {extra ? (
                          <TableCell>
                            <ExtraCell row={row} />
                          </TableCell>
                        ) : null}
                        <TableCell
                          className="text-muted-foreground text-sm whitespace-nowrap"
                          title={formatTime(row.created_at)}
                        >
                          {formatRelative(row.created_at)}
                        </TableCell>
                        <TableCell className="text-right">
                          <Button asChild variant="ghost" size="sm">
                            <Link to={detailPath}>
                              详情
                              <ChevronRight className="size-3.5" />
                            </Link>
                          </Button>
                        </TableCell>
                      </TableRow>
                    )
                  })}
                </TableBody>
              </Table>
            </div>
          )}
        </CardContent>
      </Card>

      {resourcesQuery.data?.next_page_token ? (
        <p className="text-muted-foreground text-center text-xs">
          仅显示前 200 个结果；请用搜索或更具体的 namespace 缩小范围。
        </p>
      ) : null}
    </div>
  )
}
