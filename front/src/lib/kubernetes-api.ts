// Client for the KubernetesService read API. It lives beside lib/api.ts and
// reuses its transport, interceptor and error normalization, so the generated
// service stays out of the shared module and inherits the same Bearer token and
// session-expiry handling.
import { createClient } from "@connectrpc/connect"
import { timestampDate } from "@bufbuild/protobuf/wkt"
import type { Timestamp } from "@bufbuild/protobuf/wkt"

import { call, transport } from "@/lib/api"
import { ApiError } from "@/lib/api"
import {
  KubernetesService,
  type KubernetesCluster as PbKubernetesCluster,
  type KubernetesContainer as PbKubernetesContainer,
  type KubernetesEvent as PbKubernetesEvent,
  type KubernetesFieldChange as PbKubernetesFieldChange,
  type KubernetesResource as PbKubernetesResource,
  type KubernetesResourceSummary as PbKubernetesResourceSummary,
  type KubernetesRolloutStatus as PbKubernetesRolloutStatus,
  type KubernetesWriteOutcome as PbKubernetesWriteOutcome,
} from "@/gen/neoline/v1/kubernetes_pb"
import {
  KubernetesClusterService,
  type KubernetesClusterConfig as PbKubernetesClusterConfig,
} from "@/gen/neoline/v1/kubernetes_cluster_pb"
import type {
  KubernetesAuthType,
  KubernetesCluster,
  KubernetesClusterConfig,
  KubernetesClusterInput,
  KubernetesClusterTestResult,
  KubernetesContainer,
  KubernetesEvent,
  KubernetesFieldChange,
  KubernetesIngressDetail,
  KubernetesIngressRoute,
  KubernetesKind,
  KubernetesPodLogs,
  KubernetesResource,
  KubernetesResourceSummary,
  KubernetesRolloutStatus,
  KubernetesWriteResult,
  KubernetesWriteTarget,
  KubeconfigContexts,
  RestartWorkloadInput,
  ScaleWorkloadInput,
  UpdateIngressInput,
  UpdateWorkloadImageInput,
} from "@/lib/types"

const kubernetesClient = createClient(KubernetesService, transport)

// The cluster-connection management client. It is a separate generated service
// because the server gates it on the admin role: mixing it into the browser
// client would make an admin-only surface reachable from a k8s_viewer's session
// without the server ever being asked.
const kubernetesClusterClient = createClient(KubernetesClusterService, transport)

// The server caps a page at 200; asking for the cap keeps one screen of a
// namespace in a single round trip.
export const KUBERNETES_PAGE_SIZE = 200

// Query keys always name the cluster, and name the namespace for the namespaced
// kinds. Including both is what makes a cluster switch a different cache entry
// rather than a stale one: without cluster_id, switching clusters would serve the
// previous cluster's rows from cache under the new cluster's name.
export const kubernetesQueryKeys = {
  clusters: ["kubernetes", "clusters"] as const,
  // clusterConfigs is the admin management view: every stored cluster including
  // disabled and unusable ones, with its availability. It is separate from
  // `clusters` because the two answer different questions — `clusters` is what
  // this session may browse, `clusterConfigs` is what exists — and a write
  // invalidates both so the browser and the MCP token picker stay in step.
  clusterConfigs: ["kubernetes", "cluster-configs"] as const,
  // The namespace list is read from the Namespace kind, so it shares that cache
  // entry instead of duplicating the request.
  resources: (clusterId: string, kind: string, namespace: string) =>
    ["kubernetes", "resources", clusterId, kind, namespace] as const,
  resource: (clusterId: string, kind: string, namespace: string, name: string) =>
    ["kubernetes", "resource", clusterId, kind, namespace, name] as const,
  events: (
    clusterId: string,
    kind: string,
    namespace: string,
    name: string,
    uid: string
  ) => ["kubernetes", "events", clusterId, kind, namespace, name, uid] as const,
  podLogs: (
    clusterId: string,
    namespace: string,
    podName: string,
    container: string,
    previous: boolean,
    tailLines: number
  ) =>
    [
      "kubernetes",
      "pod-logs",
      clusterId,
      namespace,
      podName,
      container,
      previous,
      tailLines,
    ] as const,
}

