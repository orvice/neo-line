import { useQuery } from "@tanstack/react-query"
import { useNavigate } from "react-router-dom"
import { Layers, ServerCog } from "lucide-react"

import { kubernetesKindMeta, kubernetesPaths } from "@/lib/kubernetes-ui"
import { kubernetesQueryKeys, listResources } from "@/lib/kubernetes-api"
import type { KubernetesCluster } from "@/lib/types"
import { Label } from "@/components/ui/label"
import { Card, CardContent } from "@/components/ui/card"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select"

// KubernetesClusterBar is the cluster and namespace selector.
//
// Both selectors navigate instead of setting component state. That is the whole
// anti-bleed mechanism: a cluster switch changes the URL, so the kind, namespace
// and detail state are rebuilt from the new URL rather than carried over. The
// namespace is dropped on a cluster switch because namespaces are per-cluster —
// reusing "prod" across clusters is exactly the mistake that shows one cluster's
// pods under another cluster's name.
export function KubernetesClusterBar({
  clusters,
  clusterId,
  namespace,
  kind,
}: {
  clusters: KubernetesCluster[]
  clusterId: string
  namespace: string
  kind?: string
}) {
  const navigate = useNavigate()
  const namespaced = kind ? (kubernetesKindMeta(kind)?.namespaced ?? false) : false

  const namespacesQuery = useQuery({
    queryKey: kubernetesQueryKeys.resources(clusterId, "Namespace", ""),
    queryFn: () => listResources({ clusterId, kind: "Namespace" }),
    staleTime: 60_000,
    enabled: clusterId !== "",
  })
  const namespaceNames = (namespacesQuery.data?.resources ?? []).map(
    (row) => row.name
  )

  function switchCluster(nextClusterId: string) {
    // No namespace is passed: the new cluster's namespaces are different objects,
    // and carrying the old name over is how a view ends up showing one cluster's
    // pods labelled as another's.
    navigate(
      kind
        ? kubernetesPaths.list(nextClusterId, kind)
        : kubernetesPaths.cluster(nextClusterId)
    )
  }

  function switchNamespace(nextNamespace: string) {
    if (!kind) return
    navigate(kubernetesPaths.list(clusterId, kind, nextNamespace))
  }

  return (
    <Card>
      <CardContent className="flex flex-wrap items-end gap-4">
        <div className="flex min-w-[220px] flex-col gap-1.5">
          <Label htmlFor="k8s-cluster" className="text-muted-foreground">
            <ServerCog className="size-3.5" />
            集群
          </Label>
          <Select value={clusterId} onValueChange={switchCluster}>
            <SelectTrigger id="k8s-cluster" className="w-full">
              <SelectValue placeholder="选择集群" />
            </SelectTrigger>
            <SelectContent>
              {clusters.map((cluster) => (
                <SelectItem key={cluster.id} value={cluster.id}>
                  {cluster.name}（{cluster.id}）
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>

        {namespaced ? (
          <div className="flex min-w-[200px] flex-col gap-1.5">
            <Label htmlFor="k8s-namespace" className="text-muted-foreground">
              <Layers className="size-3.5" />
              命名空间
            </Label>
            <Select
              value={namespace || undefined}
              onValueChange={switchNamespace}
              disabled={namespacesQuery.isLoading || namespaceNames.length === 0}
            >
              <SelectTrigger id="k8s-namespace" className="w-full">
                <SelectValue
                  placeholder={
                    namespacesQuery.isLoading ? "加载中…" : "选择命名空间"
                  }
                />
              </SelectTrigger>
              <SelectContent>
                {namespaceNames.map((name) => (
                  <SelectItem key={name} value={name}>
                    {name}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
        ) : null}

        {/* The cluster host and the namespace hint sit to the right of the
            selectors on a wide card and drop onto their own line when the card
            is narrow. sm:ml-auto is what does the right-aligning: below sm the
            block keeps its natural left edge, and wrap-anywhere lets a long
            host break inside the word instead of pushing the card wide. */}
        <div className="text-muted-foreground flex min-w-0 flex-col gap-0.5 pb-2 text-xs sm:ml-auto sm:text-right">
          {clusters
            .filter((cluster) => cluster.id === clusterId)
            .map((cluster) => (
              <span key={cluster.id} className="font-mono wrap-anywhere">
                {cluster.server_host}
              </span>
            ))}
          <span className="wrap-anywhere">
            {namespaced
              ? "命名空间级资源必须显式指定 namespace"
              : "集群级资源不使用 namespace"}
          </span>
        </div>
      </CardContent>
    </Card>
  )
}
