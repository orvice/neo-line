import { useEffect, useState } from "react"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import {
  CircleAlert,
  Container as ContainerIcon,
  RotateCw,
  Scale,
  ShieldAlert,
} from "lucide-react"
import { toast } from "sonner"

import { ApiError } from "@/lib/api"
import {
  isKubernetesVersionConflict,
  kubernetesQueryKeys,
  restartWorkload,
  scaleWorkload,
  updateWorkloadImage,
} from "@/lib/kubernetes-api"
import {
  imageDiff,
  kubernetesMutationSupport,
  resourceWriteTarget,
  restartAnnotationValue,
  restartDiff,
  scaleDiff,
} from "@/lib/kubernetes-write"
import type {
  KubernetesFieldChange,
  KubernetesKind,
  KubernetesResource,
  KubernetesWriteResult,
} from "@/lib/types"
import { KubernetesWriteConfirmDialog } from "@/components/kubernetes-write-confirm"
import { KubernetesWriteOutcomePanel } from "@/components/kubernetes-write-outcome"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select"

// The three workload mutations share one confirmation flow, so the dialog and the
// pending state are held once here rather than in each form. A single flow is what
// guarantees every write goes through the same "target + diff + confirm" gate; a
// per-form dialog would let one form drift and skip it.
type PendingMutation =
  | {
      kind: "image"
      container: string
      image: string
      changes: KubernetesFieldChange[]
    }
  | { kind: "scale"; replicas: number; changes: KubernetesFieldChange[] }
  | { kind: "restart"; changes: KubernetesFieldChange[] }

const mutationTitles: Record<PendingMutation["kind"], string> = {
  image: "确认修改容器镜像",
  scale: "确认调整副本数",
  restart: "确认滚动重启",
}