function iso(ts?: Timestamp): string | undefined {
  // A zero timestamp means "never", which the UI renders as an em dash rather
  // than 1970.
  if (!ts || (ts.seconds === 0n && ts.nanos === 0)) return undefined
  return timestampDate(ts).toISOString()
}

function clusterFromProto(cluster: PbKubernetesCluster): KubernetesCluster {
  return {
    id: cluster.id,
    name: cluster.name,
    server_host: cluster.serverHost,
  }
}

function summaryFromProto(row: PbKubernetesResourceSummary): KubernetesResourceSummary {
  return {
    kind: row.kind,
    name: row.name,
    namespace: row.namespace || undefined,
    uid: row.uid,
    resource_version: row.resourceVersion,
    generation: Number(row.generation),
    created_at: iso(row.createdAt),
    labels: Object.keys(row.labels).length ? row.labels : undefined,
    status: row.status,
    images: row.images,
    node_name: row.nodeName || undefined,
  }
}

function containerFromProto(container: PbKubernetesContainer): KubernetesContainer {
  return {
    name: container.name,
    image: container.image,
    ready: container.ready,
    restart_count: container.restartCount,
    state: container.state,
    reason: container.reason,
  }
}

function resourceFromProto(resource: PbKubernetesResource): KubernetesResource {
  if (!resource.summary) throw new Error("服务端未返回资源摘要")
  const out: KubernetesResource = {
    summary: summaryFromProto(resource.summary),
    annotations: Object.keys(resource.annotations).length
      ? resource.annotations
      : undefined,
    related_pods: resource.relatedPods.map(summaryFromProto),
  }
  if (resource.workload) {
    out.workload = {
      containers: resource.workload.containers.map(containerFromProto),
      desired_replicas: resource.workload.desiredReplicas,
      ready_replicas: resource.workload.readyReplicas,
      available_replicas: resource.workload.availableReplicas,
      updated_replicas: resource.workload.updatedReplicas,
      strategy: resource.workload.strategy,
      selector: resource.workload.selector,
      rollout_status: resource.workload.rolloutStatus,
      // restarted_at is the pod template's restartedAt annotation, reported on the
      // workload block because it does not live on the object's own metadata.
      // Without this copy the browser never sees it, and the restart confirmation's
      // "before" value renders as "—" even for a workload that was restarted.
      restarted_at: resource.workload.restartedAt || undefined,
    }
  }
  if (resource.pod) {
    out.pod = {
      phase: resource.pod.phase,
      node_name: resource.pod.nodeName,
      pod_ip: resource.pod.podIp,
      host_ip: resource.pod.hostIp,
      containers: resource.pod.containers.map(containerFromProto),
      init_containers: resource.pod.initContainers.map(containerFromProto),
      conditions: resource.pod.conditions.map((condition) => ({
        type: condition.type,
        status: condition.status,
        reason: condition.reason,
        message: condition.message,
      })),
      qos_class: resource.pod.qosClass,
      restart_count: resource.pod.restartCount,
      owner_kind: resource.pod.ownerKind,
      owner_name: resource.pod.ownerName,
    }
  }
  if (resource.service) {
    out.service = {
      type: resource.service.type,
      cluster_ip: resource.service.clusterIp,
      external_ips: resource.service.externalIps,
      ports: resource.service.ports.map((port) => ({
        name: port.name,
        protocol: port.protocol,
        port: port.port,
        target_port: port.targetPort,
        node_port: port.nodePort,
      })),
      selector: Object.keys(resource.service.selector).length
        ? resource.service.selector
        : undefined,
      load_balancer_ingress: resource.service.loadBalancerIngress,
    }
  }
  if (resource.ingress) {
    const ingress: KubernetesIngressDetail = {
      ingress_class_name: resource.ingress.ingressClassName,
      rules: resource.ingress.rules.map((rule) => ({
        host: rule.host,
        paths: rule.paths.map((path) => ({
          path: path.path,
          path_type: path.pathType,
          backend: path.backend
            ? {
                service_name: path.backend.serviceName,
                service_port: path.backend.servicePort,
                service_port_name: path.backend.servicePortName,
              }
            : undefined,
        })),
      })),
      tls: resource.ingress.tls.map((block) => ({
        hosts: block.hosts,
        secret_name: block.secretName,
      })),
      load_balancer_ingress: resource.ingress.loadBalancerIngress,
    }
    out.ingress = ingress
  }
  if (resource.node) {
    out.node = {
      ready: resource.node.ready,
      kubelet_version: resource.node.kubeletVersion,
      os_image: resource.node.osImage,
      container_runtime: resource.node.containerRuntime,
      conditions: resource.node.conditions.map((condition) => ({
        type: condition.type,
        status: condition.status,
        reason: condition.reason,
        message: condition.message,
      })),
      addresses: resource.node.addresses.map((address) => ({
        type: address.type,
        address: address.address,
      })),
      capacity_cpu: resource.node.capacityCpu,
      capacity_memory: resource.node.capacityMemory,
      capacity_pods: resource.node.capacityPods,
      unschedulable: resource.node.unschedulable,
    }
  }
  if (resource.namespaceInfo) {
    out.namespace_info = { phase: resource.namespaceInfo.phase }
  }
  if (resource.job) {
    out.job = {
      active: resource.job.active,
      succeeded: resource.job.succeeded,
      failed: resource.job.failed,
      completions: resource.job.completions,
      parallelism: resource.job.parallelism,
      start_time: iso(resource.job.startTime),
      completion_time: iso(resource.job.completionTime),
    }
  }
  if (resource.cronJob) {
    out.cron_job = {
      schedule: resource.cronJob.schedule,
      time_zone: resource.cronJob.timeZone,
      suspend: resource.cronJob.suspend,
      concurrency_policy: resource.cronJob.concurrencyPolicy,
      last_schedule_time: iso(resource.cronJob.lastScheduleTime),
      active: resource.cronJob.active,
    }
  }
  return out
}

