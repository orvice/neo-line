import { useState } from "react"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import {
  CircleAlert,
  Globe,
  Lock,
  Plus,
  RotateCcw,
  ShieldAlert,
  Trash2,
} from "lucide-react"
import { toast } from "sonner"

import { ApiError } from "@/lib/api"
import {
  isKubernetesVersionConflict,
  kubernetesQueryKeys,
  updateIngress,
} from "@/lib/kubernetes-api"
import {
  emptyIngressPath,
  ingressPathTypes,
  ingressRouteDiff,
  ingressRouteFromDetail,
  renderIngressRoute,
  resourceWriteTarget,
  validateIngressDraft,
} from "@/lib/kubernetes-write"
import type {
  KubernetesIngressRoute,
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

// KubernetesIngressMutations edits an existing Ingress's routing.
//
// The server replaces spec.rules and spec.tls wholesale rather than patching them,
// so this editor edits the complete route and the dialog shows the complete before
// and after. That is deliberate: a partial submission would delete the routes the
// operator did not mention, and the only defence is showing exactly what will be
// removed before it is removed.
export function KubernetesIngressMutations({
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
  onReload: () => void
}) {
  const queryClient = useQueryClient()
  const ingress = resource.ingress
  const baseline = ingress ? ingressRouteFromDetail(ingress) : undefined

  const [draft, setDraft] = useState<KubernetesIngressRoute | undefined>(baseline)
  const [confirmOpen, setConfirmOpen] = useState(false)
  const [result, setResult] = useState<KubernetesWriteResult | null>(null)
  // conflict records that the write was refused for a stale resource_version, so the
  // panel renders the explicit "reload latest state" notice rather than the handler
  // discarding the result and reloading silently.
  const [conflict, setConflict] = useState(false)

  // The draft is seeded from a specific version of the object. A reload brings a
  // new version, and the draft must follow it: an edit computed against a version
  // that no longer exists would be submitted with a stale resource_version and
  // rejected, or worse, would silently describe routes the object no longer has.
  //
  // The seeding version is tracked in state and compared during render, which is
  // the documented way to reset derived state when an input changes: React
  // re-renders immediately without committing the stale draft, so no frame shows
  // the old route under the new version. Comparing the version (not the object
  // identity) keeps an in-progress edit alive across re-renders that did not
  // actually reload anything.
  const baselineVersion = resource.summary.resource_version
  const [seededVersion, setSeededVersion] = useState(baselineVersion)
  if (seededVersion !== baselineVersion) {
    setSeededVersion(baselineVersion)
    setDraft(ingress ? ingressRouteFromDetail(ingress) : undefined)
  }

  const writeMutation = useMutation({
    mutationFn: async (): Promise<KubernetesWriteResult> => {
      const target = resourceWriteTarget(resource)
      if (!target) throw new Error("缺少 resource_version，无法提交写操作")
      if (!draft) throw new Error("没有可提交的路由")
      return updateIngress({
        target: { cluster_id: clusterId, ...target },
        route: draft,
      })
    },
    onSuccess: (res) => {
      setConfirmOpen(false)
      setConflict(false)
      setResult(res)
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
      toast.success("Ingress 路由已提交并被 API 受理")
      onReload()
    },
    onError: (err) => {
      setConfirmOpen(false)
      setResult(null)
      if (isKubernetesVersionConflict(err)) {
        // A conflict is not a retry. The notice explains it and offers exactly one
        // next step — reload — so the operator decides when to discard their draft.
        setConflict(true)
        return
      }
      setConflict(false)
      toast.error(err instanceof ApiError ? err.message : "提交失败")
    },
  })

  if (!ingress || !baseline || !draft) return null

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

  const diff = ingressRouteDiff(baseline, draft)
  const errors = validateIngressDraft(draft)
  const dirty = diff !== null

  function updateRule(ruleIndex: number, updater: (rule: KubernetesIngressRoute["rules"][number]) => void) {
    setDraft((current) => {
      if (!current) return current
      const rules = current.rules.map((rule, index) => {
        if (index !== ruleIndex) return rule
        const next = {
          ...rule,
          paths: rule.paths.map((path) => ({
            ...path,
            backend: path.backend ? { ...path.backend } : undefined,
          })),
          host: rule.host,
        }
        updater(next)
        return next
      })
      return { ...current, rules }
    })
  }

  function updatePath(
    ruleIndex: number,
    pathIndex: number,
    updater: (path: KubernetesIngressRoute["rules"][number]["paths"][number]) => void
  ) {
    updateRule(ruleIndex, (rule) => {
      rule.paths = rule.paths.map((path, index) => {
        if (index !== pathIndex) return path
        const next = { ...path, backend: path.backend ? { ...path.backend } : undefined }
        updater(next)
        return next
      })
    })
  }

  function addRule() {
    setDraft((current) =>
      current
        ? {
            ...current,
            rules: [
              ...current.rules,
              { host: "", paths: [emptyIngressPath()] },
            ],
          }
        : current
    )
  }

  function removeRule(ruleIndex: number) {
    setDraft((current) =>
      current
        ? { ...current, rules: current.rules.filter((_, index) => index !== ruleIndex) }
        : current
    )
  }

  function addPath(ruleIndex: number) {
    updateRule(ruleIndex, (rule) => {
      rule.paths = [...rule.paths, emptyIngressPath()]
    })
  }

  function removePath(ruleIndex: number, pathIndex: number) {
    updateRule(ruleIndex, (rule) => {
      rule.paths = rule.paths.filter((_, index) => index !== pathIndex)
    })
  }

  function addTLS() {
    setDraft((current) =>
      current
        ? { ...current, tls: [...current.tls, { hosts: [""], secret_name: "" }] }
        : current
    )
  }

  function removeTLS(index: number) {
    setDraft((current) =>
      current ? { ...current, tls: current.tls.filter((_, i) => i !== index) } : current
    )
  }

  const target = `${clusterName}（${clusterId}） · ${resource.summary.namespace ?? ""}/${
    resource.summary.name
  } · Ingress`

  return (
    <div className="flex flex-col gap-4">
      <Card>
        <CardHeader className="flex-row items-start justify-between gap-3">
          <div className="flex flex-col gap-1">
            <CardTitle className="flex items-center gap-1.5">
              <Globe className="size-4" />
              编辑路由与 TLS
            </CardTitle>
            <p className="text-muted-foreground text-sm">
              服务端<strong>整体替换</strong>{" "}
              <code className="bg-muted rounded px-1">spec.rules</code> 与{" "}
              <code className="bg-muted rounded px-1">spec.tls</code>；
              <code className="bg-muted rounded px-1">ingressClassName</code>、注解、标签与默认后端会保留。
              此处未列出的规则将被移除，确认弹窗会逐行标出。
            </p>
          </div>
          <div className="flex items-center gap-2">
            <Button
              variant="outline"
              size="sm"
              onClick={() => setDraft(ingressRouteFromDetail(ingress))}
              disabled={!dirty || writeMutation.isPending}
              title="放弃当前编辑，恢复为回读到的路由"
            >
              <RotateCcw className="size-4" />
              还原
            </Button>
            <Button
              size="sm"
              onClick={() => setConfirmOpen(true)}
              disabled={!dirty || writeMutation.isPending}
              title={dirty ? "查看差异并确认" : "路由未变化，无需提交"}
            >
              提交路由变更
            </Button>
          </div>
        </CardHeader>
        <CardContent className="flex flex-col gap-6">
          {errors.length > 0 ? (
            <div className="flex flex-col gap-1 rounded-md bg-destructive/10 px-3 py-2 text-sm">
              <span className="text-destructive flex items-center gap-1.5 font-medium">
                <CircleAlert className="size-4" />
                草稿存在 {errors.length} 个问题（服务端也会拒绝）
              </span>
              <ul className="text-destructive ml-4 list-disc text-xs">
                {errors.map((error) => (
                  <li key={error}>{error}</li>
                ))}
              </ul>
            </div>
          ) : null}

          <div className="flex flex-col gap-4">
            <div className="flex items-center justify-between">
              <h3 className="text-sm font-medium">路由规则</h3>
              <Button variant="outline" size="sm" onClick={addRule}>
                <Plus className="size-4" />
                添加规则
              </Button>
            </div>

            {draft.rules.length === 0 ? (
              <p className="text-muted-foreground text-sm">
                没有路由规则。后端拒绝无规则的 Ingress，请至少添加一条。
              </p>
            ) : null}

            {draft.rules.map((rule, ruleIndex) => (
              <div
                key={ruleIndex}
                className="flex flex-col gap-3 rounded-md border p-3"
              >
                <div className="flex flex-wrap items-end gap-3">
                  <div className="flex min-w-[220px] flex-1 flex-col gap-1.5">
                    <Label htmlFor={`k8s-ingress-host-${ruleIndex}`}>
                      Host（留空匹配所有 host）
                    </Label>
                    <Input
                      id={`k8s-ingress-host-${ruleIndex}`}
                      value={rule.host}
                      onChange={(event) =>
                        updateRule(ruleIndex, (next) => {
                          next.host = event.target.value
                        })
                      }
                      placeholder="api.example.com"
                      className="font-mono"
                    />
                  </div>
                  <Button
                    variant="ghost"
                    size="icon"
                    onClick={() => removeRule(ruleIndex)}
                    title="删除该规则"
                  >
                    <Trash2 className="text-destructive size-4" />
                  </Button>
                </div>

                <div className="flex flex-col gap-2">
                  {rule.paths.map((path, pathIndex) => (
                    <div
                      key={pathIndex}
                      className="bg-surface-recessed flex flex-col gap-2 rounded-md p-2.5"
                    >
                      <div className="flex flex-wrap items-end gap-2">
                        <div className="flex min-w-[120px] flex-1 flex-col gap-1">
                          <Label className="text-xs">Path</Label>
                          <Input
                            value={path.path}
                            onChange={(event) =>
                              updatePath(ruleIndex, pathIndex, (next) => {
                                next.path = event.target.value
                              })
                            }
                            placeholder="/api"
                            className="h-8 font-mono text-sm"
                          />
                        </div>
                        <div className="flex min-w-[150px] flex-col gap-1">
                          <Label className="text-xs">PathType</Label>
                          <Select
                            value={path.path_type}
                            onValueChange={(value) =>
                              updatePath(ruleIndex, pathIndex, (next) => {
                                next.path_type = value
                              })
                            }
                          >
                            <SelectTrigger className="h-8 w-full">
                              <SelectValue />
                            </SelectTrigger>
                            <SelectContent>
                              {ingressPathTypes.map((type) => (
                                <SelectItem key={type} value={type}>
                                  {type}
                                </SelectItem>
                              ))}
                            </SelectContent>
                          </Select>
                        </div>
                        <div className="flex min-w-[140px] flex-1 flex-col gap-1">
                          <Label className="text-xs">后端 Service</Label>
                          <Input
                            value={path.backend?.service_name ?? ""}
                            onChange={(event) =>
                              updatePath(ruleIndex, pathIndex, (next) => {
                                next.backend = {
                                  service_name: event.target.value,
                                  service_port: next.backend?.service_port ?? 0,
                                  service_port_name:
                                    next.backend?.service_port_name ?? "",
                                }
                              })
                            }
                            placeholder="api"
                            className="h-8 font-mono text-sm"
                          />
                        </div>
                        <div className="flex w-[100px] flex-col gap-1">
                          <Label className="text-xs">端口号</Label>
                          <Input
                            type="number"
                            min={0}
                            max={65535}
                            value={path.backend?.service_port || ""}
                            onChange={(event) =>
                              updatePath(ruleIndex, pathIndex, (next) => {
                                next.backend = {
                                  service_name: next.backend?.service_name ?? "",
                                  service_port: Number(event.target.value) || 0,
                                  service_port_name:
                                    next.backend?.service_port_name ?? "",
                                }
                              })
                            }
                            placeholder="80"
                            className="h-8 font-mono text-sm"
                          />
                        </div>
                        <div className="flex min-w-[110px] flex-col gap-1">
                          <Label className="text-xs">端口名</Label>
                          <Input
                            value={path.backend?.service_port_name ?? ""}
                            onChange={(event) =>
                              updatePath(ruleIndex, pathIndex, (next) => {
                                next.backend = {
                                  service_name: next.backend?.service_name ?? "",
                                  service_port: next.backend?.service_port ?? 0,
                                  service_port_name: event.target.value,
                                }
                              })
                            }
                            placeholder="http"
                            className="h-8 font-mono text-sm"
                          />
                        </div>
                        <Button
                          variant="ghost"
                          size="icon"
                          onClick={() => removePath(ruleIndex, pathIndex)}
                          title="删除该 path"
                        >
                          <Trash2 className="text-destructive size-3.5" />
                        </Button>
                      </div>
                    </div>
                  ))}
                  <div>
                    <Button
                      variant="outline"
                      size="sm"
                      onClick={() => addPath(ruleIndex)}
                    >
                      <Plus className="size-3.5" />
                      添加 path
                    </Button>
                  </div>
                </div>
              </div>
            ))}
          </div>

          <div className="flex flex-col gap-3">
            <div className="flex items-center justify-between">
              <h3 className="flex items-center gap-1.5 text-sm font-medium">
                <Lock className="size-4" />
                TLS 引用
              </h3>
              <Button variant="outline" size="sm" onClick={addTLS}>
                <Plus className="size-4" />
                添加 TLS
              </Button>
            </div>
            <p className="text-muted-foreground text-xs">
              只填写 Secret 的<strong>引用名</strong>；Secret 内容不会被读取或返回。
            </p>
            {draft.tls.length === 0 ? (
              <p className="text-muted-foreground text-sm">未配置 TLS</p>
            ) : null}
            {draft.tls.map((block, index) => (
              <div
                key={index}
                className="flex flex-wrap items-end gap-2 rounded-md border p-3"
              >
                <div className="flex min-w-[240px] flex-1 flex-col gap-1.5">
                  <Label className="text-xs">Hosts（逗号分隔）</Label>
                  <Input
                    value={block.hosts.join(",")}
                    onChange={(event) =>
                      setDraft((current) =>
                        current
                          ? {
                              ...current,
                              tls: current.tls.map((entry, i) =>
                                i === index
                                  ? {
                                      ...entry,
                                      hosts: event.target.value.split(",").map((h) => h.trim()),
                                    }
                                  : entry
                              ),
                            }
                          : current
                      )
                    }
                    placeholder="api.example.com"
                    className="font-mono"
                  />
                </div>
                <div className="flex min-w-[220px] flex-1 flex-col gap-1.5">
                  <Label className="text-xs">Secret 引用名</Label>
                  <Input
                    value={block.secret_name}
                    onChange={(event) =>
                      setDraft((current) =>
                        current
                          ? {
                              ...current,
                              tls: current.tls.map((entry, i) =>
                                i === index
                                  ? { ...entry, secret_name: event.target.value }
                                  : entry
                              ),
                            }
                          : current
                      )
                    }
                    placeholder="example-tls"
                    className="font-mono"
                  />
                </div>
                <Button
                  variant="ghost"
                  size="icon"
                  onClick={() => removeTLS(index)}
                  title="删除该 TLS 块"
                >
                  <Trash2 className="text-destructive size-4" />
                </Button>
              </div>
            ))}
          </div>

          {dirty ? (
            <div className="flex flex-col gap-1">
              <span className="text-muted-foreground text-xs">
                提交后的完整路由（预览）
              </span>
              <pre className="bg-surface-recessed overflow-x-auto rounded-md p-3 font-mono text-xs whitespace-pre-wrap">
                {renderIngressRoute(draft)}
              </pre>
            </div>
          ) : (
            <p className="text-muted-foreground text-sm">
              路由与 TLS 均未变化。编辑后再提交。
            </p>
          )}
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
        open={confirmOpen}
        onOpenChange={setConfirmOpen}
        title="确认替换 Ingress 路由与 TLS"
        target={target}
        changes={diff ? [diff] : []}
        routeDiff={
          diff
            ? {
                before: renderIngressRoute(baseline),
                after: renderIngressRoute(draft),
              }
            : null
        }
        warnings={[
          "服务端整体替换 spec.rules 与 spec.tls：未在此处列出的规则会被移除。",
          "变更直接提交 Kubernetes API，用于临时验证；GitOps 托管的资源按既有流程处理。",
          "本接口不验证流量是否生效，请操作者自行验证。",
        ]}
        errors={errors}
        pending={writeMutation.isPending}
        onConfirm={() => writeMutation.mutate()}
      />
    </div>
  )
}