// KubernetesWorkloadMutations is the write panel for Deployment, StatefulSet and
// DaemonSet.
//
// Which controls appear is decided by kubernetesMutationSupport, which mirrors the
// server's matrix: DaemonSet has no scale control because the server refuses to
// scale it (replicas follow the node count). Offering a control that is guaranteed
// to fail would teach an operator to distrust the ones that work.
export function KubernetesWorkloadMutations({
  clusterId,
  clusterName,
  resource,
  canWrite,
  onReload,
}: {
  clusterId: string
  clusterName: string
  resource: KubernetesResource
  canWrite: boolean
  // onReload refetches the detail after a write or a conflict, so the next attempt
  // carries a fresh resource_version.
  onReload: () => void
}) {
  const queryClient = useQueryClient()
  const workload = resource.workload
  const support = kubernetesMutationSupport(resource.summary.kind as KubernetesKind)

  const containers = workload?.containers ?? []
  const [selectedContainer, setSelectedContainer] = useState(containers[0]?.name ?? "")
  const [image, setImage] = useState(containers[0]?.image ?? "")
  const [replicas, setReplicas] = useState(String(workload?.desired_replicas ?? 0))
  const [pending, setPending] = useState<PendingMutation | null>(null)
  const [result, setResult] = useState<KubernetesWriteResult | null>(null)
  // conflict records that the write was refused for a stale resource_version, so the
  // panel can render the explicit "reload latest state" notice. Previously the error
  // handler cleared the result and auto-reloaded, which silently replaced the
  // operator's form state with a fresh version and left the ConflictNotice component
  // unreachable from a write.
  const [conflict, setConflict] = useState(false)

  const selected = containers.find((entry) => entry.name === selectedContainer)

  // A replaced container list must not keep a draft aimed at a container that no
  // longer exists: the request would name a container the server rejects.
  useEffect(() => {
    if (containers.length === 0) return
    if (!containers.some((entry) => entry.name === selectedContainer)) {
      setSelectedContainer(containers[0].name)
      setImage(containers[0].image)
    }
  }, [containers, selectedContainer])

  // A reloaded object carries a new desired replica count; the draft follows it so
  // the field never shows a value the object does not have.
  useEffect(() => {
    setReplicas(String(workload?.desired_replicas ?? 0))
  }, [workload?.desired_replicas, resource.summary.name])

  const writeMutation = useMutation({
    mutationFn: async (mutation: PendingMutation): Promise<KubernetesWriteResult> => {
      const target = resourceWriteTarget(resource)
      if (!target) throw new Error("缺少 resource_version，无法提交写操作")
      const base = {
        target: { cluster_id: clusterId, ...target },
        kind: resource.summary.kind,
      }
      switch (mutation.kind) {
        case "image":
          return updateWorkloadImage({
            ...base,
            container_name: mutation.container,
            image: mutation.image,
          })
        case "scale":
          return scaleWorkload({ ...base, replicas: mutation.replicas })
        case "restart":
          return restartWorkload(base)
      }
    },
    onSuccess: (res) => {
      setPending(null)
      setConflict(false)
      setResult(res)
      // The detail page and the list both show the object, so both are refreshed
      // rather than leaving one showing the pre-write state.
      queryClient.invalidateQueries({
        queryKey: kubernetesQueryKeys.resource(
          clusterId,
          resource.summary.kind,
          resource.summary.namespace ?? "",
          resource.summary.name
        ),
      })
      queryClient.invalidateQueries({
        queryKey: kubernetesQueryKeys.resources(
          clusterId,
          resource.summary.kind,
          resource.summary.namespace ?? ""
        ),
      })
      toast.success("已提交并被 API 受理")
      onReload()
    },
    onError: (err) => {
      setPending(null)
      setResult(null)
      if (isKubernetesVersionConflict(err)) {
        // A conflict is not a retry. The notice explains it and offers exactly one
        // next step — reload — rather than reloading automatically, so the operator
        // chooses when to discard the values they entered.
        setConflict(true)
        return
      }
      setConflict(false)
      toast.error(err instanceof ApiError ? err.message : "提交失败")
    },
  })

  if (!workload) return null

  if (!canWrite) {
    return (
      <Card>
        <CardHeader>
          <CardTitle>临时修改</CardTitle>
        </CardHeader>
        <CardContent>
          <div className="text-muted-foreground flex items-start gap-2 text-sm">
            <ShieldAlert className="mt-0.5 size-4 shrink-0" />
            <span>
              当前账号没有 Kubernetes 写权限。修改能力需要{" "}
              <code className="bg-muted rounded px-1">admin</code> 或{" "}
              <code className="bg-muted rounded px-1">k8s_operator</code> 角色；只读账号
              （<code className="bg-muted rounded px-1">k8s_viewer</code>）仅可查看。服务端同样会强制鉴权。
            </span>
          </div>
        </CardContent>
      </Card>
    )
  }

  const currentImage = selected?.image ?? ""
  const imageChanged = image.trim() !== "" && image.trim() !== currentImage
  const replicasNumber = Number(replicas)
  const replicasValid =
    Number.isInteger(replicasNumber) && replicasNumber >= 0 && replicasNumber <= 1000
  const replicasChanged =
    replicasValid && replicasNumber !== (workload.desired_replicas ?? 0)

  function openImageDialog() {
    if (!selected || !imageChanged) return
    setPending({
      kind: "image",
      container: selected.name,
      image: image.trim(),
      changes: [imageDiff(selected.name, currentImage, image.trim())],
    })
  }

  function openScaleDialog() {
    if (!replicasChanged) return
    setPending({
      kind: "scale",
      replicas: replicasNumber,
      changes: [scaleDiff(workload?.desired_replicas ?? 0, replicasNumber)],
    })
  }

  function openRestartDialog() {
    setPending({
      kind: "restart",
      changes: [restartDiff(restartAnnotationValue(resource.workload))],
    })
  }

  const target = `${clusterName}（${clusterId}） · ${resource.summary.namespace ?? ""}/${
    resource.summary.name
  } · ${resource.summary.kind}`

  return (
    <div className="flex flex-col gap-4">
      <Card>
        <CardHeader>
          <CardTitle>临时修改</CardTitle>
          <p className="text-muted-foreground text-sm">
            所有修改在提交前都会显示目标与字段差异并等待确认；提交直接调用 Kubernetes
            API，用于临时验证。GitOps 托管的资源按既有流程处理。
          </p>
        </CardHeader>
        <CardContent className="flex flex-col gap-6">
          {support.image ? (
            <div className="flex flex-col gap-2">
              <h3 className="flex items-center gap-1.5 text-sm font-medium">
                <ContainerIcon className="size-4" />
                修改容器镜像
              </h3>
              <div className="flex flex-wrap items-end gap-3">
                <div className="flex min-w-[180px] flex-col gap-1.5">
                  <Label htmlFor="k8s-image-container">容器</Label>
                  <Select
                    value={selectedContainer}
                    onValueChange={(value) => {
                      setSelectedContainer(value)
                      const next = containers.find((entry) => entry.name === value)
                      // Point the image field at the newly selected container's
                      // current image, so the diff starts from that container.
                      setImage(next?.image ?? "")
                    }}
                  >
                    <SelectTrigger id="k8s-image-container" className="w-full">
                      <SelectValue placeholder="选择容器" />
                    </SelectTrigger>
                    <SelectContent>
                      {containers.map((container) => (
                        <SelectItem key={container.name} value={container.name}>
                          {container.name}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                </div>
                <div className="flex min-w-[280px] flex-1 flex-col gap-1.5">
                  <Label htmlFor="k8s-image-value">新镜像</Label>
                  <Input
                    id="k8s-image-value"
                    value={image}
                    onChange={(event) => setImage(event.target.value)}
                    placeholder="ghcr.io/example/api:v2"
                    className="font-mono"
                  />
                  <span className="text-muted-foreground text-xs">
                    当前：<span className="font-mono">{currentImage || "—"}</span>
                  </span>
                </div>
                <Button
                  onClick={openImageDialog}
                  disabled={!imageChanged || writeMutation.isPending}
                  title={imageChanged ? "查看差异并确认" : "镜像未变化，无需提交"}
                >
                  修改镜像
                </Button>
              </div>
            </div>
          ) : null}

          {support.scale ? (
            <div className="flex flex-col gap-2">
              <h3 className="flex items-center gap-1.5 text-sm font-medium">
                <Scale className="size-4" />
                调整副本数
              </h3>
              <div className="flex flex-wrap items-end gap-3">
                <div className="flex min-w-[140px] flex-col gap-1.5">
                  <Label htmlFor="k8s-replicas">副本数</Label>
                  <Input
                    id="k8s-replicas"
                    type="number"
                    min={0}
                    max={1000}
                    value={replicas}
                    onChange={(event) => setReplicas(event.target.value)}
                  />
                </div>
                <div className="text-muted-foreground flex flex-col gap-0.5 pb-2 text-xs">
                  <span>
                    当前期望副本：{workload.desired_replicas}；就绪 {workload.ready_replicas}
                  </span>
                  <span>范围 0–1000</span>
                </div>
                <Button
                  onClick={openScaleDialog}
                  disabled={!replicasChanged || writeMutation.isPending}
                  title={
                    !replicasValid
                      ? "副本数必须是 0–1000 的整数"
                      : replicasChanged
                        ? "查看差异并确认"
                        : "副本数未变化，无需提交"
                  }
                >
                  调整副本数
                </Button>
              </div>
              {!replicasValid && replicas !== "" ? (
                <span className="text-destructive text-xs">
                  副本数必须是 0–1000 之间的整数
                </span>
              ) : null}
            </div>
          ) : null}

          {support.restart ? (
            <div className="flex flex-col gap-2">
              <h3 className="flex items-center gap-1.5 text-sm font-medium">
                <RotateCw className="size-4" />
                滚动重启
              </h3>
              <p className="text-muted-foreground text-sm">
                写入{" "}
                <code className="bg-muted rounded px-1">
                  kubectl.kubernetes.io/restartedAt
                </code>{" "}
                注解，与 <code className="bg-muted rounded px-1">kubectl rollout restart</code>{" "}
                同机制；GitOps 控制器会看到一次普通的 spec 变更。
              </p>
              <div>
                <Button
                  variant="outline"
                  onClick={openRestartDialog}
                  disabled={writeMutation.isPending}
                >
                  <RotateCw className="size-4" />
                  滚动重启
                </Button>
              </div>
            </div>
          ) : null}

          {resource.summary.kind === "DaemonSet" ? (
            <p className="text-muted-foreground flex items-start gap-1.5 text-xs">
              <CircleAlert className="mt-0.5 size-3.5 shrink-0" />
              DaemonSet 的副本数由节点数决定，因此不提供扩缩容；服务端也会拒绝。
            </p>
          ) : null}
        </CardContent>
      </Card>

      {result || conflict ? (
        <KubernetesWriteOutcomePanel
          clusterId={clusterId}
          kind={resource.summary.kind as KubernetesKind}
          namespace={resource.summary.namespace ?? ""}
          name={resource.summary.name}
          result={result ?? undefined}
          conflict={conflict}
          onReload={() => {
            setResult(null)
            setConflict(false)
            onReload()
          }}
        />
      ) : null}

      <KubernetesWriteConfirmDialog
        open={pending !== null}
        onOpenChange={(open) => !open && setPending(null)}
        title={pending ? mutationTitles[pending.kind] : ""}
        target={target}
        changes={pending?.changes ?? []}
        warnings={[
          "变更直接提交 Kubernetes API，用于临时验证；不是 GitOps 提交。",
          "GitOps 托管的资源可能被控制器 reconcile 回原值，本接口不会感知或告警。",
          pending?.kind === "restart"
            ? "滚动重启会逐个替换 Pod，期间服务容量下降。"
            : "提交后会重新回读对象；rollout 是否完成请以回读结果为准。",
        ]}
        pending={writeMutation.isPending}
        onConfirm={() => pending && writeMutation.mutate(pending)}
      />
    </div>
  )
}