function eventFromProto(event: PbKubernetesEvent): KubernetesEvent {
  return {
    namespace: event.namespace,
    type: event.type,
    reason: event.reason,
    message: event.message,
    count: event.count,
    first_timestamp: iso(event.firstTimestamp),
    last_timestamp: iso(event.lastTimestamp),
    involved_kind: event.involvedKind,
    involved_namespace: event.involvedNamespace,
    involved_name: event.involvedName,
    involved_uid: event.involvedUid,
    reporting_component: event.reportingComponent,
  }
}

export async function listClusters(): Promise<KubernetesCluster[]> {
  return call(async () => {
    const res = await kubernetesClient.listClusters({})
    return res.clusters.map(clusterFromProto)
  })
}

export async function listResources(input: {
  clusterId: string
  kind: KubernetesKind
  namespace?: string
  pageToken?: string
}): Promise<{ resources: KubernetesResourceSummary[]; next_page_token: string }> {
  return call(async () => {
    const res = await kubernetesClient.listResources({
      clusterId: input.clusterId,
      kind: input.kind,
      // A cluster-scoped kind must send an empty namespace: the server rejects a
      // namespace it would otherwise silently ignore.
      namespace: input.namespace ?? "",
      pageSize: KUBERNETES_PAGE_SIZE,
      pageToken: input.pageToken ?? "",
    })
    return {
      resources: res.resources.map(summaryFromProto),
      next_page_token: res.nextPageToken,
    }
  })
}

export async function getResource(input: {
  clusterId: string
  kind: KubernetesKind
  namespace?: string
  name: string
}): Promise<KubernetesResource> {
  return call(async () => {
    const res = await kubernetesClient.getResource({
      clusterId: input.clusterId,
      kind: input.kind,
      namespace: input.namespace ?? "",
      name: input.name,
    })
    if (!res.resource) throw new Error("服务端未返回资源详情")
    return resourceFromProto(res.resource)
  })
}

export async function listResourceEvents(input: {
  clusterId: string
  kind: KubernetesKind
  namespace?: string
  name: string
  // uid narrows the match to this exact object instance, so a deleted and
  // recreated object's events do not mix in.
  uid?: string
}): Promise<{ events: KubernetesEvent[]; next_page_token: string }> {
  return call(async () => {
    const res = await kubernetesClient.listResourceEvents({
      clusterId: input.clusterId,
      kind: input.kind,
      namespace: input.namespace ?? "",
      name: input.name,
      uid: input.uid ?? "",
      pageSize: KUBERNETES_PAGE_SIZE,
    })
    return {
      events: res.events.map(eventFromProto),
      next_page_token: res.nextPageToken,
    }
  })
}

