// Presentation and diff helpers for the temporary-mutation flow.
//
// Everything here is pure so the confirmation dialog's "what will change" text and
// the Ingress route comparison can be verified without a browser. That matters
// because these strings are the operator's only warning before a write reaches a
// cluster: a diff that silently omits a removed route is worse than no diff.
import type {
  KubernetesFieldChange,
  KubernetesIngressDetail,
  KubernetesIngressRoute,
  KubernetesKind,
  KubernetesResource,
  KubernetesRolloutStatus,
} from "./types"

// ---- permission ----
//
// The console permission is derived from the session role, matching
// k8s.ConsoleRolePermission on the server: admin and k8s_operator may write,
// k8s_viewer may only read. The server enforces this; the UI mirrors it so an
// operator is not offered a button that is guaranteed to fail. A missing or
// unrecognised role yields none, which hides the controls rather than showing a
// dead one.
export type KubernetesPermission = "none" | "read" | "write"

export function consoleKubernetesPermission(
  role: string | undefined
): KubernetesPermission {
  switch (role) {
    case "admin":
    case "k8s_operator":
      return "write"
    case "k8s_viewer":
      return "read"
    default:
      return "none"
  }
}

export function canWriteKubernetes(role: string | undefined): boolean {
  return consoleKubernetesPermission(role) === "write"
}

// ---- which mutations a kind supports ----
//
// This mirrors the server's write matrix exactly: DaemonSet replicas are managed
// by the node count, so scaling it is refused server-side and must not be offered
// here. Showing the control and then failing would teach an operator to distrust
// the other controls.
export interface KubernetesMutationSupport {
  image: boolean
  scale: boolean
  restart: boolean
  ingressRoute: boolean
}

const workloadMutations: Record<string, KubernetesMutationSupport> = {
  Deployment: { image: true, scale: true, restart: true, ingressRoute: false },
  StatefulSet: { image: true, scale: true, restart: true, ingressRoute: false },
  DaemonSet: { image: true, scale: false, restart: true, ingressRoute: false },
}

export function kubernetesMutationSupport(
  kind: KubernetesKind
): KubernetesMutationSupport {
  if (kind === "Ingress") {
    return { image: false, scale: false, restart: false, ingressRoute: true }
  }
  return (
    workloadMutations[kind] ?? {
      image: false,
      scale: false,
      restart: false,
      ingressRoute: false,
    }
  )
}

// ---- workload diffs ----

// imageDiff is the field change an image update will produce. The field name
// matches the server's audit rendering (`containers[app].image`) so the
// confirmation dialog and the audit row describe the same field identically.
export function imageDiff(
  containerName: string,
  currentImage: string,
  nextImage: string
): KubernetesFieldChange {
  return {
    field: `containers[${containerName}].image`,
    before: currentImage,
    after: nextImage,
  }
}

export function scaleDiff(
  currentReplicas: number,
  nextReplicas: number
): KubernetesFieldChange {
  return {
    field: "replicas",
    before: String(currentReplicas),
    after: String(nextReplicas),
  }
}

// restartDiff describes a rolling restart. The "after" value is the annotation the
// server writes, which is a timestamp it chooses, so the dialog states the intent
// rather than inventing a value that will not match.
export function restartDiff(
  restartAnnotationBefore: string
): KubernetesFieldChange {
  return {
    field: "template.annotations[kubectl.kubernetes.io/restartedAt]",
    before: restartAnnotationBefore,
    after: "（提交时写入当前时间）",
  }
}

// restartAnnotationValue reads the current restartedAt value.
//
// The annotation lives on the pod template (spec.template.metadata.annotations), not
// on the object's own metadata, so the top-level annotations map never contains it.
// Reading the top-level map here made the confirmation dialog's "before" value always
// render as "—" even for a workload that had been restarted. The server now reports
// the value on the workload block, which is what this reads.
export function restartAnnotationValue(
  workload: { restarted_at?: string } | undefined
): string {
  if (!workload) return ""
  return workload.restarted_at ?? ""
}

// ---- Ingress route rendering and diff ----
//
// The server replaces spec.rules and spec.tls wholesale, so the confirmation
// dialog has to show the complete before and after route. Rendering it as a
// normalised string (one line per rule and per TLS block) makes a removed route
// visible instead of hiding it in a nested array the operator has to compare by
// eye.

export function renderIngressRoute(route: KubernetesIngressRoute): string {
  const lines: string[] = []
  for (const rule of route.rules) {
    const host = rule.host || "*"
    if (rule.paths.length === 0) {
      lines.push(`${host}  （无 path）`)
      continue
    }
    for (const path of rule.paths) {
      const backend = path.backend
      const target = backend
        ? `${backend.service_name}:${backend.service_port_name || backend.service_port || "?"}`
        : "（无后端）"
      lines.push(`${host}${path.path || "/"} ${path.path_type || "?"} → ${target}`)
    }
  }
  for (const block of route.tls) {
    const hosts = block.hosts.length > 0 ? block.hosts.join(",") : "（无 host）"
    lines.push(`TLS ${hosts} → ${block.secret_name || "（无 secretName）"}`)
  }
  return lines.join("\n")
}

