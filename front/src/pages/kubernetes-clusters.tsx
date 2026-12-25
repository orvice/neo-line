import { useMemo, useState } from "react"
import { Link } from "react-router-dom"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import {
  AlertTriangle,
  ArrowLeft,
  CircleSlash,
  LoaderCircle,
  Pencil,
  Plug,
  Plus,
  RefreshCw,
  ServerCog,
  ShieldAlert,
  Trash2,
} from "lucide-react"
import { toast } from "sonner"

import { ApiError } from "@/lib/api"
import { useAuth } from "@/lib/auth"
import {
  deleteKubernetesCluster,
  kubernetesQueryKeys,
  listKubernetesClusterConfigs,
  testKubernetesClusterConnection,
  updateKubernetesCluster,
} from "@/lib/kubernetes-api"
import {
  kubernetesAuthTypeLabel,
  kubernetesClusterStatusLabel,
  kubernetesClusterTone,
  kubernetesPaths,
} from "@/lib/kubernetes-ui"
import { formatRelative, formatTime } from "@/lib/format"
import type { KubernetesClusterConfig } from "@/lib/types"
import { ConfirmDialog } from "@/components/confirm-dialog"
import { KubernetesClusterForm } from "@/components/kubernetes-cluster-form"
import { TableSkeleton } from "@/components/table-skeleton"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Card, CardContent } from "@/components/ui/card"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table"
import { Switch } from "@/components/ui/switch"
import { cn } from "@/lib/utils"