export async function getPodLogs(input: {
  clusterId: string
  namespace: string
  podName: string
  container: string
  previous: boolean
  tailLines: number
}): Promise<KubernetesPodLogs> {
  return call(async () => {
    const res = await kubernetesClient.getPodLogs({
      clusterId: input.clusterId,
      namespace: input.namespace,
      podName: input.podName,
      container: input.container,
      previous: input.previous,
      tailLines: input.tailLines,
    })
    return {
      pod_name: res.podName,
      container: res.container,
      previous: res.previous,
      content: res.content,
      truncated: res.truncated,
      byte_size: Number(res.byteSize),
      line_count: res.lineCount,
    }
  })
}

// ---- writes ----
//
// Every write carries the resource_version the operator read. A stale version is
// refused by the server rather than applied, so a concurrent change is never
// silently overwritten. The response splits "the API accepted it" from "what the
// object looks like now", which is why both are returned rather than merged.

function rolloutFromProto(
  rollout?: PbKubernetesRolloutStatus
): KubernetesRolloutStatus | undefined {
  if (!rollout) return undefined
  return {
    desired_replicas: rollout.desiredReplicas,
    updated_replicas: rollout.updatedReplicas,
    ready_replicas: rollout.readyReplicas,
    available_replicas: rollout.availableReplicas,
    status: rollout.status,
    generation: Number(rollout.generation),
    observed_generation: Number(rollout.observedGeneration),
  }
}

function fieldChangeFromProto(
  change: PbKubernetesFieldChange
): KubernetesFieldChange {
  return { field: change.field, before: change.before, after: change.after }
}

function writeResultFromProto(res: {
  outcome?: PbKubernetesWriteOutcome
  changes: PbKubernetesFieldChange[]
}): KubernetesWriteResult {
  if (!res.outcome) throw new Error("服务端未返回写入结果")
  return {
    outcome: {
      accepted: res.outcome.accepted,
      resource_version: res.outcome.resourceVersion,
      generation: Number(res.outcome.generation),
      observed_generation: Number(res.outcome.observedGeneration),
      object: res.outcome.object
        ? resourceFromProto(res.outcome.object)
        : undefined,
      rollout: rolloutFromProto(res.outcome.rollout),
      traffic_verified: res.outcome.trafficVerified,
      note: res.outcome.note,
    },
    changes: res.changes.map(fieldChangeFromProto),
  }
}

function writeTargetToProto(target: KubernetesWriteTarget) {
  return {
    clusterId: target.cluster_id,
    namespace: target.namespace,
    name: target.name,
    resourceVersion: target.resource_version,
  }
}

export async function updateWorkloadImage(
  input: UpdateWorkloadImageInput
): Promise<KubernetesWriteResult> {
  return call(async () => {
    const res = await kubernetesClient.updateWorkloadImage({
      target: writeTargetToProto(input.target),
      kind: input.kind,
      containerName: input.container_name,
      image: input.image,
    })
    return writeResultFromProto(res)
  })
}

export async function scaleWorkload(
  input: ScaleWorkloadInput
): Promise<KubernetesWriteResult> {
  return call(async () => {
    const res = await kubernetesClient.scaleWorkload({
      target: writeTargetToProto(input.target),
      kind: input.kind,
      replicas: input.replicas,
    })
    return writeResultFromProto(res)
  })
}

export async function restartWorkload(
  input: RestartWorkloadInput
): Promise<KubernetesWriteResult> {
  return call(async () => {
    const res = await kubernetesClient.restartWorkload({
      target: writeTargetToProto(input.target),
      kind: input.kind,
    })
    return writeResultFromProto(res)
  })
}

