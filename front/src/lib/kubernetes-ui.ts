// Presentation helpers for the Kubernetes browser. URL construction lives here so
// every link and redirect agrees on the shape of a location: a cluster, a kind, a
// name and a namespace query parameter. Keeping it in one place is what makes a
// pasted URL reopen the same view.
import type { KubernetesAuthType, KubernetesKind } from "./types"

// The ten kinds the API reads, as a closed set in the order an operator browses
// them. The strings are exactly what the API accepts, so a kind can travel from a
// URL segment into a request field without a translation table that could drift.
export interface KubernetesKindMeta {
  kind: KubernetesKind
  // label is the Chinese name shown in the picker and the list heading.
  label: string
  // namespaced is false for Namespace and Node.
  namespaced: boolean
  // workload marks the kinds whose detail resolves related pods.
  workload: boolean
  // description explains what the kind is for, so the picker is self-documenting.
  description: string
}

export const kubernetesKinds: KubernetesKindMeta[] = [
  {
    kind: "Namespace",
    label: "命名空间",
    namespaced: false,
    workload: false,
    description: "集群级；命名空间列表本身用来挑选命名空间",
  },
  {
    kind: "Node",
    label: "节点",
    namespaced: false,
    workload: false,
    description: "集群级；节点就绪、容量与调度状态",
  },
  {
    kind: "Deployment",
    label: "Deployment",
    namespaced: true,
    workload: true,
    description: "无状态工作负载；可下钻到关联 Pod",
  },
  {
    kind: "StatefulSet",
    label: "StatefulSet",
    namespaced: true,
    workload: true,
    description: "有状态工作负载；可下钻到关联 Pod",
  },
  {
    kind: "DaemonSet",
    label: "DaemonSet",
    namespaced: true,
    workload: true,
    description: "每节点一个 Pod 的工作负载；可下钻到关联 Pod",
  },
  {
    kind: "Job",
    label: "Job",
    namespaced: true,
    workload: true,
    description: "一次性任务；可下钻到关联 Pod",
  },
  {
    kind: "CronJob",
    label: "CronJob",
    namespaced: true,
    workload: true,
    description: "定时任务；关联 Pod 经 Job 所有权链解析",
  },
  {
    kind: "Pod",
    label: "Pod",
    namespaced: true,
    workload: false,
    description: "最小调度单元；可查看容器日志",
  },
  {
    kind: "Service",
    label: "Service",
    namespaced: true,
    workload: false,
    description: "服务发现与端口映射",
  },
  {
    kind: "Ingress",
    label: "Ingress",
    namespaced: true,
    workload: false,
    description: "七层路由与 TLS 引用（不读取 Secret 内容）",
  },
]

export function kubernetesKindMeta(
  kind: string
): KubernetesKindMeta | undefined {
  return kubernetesKinds.find((meta) => meta.kind === kind)
}

export function isKubernetesKind(value: string): value is KubernetesKind {
  return kubernetesKinds.some((meta) => meta.kind === value)
}

export const kubernetesPaths = {
  root: "/kubernetes",
  // clusters is the cluster-connection management page. It is a static segment
  // and MUST be registered before /kubernetes/:clusterId, or the dynamic route
  // would read "clusters" as a cluster id and send the operator to a dead browser
  // view. The server refuses "clusters" as a cluster id for the same reason.
  clusters: "/kubernetes/clusters",
  cluster: (clusterId: string) => `/kubernetes/${encodeURIComponent(clusterId)}`,
  list: (clusterId: string, kind: string, namespace?: string) =>
    `/kubernetes/${encodeURIComponent(clusterId)}/${kind}${namespaceQuery(namespace)}`,
  detail: (
    clusterId: string,
    kind: string,
    name: string,
    namespace?: string
  ) =>
    `/kubernetes/${encodeURIComponent(clusterId)}/${kind}/${encodeURIComponent(name)}${namespaceQuery(namespace)}`,
}

// namespaceQuery omits an empty namespace rather than writing `?namespace=`,
// which would make two URLs for the same view.
function namespaceQuery(namespace?: string): string {
  return namespace ? `?namespace=${encodeURIComponent(namespace)}` : ""
}

// The kind shown when a cluster is opened without one. A workload is what an
// operator usually comes for, and the namespace picker fills itself in.
export const defaultKubernetesKind: KubernetesKind = "Deployment"

export type KubernetesTone = "ok" | "warn" | "bad" | "muted"

const badMarkers = [
  "failed",
  "error",
  "crashloop",
  "notready",
  "evicted",
  "oomkilled",
  "imagepull",
  "errimagepull",
  "backoff",
  "unhealthy",
  "terminated",
]

const warnMarkers = [
  "pending",
  "in_progress",
  "in progress",
  "warning",
  "schedulingdisabled",
  "unknown",
  "suspended",
  "containercreating",
  "idle",
  "no rules",
]