export function ingressRouteFromDetail(
  detail: KubernetesIngressDetail
): KubernetesIngressRoute {
  return {
    rules: detail.rules.map((rule) => ({
      host: rule.host,
      paths: rule.paths.map((path) => ({
        path: path.path,
        path_type: path.path_type,
        backend: path.backend
          ? {
              service_name: path.backend.service_name,
              service_port: path.backend.service_port,
              service_port_name: path.backend.service_port_name,
            }
          : undefined,
      })),
    })),
    tls: detail.tls.map((block) => ({
      hosts: [...block.hosts],
      secret_name: block.secret_name,
    })),
  }
}

// ingressRouteDiff produces the before/after pair for the confirmation dialog.
//
// It compares the rendered routes rather than deep-equalling objects: the server
// renders the audit value the same way, so a diff that says "changed" here matches
// an audit row that says the same. A no-op edit returns null so the caller can
// refuse to submit a write that would change nothing.
export function ingressRouteDiff(
  before: KubernetesIngressRoute,
  after: KubernetesIngressRoute
): KubernetesFieldChange | null {
  const beforeText = renderIngressRoute(before)
  const afterText = renderIngressRoute(after)
  if (beforeText === afterText) return null
  return { field: "spec.rules+spec.tls", before: beforeText, after: afterText }
}

// diffRouteLines splits two rendered routes into per-line add/remove/keep rows so
// the dialog can show a real diff instead of two blocks the operator must compare
// by eye. Line order is preserved; a line present in both is "kept".
export type RouteDiffLineKind = "kept" | "removed" | "added"

export interface RouteDiffLine {
  kind: RouteDiffLineKind
  text: string
}

export function diffRouteLines(
  before: string,
  after: string
): RouteDiffLine[] {
  const beforeLines = before === "" ? [] : before.split("\n")
  const afterLines = after === "" ? [] : after.split("\n")
  const rows: RouteDiffLine[] = []

  // A multiset walk rather than an LCS: route lines are short, duplicates are
  // possible (the same path under two hosts renders differently, but two
  // identical TLS blocks do not), and a count-preserving walk shows every line
  // exactly once on each side. That is the property an operator needs — "did this
  // line survive?" — not minimal edit distance.
  const remainingAfter = [...afterLines]
  for (const line of beforeLines) {
    const index = remainingAfter.indexOf(line)
    if (index >= 0) {
      remainingAfter.splice(index, 1)
      rows.push({ kind: "kept", text: line })
    } else {
      rows.push({ kind: "removed", text: line })
    }
  }
  for (const line of remainingAfter) {
    rows.push({ kind: "added", text: line })
  }
  return rows
}

// ---- write outcome presentation ----

// WorkloadRolloutView is the polling-relevant slice of a workload, in the shape
// both the write outcome and a detail read can produce.
//
// A detail read carries generation on the summary but not observed_generation, so
// polling is driven by the derived rollout_status and the replica counters rather
// than by a generation comparison the read cannot make. That is the honest signal
// available: "complete" means the counters agree, anything else means the rollout
// is still moving.
export interface WorkloadRolloutView {
  desiredReplicas: number
  updatedReplicas: number
  readyReplicas: number
  availableReplicas: number
  status: string
}

// rolloutProgress is the human-readable replica progress at read-back time. It is
// shown next to "API accepted" so the operator can see the write landed without
// being told the rollout finished.
export function rolloutProgress(
  rollout: KubernetesRolloutStatus | undefined
): string {
  if (!rollout) return "—"
  return `${rollout.ready_replicas}/${rollout.desired_replicas} ready`
}

// rolloutConverged reports whether the controller has observed this write. A
// trailing observed_generation means the change has not been picked up yet, which
// is why polling continues.
export function rolloutConverged(
  rollout: KubernetesRolloutStatus | undefined
): boolean {
  if (!rollout) return true
  return (
    rollout.status === "complete" &&
    rollout.observed_generation >= rollout.generation
  )
}

// shouldPollRollout decides whether the post-write view keeps refreshing. It stops
// as soon as the rollout is complete, so a finished write does not poll forever,
// and it never polls without a rollout block (an Ingress has none).
export function shouldPollRollout(
  rollout: WorkloadRolloutView | undefined
): boolean {
  if (!rollout) return false
  return rollout.status !== "complete"
}

// workloadRolloutViewFromDetail projects a detail response onto the polling view.
// It is exported so the outcome panel and any future progress view derive the
// signal the same way.
export function workloadRolloutViewFromDetail(
  resource: KubernetesResource | undefined
): WorkloadRolloutView | undefined {
  const workload = resource?.workload
  if (!workload) return undefined
  return {
    desiredReplicas: workload.desired_replicas,
    updatedReplicas: workload.updated_replicas,
    readyReplicas: workload.ready_replicas,
    availableReplicas: workload.available_replicas,
    status: workload.rollout_status,
  }
}