function ingressRouteToProto(route: KubernetesIngressRoute) {
  return {
    rules: route.rules.map((rule) => ({
      host: rule.host,
      paths: rule.paths.map((path) => ({
        path: path.path,
        pathType: path.path_type,
        backend: path.backend
          ? {
              serviceName: path.backend.service_name,
              servicePort: path.backend.service_port,
              servicePortName: path.backend.service_port_name,
            }
          : undefined,
      })),
    })),
    tls: route.tls.map((block) => ({
      hosts: block.hosts,
      secretName: block.secret_name,
    })),
  }
}

export async function updateIngress(
  input: UpdateIngressInput
): Promise<KubernetesWriteResult> {
  return call(async () => {
    const res = await kubernetesClient.updateIngress({
      target: writeTargetToProto(input.target),
      route: ingressRouteToProto(input.route),
    })
    return writeResultFromProto(res)
  })
}

// A conflict is a 409 from Code.Aborted: the object changed between the read and
// the write. It is detected by status so the UI can offer "reload the latest
// state" rather than a retry that would overwrite the other change.
export function isKubernetesConflict(error: unknown): boolean {
  return error instanceof ApiError && error.status === 409
}

// A stale version also arrives as InvalidArgument in one path: the server refuses
// a missing or already-superseded version locally before submitting. The message
// names the conflict, so it is recognised by text as well as by status.
export function isKubernetesVersionConflict(error: unknown): boolean {
  if (!(error instanceof ApiError)) return false
  if (error.status === 409) return true
  return /resource.?version|conflict|已被其他操作修改/i.test(error.message)
}

// ---- cluster connection management (admin only) ----
//
// Every function here reaches KubernetesClusterService, which the server gates on
// the console admin role. Nothing in this section returns, stores or logs a
// credential: the responses carry only booleans and redacted metadata, and the
// submission objects are the only place a credential exists — held in the form's
// state and cleared when the form closes.

function clusterConfigFromProto(
  cluster: PbKubernetesClusterConfig
): KubernetesClusterConfig {
  return {
    id: cluster.id,
    name: cluster.name,
    // The server sends one of the three known values; an unexpected one is kept
    // as-is rather than silently coerced, so a new auth type is visible instead
    // of being mislabelled as one of the existing three.
    auth_type: cluster.authType as KubernetesAuthType,
    enabled: cluster.enabled,
    server_host: cluster.serverHost,
    kubeconfig_context: cluster.kubeconfigContext || undefined,
    insecure_skip_tls_verify: cluster.insecureSkipTlsVerify,
    ca_configured: cluster.caConfigured,
    credential_configured: cluster.credentialConfigured,
    available: cluster.available,
    status_error: cluster.statusError || undefined,
    last_verified_at: iso(cluster.lastVerifiedAt),
    created_at: iso(cluster.createdAt),
    updated_at: iso(cluster.updatedAt),
  }
}

// clusterConnectionInit builds the credential block.
//
// Only the fields belonging to auth_type are sent. The server refuses a
// submission that carries two identities, so sending every field "just in case"
// would turn a valid save into an InvalidArgument.
//
// insecureSkipTlsVerify is left `undefined` when the caller did not state it. The
// proto field is `optional`, so an omitted value means "keep the stored setting",
// which is what makes a metadata-only edit probe-free. Coercing it to false here
// would silently re-enable verification on a cluster configured to skip it.
function clusterConnectionInit(input: KubernetesClusterInput) {
  switch (input.auth_type) {
    case "kubeconfig":
      return {
        kubeconfig: input.kubeconfig ?? "",
        apiServer: "",
        caCert: "",
        bearerToken: "",
        clientCert: "",
        clientKey: "",
        insecureSkipTlsVerify: undefined,
      }
    case "api_server_token":
      return {
        kubeconfig: "",
        apiServer: input.api_server ?? "",
        caCert: input.ca_cert ?? "",
        bearerToken: input.bearer_token ?? "",
        clientCert: "",
        clientKey: "",
        insecureSkipTlsVerify: input.insecure_skip_tls_verify,
      }
    case "api_server_client_cert":
      return {
        kubeconfig: "",
        apiServer: input.api_server ?? "",
        caCert: input.ca_cert ?? "",
        bearerToken: "",
        clientCert: input.client_cert ?? "",
        clientKey: input.client_key ?? "",
        insecureSkipTlsVerify: input.insecure_skip_tls_verify,
      }
  }
}