const okMarkers = [
  "running",
  "ready",
  "complete",
  "completed",
  "succeeded",
  "active",
  "bound",
  "healthy",
  "scheduled",
  "default backend",
]

// statusTone classifies a server-derived status string for colouring.
//
// The ready ratio is checked first because "Running 0/1 ready" contains both a
// good word and the actual problem; the ratio is the fact, the word is the phase.
export function statusTone(status: string): KubernetesTone {
  const text = status.toLowerCase()
  const ratio = /(\d+)\/(\d+) ready/.exec(text)
  if (ratio) {
    const ready = Number(ratio[1])
    const total = Number(ratio[2])
    if (total > 0 && ready < total) return ready === 0 ? "bad" : "warn"
  }
  if (badMarkers.some((marker) => text.includes(marker))) return "bad"
  if (warnMarkers.some((marker) => text.includes(marker))) return "warn"
  if (okMarkers.some((marker) => text.includes(marker))) return "ok"
  return "muted"
}

export const rolloutLabels: Record<string, string> = {
  complete: "已完成",
  in_progress: "进行中",
  failed: "失败",
  unknown: "未知",
}

export function rolloutLabel(status: string): string {
  // An empty status is "no verdict", not an empty label: returning "" here would
  // depend on every caller to substitute a placeholder, and one would forget.
  if (!status) return "—"
  return rolloutLabels[status] ?? status
}

// containerStateLabel renders the short state plus its reason, which is where a
// crash loop actually shows itself.
export function containerStateLabel(state: string, reason: string): string {
  if (reason) return `${state || "unknown"} · ${reason}`
  return state || "unknown"
}

export function eventTypeTone(type: string): KubernetesTone {
  return type.toLowerCase() === "warning" ? "warn" : "muted"
}

// formatBytes renders a byte count for the log header.
export function formatBytes(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KiB`
  return `${(bytes / (1024 * 1024)).toFixed(2)} MiB`
}

// ---- cluster connection presentation ----

// authTypeMeta names each connection method. The label is what the list and the
// form tabs show; the hint explains what the method authenticates with, so an
// operator picking one is not guessing from a bare name.
export interface KubernetesAuthTypeMeta {
  value: KubernetesAuthType
  label: string
  shortLabel: string
  hint: string
}

export const kubernetesAuthTypes: KubernetesAuthTypeMeta[] = [
  {
    value: "kubeconfig",
    label: "Kubeconfig",
    shortLabel: "Kubeconfig",
    hint: "上传或粘贴完整 kubeconfig；仅接受内联凭据，禁止 exec / auth-provider / tokenFile / 本地文件路径。",
  },
  {
    value: "api_server_token",
    label: "API Server + Bearer Token",
    shortLabel: "Bearer Token",
    hint: "直接填写 API Server 地址与 Bearer Token，可选 CA 证书；无需 kubeconfig 文件。",
  },
  {
    value: "api_server_client_cert",
    label: "API Server + 客户端证书（mTLS）",
    shortLabel: "mTLS 客户端证书",
    hint: "直接填写 API Server 地址与客户端证书 / 私钥（PEM），可选 CA 证书。",
  },
]

export function kubernetesAuthTypeMeta(
  authType: string
): KubernetesAuthTypeMeta | undefined {
  return kubernetesAuthTypes.find((meta) => meta.value === authType)
}

export function kubernetesAuthTypeLabel(authType: string): string {
  return kubernetesAuthTypeMeta(authType)?.shortLabel ?? authType
}

// kubernetesClusterTone classifies a cluster's availability for the status badge.
//
// Disabled is its own state rather than "bad": an operator turned it off on
// purpose, and colouring it like a failure would make a deliberate action look
// like an outage.
export function kubernetesClusterTone(
  enabled: boolean,
  available: boolean
): KubernetesTone {
  if (!enabled) return "muted"
  return available ? "ok" : "bad"
}

export function kubernetesClusterStatusLabel(
  enabled: boolean,
  available: boolean
): string {
  if (!enabled) return "已停用"
  return available ? "可用" : "不可用"
}

// The cluster id is an immutable slug: lowercase alphanumerics with `.`, `_` and
// `-` inside, 1–63 characters. It is validated here only to give immediate
// feedback; the server is the authority and refuses the same shape plus the
// reserved values.
export const kubernetesClusterIDPattern = /^[a-z0-9][a-z0-9._-]{0,62}$/

export function kubernetesClusterIDError(id: string): string | undefined {
  const trimmed = id.trim()
  if (!trimmed) return "集群 ID 必填"
  if (trimmed === "*") return "集群 ID 不能是通配符 *"
  if (trimmed === "clusters") return "集群 ID 不能使用保留路由段 clusters"
  if (!kubernetesClusterIDPattern.test(trimmed)) {
    return "集群 ID 只能包含小写字母、数字与 . _ -，以字母或数字开头，最长 63 个字符"
  }
  return undefined
}
