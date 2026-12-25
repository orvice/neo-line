import { useQuery } from "@tanstack/react-query"
import { Link } from "react-router-dom"
import { Check, LoaderCircle, ShieldCheck } from "lucide-react"

import { listClusters, kubernetesQueryKeys } from "@/lib/kubernetes-api"
import type { KubernetesPermissionValue } from "@/lib/types"
import { cn } from "@/lib/utils"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select"

// The three permission levels, with the effect each has stated in the label rather
// than left to the reader. "none" is the default and is not a bug: a token that
// was never explicitly authorized must not reach a cluster.
const permissionOptions: Array<{
  value: KubernetesPermissionValue
  label: string
  hint: string
}> = [
  {
    value: "none",
    label: "无权限（none）",
    hint: "默认。不能调用任何 Kubernetes 工具。",
  },
  {
    value: "read",
    label: "只读（read）",
    hint: "可列出/读取资源、Events 与容器日志。",
  },
  {
    value: "write",
    label: "读写（write）",
    hint: "在只读之上增加改镜像、扩缩容、滚动重启与 Ingress 路由替换。",
  },
]

// KubernetesTokenAccessEditor is the shared permission + cluster allowlist picker.
//
// Permission and cluster list are edited together because the server replaces them
// together: a permission pointing at a stale cluster list is exactly the
// inconsistent state UpdateMcpTokenK8sAccess exists to prevent.
export function KubernetesTokenAccessEditor({
  permission,
  clusters,
  onPermissionChange,
  onClustersChange,
  disabled,
}: {
  permission: KubernetesPermissionValue
  clusters: string[]
  onPermissionChange: (permission: KubernetesPermissionValue) => void
  onClustersChange: (clusters: string[]) => void
  disabled?: boolean
}) {
  // The cluster list is the same redacted ListClusters response the browser uses,
  // so the picker can only offer clusters that actually exist and are enabled.
  const clustersQuery = useQuery({
    queryKey: kubernetesQueryKeys.clusters,
    queryFn: listClusters,
    staleTime: 60_000,
    // An admin managing tokens may hold no Kubernetes role themselves, in which
    // case ListClusters is denied. The picker then falls back to a free-text
    // cluster id, because refusing to configure a token is worse than letting an
    // operator type an id the deployment configures.
    retry: false,
  })

  const availableClusters = clustersQuery.data ?? []
  const listUnavailable = clustersQuery.isError
  const needsClusters = permission !== "none"

  function toggleCluster(clusterId: string) {
    if (clusters.includes(clusterId)) {
      onClustersChange(clusters.filter((entry) => entry !== clusterId))
    } else {
      onClustersChange([...clusters, clusterId])
    }
  }

  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-col gap-1.5">
        <Label htmlFor="k8s-token-permission">Kubernetes 权限</Label>
        <Select
          value={permission}
          onValueChange={(value) =>
            onPermissionChange(value as KubernetesPermissionValue)
          }
          disabled={disabled}
        >
          <SelectTrigger id="k8s-token-permission" className="w-full">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            {permissionOptions.map((option) => (
              <SelectItem key={option.value} value={option.value}>
                {option.label}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
        <p className="text-muted-foreground text-xs">
          {permissionOptions.find((option) => option.value === permission)?.hint}
        </p>
      </div>

      {needsClusters ? (
        <div className="flex flex-col gap-2">
          <Label>可访问集群（allowed_clusters）</Label>
          <p className="text-muted-foreground text-xs">
            必须显式选择。空列表等于没有集群可访问，<strong>不是</strong>通配。
          </p>

          {clustersQuery.isLoading ? (
            <div className="text-muted-foreground flex items-center gap-2 text-sm">
              <LoaderCircle className="size-4 animate-spin" />
              加载集群列表…
            </div>
          ) : listUnavailable ? (
            <div className="flex flex-col gap-2">
              <p className="text-muted-foreground text-xs">
                当前账号无法列出集群（可能没有 Kubernetes 角色）。请直接填写集群 id，多个用逗号分隔。
              </p>
              <Input
                className="font-mono"
                value={clusters.join(",")}
                onChange={(event) =>
                  onClustersChange(
                    event.target.value
                      .split(",")
                      .map((entry) => entry.trim())
                      .filter(Boolean)
                  )
                }
                placeholder="air,tiger"
                disabled={disabled}
              />
            </div>
          ) : availableClusters.length === 0 ? (
            <div className="flex flex-col gap-1.5">
              <p className="text-muted-foreground text-xs">
                当前没有可授予的集群。集群由管理员在{" "}
                <Link
                  to="/kubernetes/clusters"
                  className="text-primary underline-offset-2 hover:underline"
                >
                  Kubernetes → 管理集群
                </Link>{" "}
                中添加；添加后此处会自动出现，无需刷新页面。
              </p>
            </div>
          ) : (
            <div className="flex flex-wrap gap-1.5">
              {availableClusters.map((cluster) => {
                const selected = clusters.includes(cluster.id)
                return (
                  <Button
                    key={cluster.id}
                    type="button"
                    variant={selected ? "default" : "outline"}
                    size="sm"
                    onClick={() => toggleCluster(cluster.id)}
                    disabled={disabled}
                    className={cn("gap-1.5", !selected && "text-muted-foreground")}
                  >
                    {selected ? <Check className="size-3.5" /> : null}
                    {cluster.name}
                    <code className="text-xs opacity-70">{cluster.id}</code>
                  </Button>
                )
              })}
            </div>
          )}

          {clusters.includes("*") ? (
            <Badge variant="outline" className="w-fit bg-amber-500/10">
              <ShieldCheck className="size-3" />
              已授予全部集群（*）
            </Badge>
          ) : null}
        </div>
      ) : null}
    </div>
  )
}

// KubernetesTokenAccessBadges renders a token's Kubernetes grant for the list.
// "none" is shown plainly rather than as an error: it is the safe default, and
// making it look broken would push operators to grant access they do not need.
export function KubernetesTokenAccessBadges({
  permission,
  clusters,
}: {
  permission: KubernetesPermissionValue
  clusters: string[]
}) {
  if (permission === "none") {
    return <Badge variant="outline">无 K8s 权限</Badge>
  }
  return (
    <div className="flex flex-wrap items-center gap-1.5">
      <Badge
        variant="outline"
        className={
          permission === "write"
            ? "bg-amber-500/10 text-amber-700 dark:text-amber-400"
            : "bg-emerald-500/10 text-emerald-700 dark:text-emerald-400"
        }
      >
        {permission === "write" ? "读写" : "只读"}
      </Badge>
      {clusters.length === 0 ? (
        <span className="text-muted-foreground text-xs">无集群</span>
      ) : (
        clusters.map((cluster) => (
          <code key={cluster} className="bg-muted rounded px-1.5 py-0.5 text-xs">
            {cluster}
          </code>
        ))
      )}
    </div>
  )
}