// ---- Ingress editing ----
//
// The editor works on a draft route the operator can add rows to and remove rows
// from. These helpers keep the draft structurally valid so the dialog can show
// real errors before the request is made.

export const ingressPathTypes = ["Prefix", "Exact", "ImplementationSpecific"]

export function emptyIngressPath() {
  return {
    path: "/",
    path_type: "Prefix",
    backend: {
      service_name: "",
      service_port: 0,
      service_port_name: "",
    },
  }
}

// validateIngressDraft mirrors the server's validateIngressRoute so the operator
// sees the same rejections in the dialog instead of after submitting. It is not a
// substitute for the server's check — that still runs — but it means an obvious
// mistake never costs a round trip.
export function validateIngressDraft(route: KubernetesIngressRoute): string[] {
  const errors: string[] = []
  if (route.rules.length === 0) {
    errors.push("至少需要一条路由规则（后端不接受无规则 Ingress）")
  }
  route.rules.forEach((rule, ruleIndex) => {
    const host = rule.host.trim()
    if (host !== "" && !isValidIngressHost(host)) {
      errors.push(`规则 ${ruleIndex + 1}：host「${rule.host}」不是合法的 DNS 名称`)
    }
    if (rule.paths.length === 0) {
      errors.push(`规则 ${ruleIndex + 1}：至少需要一个 path`)
    }
    rule.paths.forEach((path, pathIndex) => {
      const label = `规则 ${ruleIndex + 1} path ${pathIndex + 1}`
      if (!path.path.startsWith("/")) {
        errors.push(`${label}：path 必须以 / 开头`)
      }
      if (!ingressPathTypes.includes(path.path_type)) {
        errors.push(`${label}：pathType 必须是 Prefix、Exact 或 ImplementationSpecific`)
      }
      if (path.backend?.service_name.trim() === "" || !path.backend) {
        errors.push(`${label}：必须填写后端 Service 名称`)
      }
      const port = path.backend?.service_port ?? 0
      const portName = path.backend?.service_port_name?.trim() ?? ""
      if (port <= 0 && portName === "") {
        errors.push(`${label}：必须填写后端端口号或端口名`)
      }
      if (port > 0 && portName !== "") {
        errors.push(`${label}：端口号与端口名只能填一个`)
      }
      if (port < 0 || port > 65535) {
        errors.push(`${label}：端口号必须在 0–65535 之间`)
      }
    })
  })
  route.tls.forEach((block, index) => {
    if (block.secret_name.trim() === "") {
      errors.push(`TLS ${index + 1}：必须填写 Secret 引用名`)
    }
    if (block.hosts.some((host) => host.trim() === "")) {
      errors.push(`TLS ${index + 1}：host 不能为空`)
    }
  })
  return errors
}

// isValidIngressHost accepts a DNS name or a wildcard DNS name, matching the
// server's validHost. It deliberately rejects an IP address and a bare "*",
// because neither is a host an Ingress rule can match.
function isValidIngressHost(host: string): boolean {
  const trimmed = host.startsWith("*.") ? host.slice(2) : host
  if (trimmed === "" || trimmed.length > 253) return false
  if (trimmed === "*") return false
  // An IPv4 literal matches the label pattern below (four numeric labels), so it
  // must be rejected explicitly. The server's validHost rejects it via net.ParseIP,
  // and a host that the dialog accepts but the server refuses would be a confusing
  // failure at submit time.
  if (/^\d{1,3}(\.\d{1,3}){3}$/.test(trimmed)) return false
  const labels = trimmed.split(".")
  return labels.every(
    (label) =>
      label.length > 0 &&
      label.length <= 63 &&
      /^[a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?$/.test(label)
  )
}

// ---- target description ----
//
// Every confirmation dialog names the cluster by id and display name, the
// namespace, and the resource. A write is only safe if the operator can see which
// cluster it lands in; the id is what the request actually carries, so both are
// shown.
export interface KubernetesWriteTargetDescription {
  clusterId: string
  clusterName: string
  namespace: string
  kind: string
  name: string
}

export function describeWriteTarget(
  input: KubernetesWriteTargetDescription
): string {
  const scope = input.namespace ? `${input.namespace}/` : "集群级/"
  return `${input.clusterName}（${input.clusterId}） · ${scope}${input.name} · ${input.kind}`
}

// resourceWriteTarget pulls the version a write must echo back out of a detail
// response. Returning undefined for a missing version lets the caller refuse to
// open the dialog rather than submitting a write the server will reject.
export function resourceWriteTarget(
  resource: KubernetesResource
): { namespace: string; name: string; resource_version: string } | undefined {
  if (!resource.summary.resource_version) return undefined
  return {
    namespace: resource.summary.namespace ?? "",
    name: resource.summary.name,
    resource_version: resource.summary.resource_version,
  }
}