// The cluster connection management page.
//
// It is admin-only in the product, and the server enforces that independently: the
// page shows a clear message rather than an empty list so a k8s_operator who
// navigates here by hand knows why, instead of concluding no clusters exist.
export function KubernetesClustersPage() {
  const { user } = useAuth()
  const queryClient = useQueryClient()
  const [formOpen, setFormOpen] = useState(false)
  const [editing, setEditing] = useState<KubernetesClusterConfig | undefined>()
  const [deleting, setDeleting] = useState<KubernetesClusterConfig | undefined>()
  const [testing, setTesting] = useState<string | undefined>()
  const isAdmin = user?.role === "admin"

  const clustersQuery = useQuery({
    queryKey: kubernetesQueryKeys.clusterConfigs,
    queryFn: listKubernetesClusterConfigs,
    // A non-admin cannot read this surface at all; asking would only produce a
    // 403 that the page would then have to explain twice.
    enabled: isAdmin,
    retry: false,
  })

  const clusters = clustersQuery.data ?? []

  // A write changes which clusters exist and whether they are usable, so both the
  // management list and the browser's cluster list are refreshed. The browser list
  // is what the MCP token picker reads, which is how a new cluster becomes
  // grantable without a reload.
  function invalidate() {
    queryClient.invalidateQueries({ queryKey: kubernetesQueryKeys.clusterConfigs })
    queryClient.invalidateQueries({ queryKey: kubernetesQueryKeys.clusters })
  }

  const toggleMutation = useMutation({
    mutationFn: (input: { cluster: KubernetesClusterConfig; enabled: boolean }) =>
      updateKubernetesCluster(input.cluster.id, {
        id: input.cluster.id,
        name: input.cluster.name,
        enabled: input.enabled,
        auth_type: input.cluster.auth_type,
        // A metadata-only change sends no credential, which the server reads as
        // "keep the stored one". That is what makes disabling an unreachable
        // cluster possible: no probe is attempted.
        kubeconfig_context: input.cluster.kubeconfig_context,
        // insecure_skip_tls_verify is a plain proto3 bool with no presence, so it
        // cannot express "leave alone". It is therefore echoed from the stored
        // record: sending false would silently re-enable verification on a cluster
        // that was configured to skip it, which is a security change nobody asked
        // for. The trade-off is documented in the page footer — see the note below.
        insecure_skip_tls_verify: input.cluster.insecure_skip_tls_verify,
      }),
    onSuccess: (_result, input) => {
      invalidate()
      toast.success(input.enabled ? "集群已启用" : "集群已停用")
    },
    onError: (error) => {
      toast.error(error instanceof ApiError ? error.message : "更新启停状态失败")
    },
  })

  const deleteMutation = useMutation({
    mutationFn: (id: string) => deleteKubernetesCluster(id),
    onSuccess: () => {
      invalidate()
      toast.success("集群连接已删除")
      setDeleting(undefined)
    },
    onError: (error) => {
      toast.error(error instanceof ApiError ? error.message : "删除失败")
    },
  })

  // The list's "test connection" probes the saved cluster, so a failure here also
  // tells the operator whether a stored credential still works.
  const testMutation = useMutation({
    mutationFn: (cluster: KubernetesClusterConfig) =>
      testKubernetesClusterConnection({ clusterId: cluster.id }),
    onMutate: (cluster) => setTesting(cluster.id),
    onSettled: () => setTesting(undefined),
    onSuccess: (result, cluster) => {
      if (result.reachable) {
        toast.success(
          `${cluster.name} 连接正常${result.server_version ? `（${result.server_version}）` : ""}`
        )
      } else {
        toast.error(
          `${cluster.name} 连接失败：${result.error_summary ?? "集群未响应探测"}`
        )
      }
      // A successful probe records last_verified_at, so the list is refreshed to
      // show the new stamp.
      invalidate()
    },
    onError: (error) => {
      toast.error(error instanceof ApiError ? error.message : "测试连接失败")
    },
  })

  const sorted = useMemo(
    () =>
      [...clusters].sort((left, right) =>
        left.name === right.name
          ? left.id.localeCompare(right.id)
          : left.name.localeCompare(right.name)
      ),
    [clusters]
  )

  // Clusters whose TLS verification is switched off. For these, a metadata-only
  // update is not free: the update RPC's insecure_skip_tls_verify is a plain
  // proto3 bool with no presence, so the server cannot distinguish "unchanged"
  // from "false". Echoing the stored true is the only way to avoid silently
  // re-enabling verification, and that echo also counts as a credential rotation,
  // which makes the server probe the cluster first. The note below states this so
  // an operator whose disable fails on a dark cluster knows why.
  const insecureClusters = useMemo(
    () =>
      sorted.filter(
        (cluster) =>
          cluster.auth_type !== "kubeconfig" && cluster.insecure_skip_tls_verify
      ),
    [sorted]
  )

  if (!isAdmin) {
    return (
      <div className="animate-enter flex flex-col gap-6">
        <PageHeader canManage={false} onAdd={() => undefined} />
        <Card>
          <CardContent className="flex flex-col items-center gap-2 py-14 text-center text-sm">
            <ShieldAlert className="text-muted-foreground size-8 opacity-50" />
            <p className="font-medium">仅 admin 角色可以管理集群连接</p>
            <p className="text-muted-foreground text-xs">
              当前角色可以浏览已配置集群的资源，但新增、编辑、轮换凭据、启停与删除需要
              admin。集群管理是决定「有哪些集群」的基础设施变更，因此比集群资源访问更严格。
            </p>
            <Button asChild variant="outline" size="sm" className="mt-2">
              <Link to={kubernetesPaths.root}>
                <ArrowLeft className="size-4" />
                返回集群浏览
              </Link>
            </Button>
          </CardContent>
        </Card>
      </div>
    )
  }

  return (
    <div className="animate-enter flex flex-col gap-6">
      <PageHeader
        canManage
        onAdd={() => {
          setEditing(undefined)
          setFormOpen(true)
        }}
      />

      <Card className="py-0">
        <CardContent className="px-0">
          {clustersQuery.isLoading ? (
            <TableSkeleton rows={4} columns={8} />
          ) : clustersQuery.isError ? (
            <div className="text-destructive flex flex-col items-center gap-2 p-10 text-center text-sm">
              <span>
                {clustersQuery.error instanceof ApiError
                  ? clustersQuery.error.message
                  : "加载集群列表失败"}
              </span>
              <Button
                variant="outline"
                size="sm"
                onClick={() => clustersQuery.refetch()}
              >
                <RefreshCw className="size-4" />
                重试
              </Button>
            </div>
          ) : sorted.length === 0 ? (
            <div className="text-muted-foreground flex flex-col items-center gap-2 p-12 text-center text-sm">
              <ServerCog className="size-8 opacity-40" />
              <p className="font-medium">尚未配置任何集群</p>
              <p className="max-w-md text-xs">
                添加第一个集群后，控制台的集群浏览与 MCP 的 k8s_* 工具即可立即使用，
                无需重启服务。凭据保存后无法再次查看明文。
              </p>
              <Button
                size="sm"
                className="mt-2"
                onClick={() => {
                  setEditing(undefined)
                  setFormOpen(true)
                }}
              >
                <Plus className="size-4" />
                添加集群
              </Button>
            </div>
          ) : (
            <div className="overflow-x-auto">
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead className="min-w-[180px]">集群</TableHead>
                    <TableHead className="min-w-[120px]">连接方式</TableHead>
                    <TableHead className="min-w-[180px]">API Server</TableHead>
                    <TableHead className="min-w-[90px]">启用</TableHead>
                    <TableHead className="min-w-[120px]">可用状态</TableHead>
                    <TableHead className="min-w-[120px]">最近验证</TableHead>
                    <TableHead className="min-w-[200px] text-right">操作</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {sorted.map((cluster) => {
                    const tone = kubernetesClusterTone(
                      cluster.enabled,
                      cluster.available
                    )
                    const busy = toggleMutation.isPending || deleteMutation.isPending
                    return (
                      <TableRow key={cluster.id}>
                        <TableCell>
                          <div className="flex min-w-0 flex-col gap-0.5">
                            <span className="truncate font-medium">
                              {cluster.name}
                            </span>
                            <code className="text-muted-foreground text-xs">
                              {cluster.id}
                            </code>
                          </div>
                        </TableCell>
                        <TableCell>
                          <Badge variant="outline">
                            {kubernetesAuthTypeLabel(cluster.auth_type)}
                          </Badge>
                        </TableCell>
                        <TableCell className="text-muted-foreground max-w-[220px] truncate font-mono text-xs">
                          {cluster.server_host || "—"}
                        </TableCell>
                        <TableCell>
                          <Switch
                            checked={cluster.enabled}
                            disabled={busy}
                            onCheckedChange={(checked) =>
                              toggleMutation.mutate({ cluster, enabled: checked })
                            }
                            aria-label={`启用 ${cluster.name}`}
                          />
                        </TableCell>
                        <TableCell>
                          <div className="flex flex-col gap-1">
                            <Badge
                              variant="outline"
                              className={cn(
                                tone === "ok" &&
                                  "border-emerald-500/40 bg-emerald-500/10 text-emerald-700 dark:text-emerald-400",
                                tone === "bad" &&
                                  "border-destructive/40 bg-destructive/10 text-destructive",
                                tone === "muted" && "text-muted-foreground"
                              )}
                            >
                              {kubernetesClusterStatusLabel(
                                cluster.enabled,
                                cluster.available
                              )}
                            </Badge>
                            {cluster.status_error ? (
                              <span
                                className="text-muted-foreground max-w-[180px] truncate text-xs"
                                title={cluster.status_error}
                              >
                                {cluster.status_error}
                              </span>
                            ) : null}
                            {!cluster.credential_configured ? (
                              <span className="text-destructive text-xs">
                                未配置凭据
                              </span>
                            ) : null}
                          </div>
                        </TableCell>
                        <TableCell
                          className="text-muted-foreground text-xs whitespace-nowrap"
                          title={formatTime(cluster.last_verified_at)}
                        >
                          {cluster.last_verified_at
                            ? formatRelative(cluster.last_verified_at)
                            : "从未"}
                        </TableCell>
                        <TableCell className="text-right">
                          <div className="flex justify-end gap-1">
                            <Button
                              variant="ghost"
                              size="icon"
                              onClick={() => testMutation.mutate(cluster)}
                              disabled={testing === cluster.id || !cluster.enabled}
                              title={
                                cluster.enabled
                                  ? "测试连接（使用已保存的凭据）"
                                  : "集群已停用，无法测试"
                              }
                            >
                              {testing === cluster.id ? (
                                <LoaderCircle className="animate-spin" />
                              ) : (
                                <Plug />
                              )}
                            </Button>
                            <Button
                              variant="ghost"
                              size="icon"
                              onClick={() => {
                                setEditing(cluster)
                                setFormOpen(true)
                              }}
                              title="编辑或轮换凭据"
                            >
                              <Pencil />
                            </Button>
                            <Button
                              variant="ghost"
                              size="icon"
                              onClick={() => setDeleting(cluster)}
                              title="删除连接"
                            >
                              <Trash2 className="text-destructive" />
                            </Button>
                          </div>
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

      {sorted.length > 0 ? (
        <div className="text-muted-foreground flex flex-col gap-1.5 text-xs">
          <p className="flex items-center gap-1.5">
            <CircleSlash className="size-3.5" />
            停用集群只影响 NeoLine 的连接，不会修改远端集群；删除同理。
          </p>
          {insecureClusters.length > 0 ? (
            <p className="flex items-start gap-1.5">
              <AlertTriangle className="mt-0.5 size-3.5 shrink-0 text-amber-600 dark:text-amber-400" />
              <span>
                已关闭 TLS 校验的集群（{insecureClusters.map((c) => c.id).join("、")}）在仅修改名称或启停时，
                服务端仍需重新探测连接才能完成保存：更新接口的 insecure_skip_tls_verify 是无存在性标记的
                bool，无法表达「保持不变」。因此若该集群当前失联，启停操作会返回探测失败；此时请先用「编辑」
                确认连通性或补齐凭据。
              </span>
            </p>
          ) : null}
        </div>
      ) : null}

      <KubernetesClusterForm
        open={formOpen}
        onOpenChange={setFormOpen}
        cluster={editing}
      />

      <ConfirmDialog
        open={Boolean(deleting)}
        onOpenChange={(open) => !open && setDeleting(undefined)}
        title={`删除集群连接「${deleting?.name ?? ""}」`}
        confirmText="删除连接"
        pending={deleteMutation.isPending}
        description={
          <div className="flex flex-col gap-2">
            <p>
              仅移除 NeoLine 中的集群连接配置，<strong>不会影响或修改远端 Kubernetes
              集群</strong>。远端集群的工作负载、命名空间与凭据保持不变。
            </p>
            <p>
              删除后该集群立即从控制台与 MCP 的 k8s_* 工具中消失。引用了该集群 id 的
              MCP Token 不会被改写，其 allowed_clusters 中这一项将自动失效（fail-closed）。
            </p>
            <p className="font-mono text-xs">{deleting?.id}</p>
          </div>
        }
        onConfirm={() => deleting && deleteMutation.mutate(deleting.id)}
      />
    </div>
  )
}

function PageHeader({
  canManage,
  onAdd,
}: {
  canManage: boolean
  onAdd: () => void
}) {
  return (
    <div className="flex flex-wrap items-start justify-between gap-3">
      <div className="flex flex-col gap-1">
        <div className="flex items-center gap-2">
          <ServerCog className="text-brand size-5" />
          <h1 className="text-2xl font-semibold">管理集群</h1>
        </div>
        <p className="text-muted-foreground text-sm">
          集群连接保存在 MongoDB 中并在运行期热生效。新增、轮换凭据、启停与删除立即影响控制台与
          MCP，无需重启服务。
        </p>
      </div>
      <div className="flex items-center gap-2">
        <Button asChild variant="outline" size="sm">
          <Link to={kubernetesPaths.root}>
            <ArrowLeft className="size-4" />
            集群浏览
          </Link>
        </Button>
        {canManage ? (
          <Button size="sm" onClick={onAdd}>
            <Plus className="size-4" />
            添加集群
          </Button>
        ) : null}
      </div>
    </div>
  )
}