export async function listKubernetesClusterConfigs(): Promise<
  KubernetesClusterConfig[]
> {
  return call(async () => {
    const res = await kubernetesClusterClient.listKubernetesClusters({})
    return res.clusters.map(clusterConfigFromProto)
  })
}

export async function getKubernetesClusterConfig(
  clusterId: string
): Promise<KubernetesClusterConfig> {
  return call(async () => {
    const res = await kubernetesClusterClient.getKubernetesCluster({ clusterId })
    if (!res.cluster) throw new Error("服务端未返回集群详情")
    return clusterConfigFromProto(res.cluster)
  })
}

export async function createKubernetesCluster(
  input: KubernetesClusterInput
): Promise<KubernetesClusterConfig> {
  return call(async () => {
    const res = await kubernetesClusterClient.createKubernetesCluster({
      id: input.id,
      name: input.name,
      enabled: input.enabled,
      authType: input.auth_type,
      connection: clusterConnectionInit(input),
      kubeconfigContext: input.kubeconfig_context ?? "",
    })
    if (!res.cluster) throw new Error("服务端未返回创建的集群")
    return clusterConfigFromProto(res.cluster)
  })
}

// updateKubernetesCluster applies a metadata change, a rotation, or both.
//
// A credential field left empty means "keep what is stored": the server merges the
// submission onto the stored record, so an operator can rename or disable a
// cluster whose endpoint is unreachable without retyping a credential.
export async function updateKubernetesCluster(
  clusterId: string,
  input: KubernetesClusterInput
): Promise<KubernetesClusterConfig> {
  return call(async () => {
    const res = await kubernetesClusterClient.updateKubernetesCluster({
      clusterId,
      name: input.name,
      enabled: input.enabled,
      authType: input.auth_type,
      connection: clusterConnectionInit(input),
      kubeconfigContext: input.kubeconfig_context ?? "",
    })
    if (!res.cluster) throw new Error("服务端未返回更新后的集群")
    return clusterConfigFromProto(res.cluster)
  })
}

export async function deleteKubernetesCluster(clusterId: string): Promise<void> {
  return call(async () => {
    await kubernetesClusterClient.deleteKubernetesCluster({ clusterId })
  })
}

// testKubernetesClusterConnection probes a draft, a saved cluster or an edit.
//
// A failed probe is returned as a result, not thrown: "the cluster is unreachable"
// is the answer the operator asked for, and the server sends a controlled summary
// rather than an RPC error. Only a validation or authorization failure rejects.
export async function testKubernetesClusterConnection(input: {
  clusterId?: string
  authType?: KubernetesAuthType
  kubeconfigContext?: string
  connection?: KubernetesClusterInput
}): Promise<KubernetesClusterTestResult> {
  return call(async () => {
    const res = await kubernetesClusterClient.testKubernetesClusterConnection({
      clusterId: input.clusterId ?? "",
      authType: input.authType ?? "",
      connection: input.connection
        ? clusterConnectionInit(input.connection)
        : undefined,
      kubeconfigContext: input.kubeconfigContext ?? "",
    })
    return {
      reachable: res.reachable,
      server_version: res.serverVersion || undefined,
      server_host: res.serverHost || undefined,
      error_summary: res.errorSummary || undefined,
      verified_at: iso(res.verifiedAt),
    }
  })
}

// parseKubeconfigContexts lists the contexts a kubeconfig document offers.
//
// It runs the same safety scan the save does, so a document that cannot be saved
// cannot be inspected either. The document is sent to the server and never parsed
// in the browser: a client-side parser would be a second implementation of the
// LFI/RCE rules, and the one that drifted would be the one an operator trusted.
export async function parseKubeconfigContexts(
  kubeconfig: string
): Promise<KubeconfigContexts> {
  return call(async () => {
    const res = await kubernetesClusterClient.parseKubeconfigContexts({
      kubeconfig,
    })
    return {
      contexts: res.contexts.map((context) => ({
        name: context.name,
        server_host: context.serverHost || undefined,
      })),
      current_context: res.currentContext || undefined,
    }
  })
}
