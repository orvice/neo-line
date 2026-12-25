export type HealthStatus =
  | "Healthy"
  | "Warning"
  | "Critical"
  | "Down"
  | "Unknown"

export type MonitorKind = "tcp" | "url" | "tls" | "tls_port" | "tls_certificate"

export interface User {
  id: string
  email: string
  role: string
}

export interface LoginResponse {
  token: string
  expires_at: string
  user: User
}

// Who may see a server or monitor on the status page. "login_required" items
// are only returned to signed-in users; a login-required server hides all of
// its monitors from visitors regardless of their own setting.
export type Visibility = "public" | "login_required"

export interface Server {
  id: string
  name: string
  host: string
  environment?: string
  region?: string
  tags?: string[]
  sort_order: number
  enabled: boolean
  health_status: HealthStatus
  last_status_change_at?: string
  last_check_at?: string
  created_at: string
  updated_at: string
  ssh?: ServerSSH
  visibility?: Visibility
}

export interface ServerSSH {
  enabled: boolean
  host?: string
  port?: number
  user?: string
}

export interface Monitor {
  id: string
  server_id: string
  group_ids?: string[]
  name: string
  kind: MonitorKind
  enabled: boolean
  host?: string
  port?: number
  url?: string
  method?: string
  path?: string
  headers?: Record<string, string>
  expected_status_codes?: string
  tls_verify: boolean
  sni_name?: string
  warning_days?: number
  critical_days?: number
  interval_seconds: number
  timeout_seconds: number
  retries: number
  status: HealthStatus
  last_check_at?: string
  last_status_change_at?: string
  certificate?: CertificateInfo
  created_at: string
  updated_at: string
  visibility?: Visibility
}

export interface CertificateInfo {
  subject?: string
  issuer?: string
  dns_names?: string[]
  serial_number?: string
  not_before?: string
  not_after?: string
  days_remaining?: number
}

export interface CheckResult {
  id: string
  server_id: string
  monitor_id: string
  status: HealthStatus
  started_at: string
  ended_at: string
  duration_ms: number
  error_stage?: string
  error_message?: string
  remote_address?: string
  port?: number
  http_status_code?: number
  certificate?: CertificateInfo
}

export interface ServerEvent {
  id: string
  server_id: string
  previous_status: string
  current_status: string
  reason?: string
  occurred_at: string
}

export interface ServerHealth {
  server_id: string
  status: HealthStatus
  last_status_change_at?: string
  last_check_at?: string
  total_monitors: number
  healthy_monitors: number
  warning_monitors: number
  critical_monitors: number
  down_monitors: number
  unknown_monitors: number
}

export interface SshExecResponse {
  server_id: string
  host: string
  stdout: string
  stderr: string
  exit_code: number
}

export interface SshTestConnectionResponse {
  server_id: string
  host: string
  ok: boolean
  output?: string
}

export interface UptimeWindow {
  window_seconds: number
  total: number
  up: number
  down: number
  uptime: number
  avg_latency_ms: number
}

export interface Heartbeat {
  status: HealthStatus
  started_at: string
  duration_ms: number
}

export interface MonitorUptime {
  windows: Record<string, UptimeWindow>
  heartbeats: Heartbeat[]
}

export interface Paged<T> {
  items: T[]
  next_page_token: string
}

export interface AlertChannel {
  type: string
  target: string
  extra?: Record<string, string>
}

export interface NotifyGroup {
  id: string
  name: string
  description?: string
  channels?: AlertChannel[]
  created_at: string
  updated_at: string
}

export interface DNSProviderAccount {
  id: string
  name: string
  provider: string
  propagation_timeout_seconds: number
  token_configured: boolean
  token_last_verified_at?: string
  created_at: string
  updated_at: string
}

export type CertificateIssuerRegistrationStatus =
  | "Pending"
  | "Ready"
  | "Failed"
  | "Unspecified"

export type CertificateIssuerCAType =
  | "lets_encrypt_production"
  | "lets_encrypt_staging"
  | "zerossl"
  | "google_public_ca"
  | "custom"

export interface CertificateIssuer {
  id: string
  name: string
  ca_type: CertificateIssuerCAType | string
  directory_url: string
  email: string
  registration_status: CertificateIssuerRegistrationStatus
  registration_error?: string
  staging_untrusted: boolean
  terms_of_service_url?: string
  terms_of_service_agreed_at?: string
  account_key_configured: boolean
  eab_configured: boolean
  created_at: string
  updated_at: string
}

export interface CertificateIssuerDirectoryPreview {
  ca_type: string
  directory_url: string
  terms_of_service_url?: string
  staging_untrusted: boolean
  requires_eab: boolean
}

export type CertificateKeyType = "ec_p256" | "rsa_2048" | "unspecified"

export type CertificateValidity =
  | "Missing"
  | "Valid"
  | "RenewalDue"
  | "Expired"
  | "Revoked"
  | "Unspecified"

export type CertificateOperationType = "Issue" | "Renew" | "Revoke" | "Unspecified"

export type CertificateOperationStatus =
  | "Pending"
  | "Running"
  | "Succeeded"
  | "Failed"
  | "Unspecified"

export interface IssueConfigSnapshot {
  domains: string[]
  certificate_issuer_id: string
  dns_provider_account_id: string
  key_type: CertificateKeyType
}

export interface CertificateOperation {
  id: string
  managed_certificate_id: string
  type: CertificateOperationType
  status: CertificateOperationStatus
  attempt_count: number
  config_snapshot?: IssueConfigSnapshot
  error_summary?: string
  warning?: string
  started_at?: string
  finished_at?: string
  next_attempt_at?: string
  created_at: string
  updated_at: string
  target_version_id?: string
  revocation_reason?: CertificateRevocationReason
}

export type CertificateRevocationReason =
  | "unspecified"
  | "key_compromise"
  | "ca_compromise"
  | "affiliation_changed"
  | "superseded"
  | "cessation_of_operation"
  | "certificate_hold"
  | "privilege_withdrawn"
  | "aa_compromise"

export interface CertificateVersionMetadata {
  id: string
  config_snapshot?: IssueConfigSnapshot
  leaf_fingerprint: string
  serial_number: string
  issuer_common_name: string
  not_before?: string
  not_after?: string
  key_type: CertificateKeyType
  staging_untrusted: boolean
  created_at?: string
  revoked_at?: string
  revoke_pending?: boolean
}

export interface CertificateBundle {
  managed_certificate_id: string
  version_id: string
  domains: string[]
  key_type: CertificateKeyType
  leaf_fingerprint: string
  not_before?: string
  not_after?: string
  validity: CertificateValidity
  staging_untrusted: boolean
  fullchain_pem: Uint8Array
  private_key_pem: Uint8Array
}

export interface ManagedCertificate {
  id: string
  name: string
  domains: string[]
  certificate_issuer_id: string
  dns_provider_account_id: string
  key_type: CertificateKeyType
  auto_renew_enabled: boolean
  renew_before_days: number
  effective_renewal_window_days?: number
  next_renewal_at?: string
  notify_group_ids?: string[]
  server_ids?: string[]
  active_validity: CertificateValidity
  bundle_available: boolean
  has_unpublished_desired_changes?: boolean
  active_version?: CertificateVersionMetadata
  previous_version?: CertificateVersionMetadata
  latest_operation?: CertificateOperation
  last_notification_warning?: string
  last_notification_warning_at?: string
  created_at: string
  updated_at: string
}

export interface AlertPolicy {
  enabled: boolean
  notify_group_ids?: string[]
  on_down: boolean
  on_recover: boolean
  on_warning: boolean
  on_critical: boolean
  min_interval_seconds?: number
}

export interface Settings {
  site_name: string
  status_page_title: string
  updated_at?: string
}

export interface MonitorGroup {
  id: string
  name: string
  description?: string
  sort_order: number
  alert_policy: AlertPolicy
  created_at: string
  updated_at: string
}

export interface McpToken {
  id: string
  name: string
  prefix: string
  created_at: string
  last_used_at?: string
  // k8s_permission is the token's Kubernetes access level. Tokens issued before
  // the field existed report "none", which is the fail-closed default.
  k8s_permission: KubernetesPermissionValue
  // allowed_clusters is the explicit cluster allowlist. Empty means no clusters;
  // "*" means every enabled cluster and must be granted deliberately.
  allowed_clusters: string[]
}

// The MCP token permission vocabulary, matching the persisted values so no
// translation table is needed.
export type KubernetesPermissionValue = "none" | "read" | "write"

export interface CreateMcpTokenResponse {
  token: McpToken
  secret: string
}

export interface CertificateAccessToken {
  id: string
  server_id: string
  name: string
  prefix: string
  created_at: string
  last_used_at?: string
  expires_at?: string
  expired: boolean
}

export interface CreateCertificateAccessTokenResponse {
  token: CertificateAccessToken
  secret: string
}

export interface AuditLog {
  id: string
  source: string
  actor_id?: string
  actor_email?: string
  token_prefix?: string
  action: string
  resource_type?: string
  resource_id?: string
  method?: string
  path?: string
  status_code?: number
  success: boolean
  error?: string
  duration_ms: number
  remote_ip?: string
  user_agent?: string
  metadata?: Record<string, string>
  occurred_at: string
}

export interface AuditLogQuery {
  page_token?: string
  page_size?: number
  source?: string
  action?: string
  resource_type?: string
  resource_id?: string
  actor_email?: string
  token_prefix?: string
  success?: boolean
  start_time?: string
  end_time?: string
}

// Status overview is the slim, public payload backing the anonymous status page.
// It deliberately omits hosts, URLs, ports, headers, and certificate identity.
export interface StatusCertificate {
  not_before?: string
  not_after?: string
  days_remaining?: number
}

export interface StatusMonitor {
  id: string
  server_id: string
  name: string
  kind: MonitorKind
  status: HealthStatus
  interval_seconds: number
  last_check_at?: string
  warning_days?: number
  critical_days?: number
  certificate?: StatusCertificate
  uptime: MonitorUptime
  // Effective visibility: login_required when the monitor or its server is.
  visibility: Visibility
}

export interface StatusServer {
  id: string
  name: string
  environment?: string
  tags?: string[]
  monitors: StatusMonitor[]
  visibility: Visibility
}

export interface StatusGroup {
  id: string
  name: string
  description?: string
  sort_order: number
  servers: StatusServer[]
}

export interface StatusOverview {
  groups: StatusGroup[]
}

// ---- IP rotation ----

export type IPRotationIPState = "unset" | "confirmed" | "unverified"

export type IPRotationOperationStatus =
  | "accepted"
  | "changed"
  | "unchanged"
  | "outcome_unknown"
  | "recovery_failed"
  | "failed"
  | "service_unrecovered"
  | "unspecified"

export type IPRotationExecutionState =
  | "pending_dispatch"
  | "dispatching"
  | "verifying"
  | "finished"
  | "unspecified"

export type IPRotationVerificationState =
  | "pending"
  | "passed"
  | "failed"
  | "skipped"
  | "inconclusive"
  | "unspecified"

export type IPRotationVerificationKind =
  | "provider_accepted"
  | "public_ip_changed"
  | "ddns_converged"
  | "service_recovered"
  | "unspecified"

export type IPRotationPreflightIssue =
  | "config_missing"
  | "config_disabled"
  | "config_incomplete"
  | "server_disabled"
  | "current_ip_unset"
  | "current_ip_unverified"
  | "operation_in_flight"
  | "credential_unavailable"
  | "unspecified"

export interface IPRotationConfig {
  server_id: string
  enabled: boolean
  provider_kind: string
  endpoint_configured: boolean
  endpoint_host?: string
  credential_ref?: string
  timeout_seconds: number
  success_status_codes: number[]
  response_ip_field?: string
  ddns_hostname?: string
  rotation_group?: string
  verify_https_configured: boolean
  verify_https_host?: string
  verification_timeout_seconds: number
  verification_interval_seconds: number
  revision: number
  created_at?: string
  updated_at?: string
}

export interface IPRotationCurrentIP {
  server_id: string
  address?: string
  state: IPRotationIPState
  observed_at?: string
  last_operation_id?: string
}

export interface IPRotationVerification {
  kind: IPRotationVerificationKind
  state: IPRotationVerificationState
  attempts?: number
  last_checked_at?: string
  detail?: string
}

export interface IPRotationAuthorization {
  actor: string
  authorized_by?: string
  source?: string
  authorized_at?: string
  reason?: string
  endpoint_host?: string
  server_host?: string
  expected_current_ip: string
  config_revision: number
  ddns_hostname?: string
  verify_https_host?: string
  verification_timeout_seconds?: number
}

export interface IPRotationOperation {
  id: string
  server_id: string
  idempotency_key: string
  status: IPRotationOperationStatus
  execution_state: IPRotationExecutionState
  authorization: IPRotationAuthorization
  previous_ip: string
  result_ip?: string
  observed_ip?: string
  provider_http_status?: number
  error_code?: string
  summary?: string
  verifications?: IPRotationVerification[]
  created_at: string
  updated_at: string
  finished_at?: string
  dispatched_at?: string
  verification_deadline_at?: string
  next_verification_at?: string
}

export interface IPRotationPreflight {
  eligible: boolean
  issues: IPRotationPreflightIssue[]
  current_ip?: IPRotationCurrentIP
  config?: IPRotationConfig
  in_flight_operation_id?: string
  checked_at?: string
  confirmation_id?: string
  confirmation_expires_at?: string
  expected_previous_ip?: string
  target_endpoint_host?: string
  ddns_hostname?: string
  verify_https_host?: string
  verification_timeout_seconds?: number
  impact_summary?: string
}

// ---- Kubernetes ----

// The Kubernetes browser reads a closed set of ten kinds. The values are the
// exact strings the API accepts, so a kind can travel from a URL segment into a
// request field without a translation table that could drift.
export type KubernetesKind =
  | "Namespace"
  | "Node"
  | "Deployment"
  | "StatefulSet"
  | "DaemonSet"
  | "Job"
  | "CronJob"
  | "Pod"
  | "Service"
  | "Ingress"

// KubernetesCluster is the redacted cluster summary. It carries no kubeconfig
// path, context or credential, because those never leave the deployment.
export interface KubernetesCluster {
  id: string
  name: string
  server_host: string
}

// KubernetesAuthType is the closed set of connection methods. Exactly one is
// active per cluster, and the strings are the ones the server stores, so a value
// can travel from the form into a request field without a translation table.
export type KubernetesAuthType =
  | "kubeconfig"
  | "api_server_token"
  | "api_server_client_cert"

// KubernetesClusterConfig is the admin management view of one cluster.
//
// Every credential-derived value is a boolean: the server never returns a
// kubeconfig, a token or a client key, so this type has no field that could hold
// one. status_error is a controlled sentinel, not an upstream error.
export interface KubernetesClusterConfig {
  id: string
  name: string
  auth_type: KubernetesAuthType
  enabled: boolean
  server_host: string
  kubeconfig_context?: string
  insecure_skip_tls_verify: boolean
  ca_configured: boolean
  credential_configured: boolean
  available: boolean
  status_error?: string
  last_verified_at?: string
  created_at?: string
  updated_at?: string
}

// KubernetesClusterInput is one create-or-update submission.
//
// The credential fields are write-only: they are sent to the server and never
// read back, which is why an empty value on an edit means "keep what is stored"
// rather than "clear it".
export interface KubernetesClusterInput {
  id: string
  name: string
  enabled: boolean
  auth_type: KubernetesAuthType
  kubeconfig_context?: string
  kubeconfig?: string
  api_server?: string
  ca_cert?: string
  bearer_token?: string
  client_cert?: string
  client_key?: string
  insecure_skip_tls_verify?: boolean
}

// KubernetesClusterTestResult is the outcome of one connection probe.
export interface KubernetesClusterTestResult {
  reachable: boolean
  server_version?: string
  server_host?: string
  error_summary?: string
  verified_at?: string
}

// KubeconfigContextSummary is one context a submitted kubeconfig offers, with the
// redacted host it points at so an operator can tell them apart without reading
// the document.
export interface KubeconfigContextSummary {
  name: string
  server_host?: string
}

export interface KubeconfigContexts {
  contexts: KubeconfigContextSummary[]
  current_context?: string
}

export interface KubernetesResourceSummary {
  kind: string
  name: string
  // namespace is absent for the cluster-scoped kinds.
  namespace?: string
  uid: string
  // resource_version is what a write must echo back (T5). It is read-only here.
  resource_version: string
  generation: number
  created_at?: string
  labels?: Record<string, string>
  // status is a derived, human-readable summary such as "3/3 ready".
  status: string
  images: string[]
  node_name?: string
}

export interface KubernetesContainer {
  name: string
  // image is the image declared in the spec, not the image ID that is running.
  image: string
  ready: boolean
  restart_count: number
  state: string
  reason: string
}

export interface KubernetesPodCondition {
  type: string
  status: string
  reason: string
  message: string
}

export interface KubernetesWorkloadDetail {
  containers: KubernetesContainer[]
  desired_replicas: number
  ready_replicas: number
  available_replicas: number
  updated_replicas: number
  strategy: string
  selector: string
  rollout_status: string
  // restarted_at is the pod template's kubectl.kubernetes.io/restartedAt value.
  // The server reports it here because it lives on the pod template, not on the
  // object's own annotations.
  restarted_at?: string
}

export interface KubernetesPodDetail {
  phase: string
  node_name: string
  pod_ip: string
  host_ip: string
  containers: KubernetesContainer[]
  init_containers: KubernetesContainer[]
  conditions: KubernetesPodCondition[]
  qos_class: string
  restart_count: number
  owner_kind: string
  owner_name: string
}

export interface KubernetesServicePort {
  name: string
  protocol: string
  port: number
  target_port: number
  node_port: number
}

export interface KubernetesServiceDetail {
  type: string
  cluster_ip: string
  external_ips: string[]
  ports: KubernetesServicePort[]
  selector?: Record<string, string>
  load_balancer_ingress: string[]
}

export interface KubernetesIngressBackend {
  service_name: string
  service_port: number
  service_port_name: string
}

export interface KubernetesIngressPath {
  path: string
  path_type: string
  backend?: KubernetesIngressBackend
}

export interface KubernetesIngressRule {
  host: string
  paths: KubernetesIngressPath[]
}

export interface KubernetesIngressTLS {
  hosts: string[]
  // secret_name is a reference. The Secret's contents are never read.
  secret_name: string
}

export interface KubernetesIngressDetail {
  ingress_class_name: string
  rules: KubernetesIngressRule[]
  tls: KubernetesIngressTLS[]
  load_balancer_ingress: string[]
}

export interface KubernetesNodeCondition {
  type: string
  status: string
  reason: string
  message: string
}

export interface KubernetesNodeAddress {
  type: string
  address: string
}

export interface KubernetesNodeDetail {
  ready: boolean
  kubelet_version: string
  os_image: string
  container_runtime: string
  conditions: KubernetesNodeCondition[]
  addresses: KubernetesNodeAddress[]
  capacity_cpu: string
  capacity_memory: string
  capacity_pods: string
  unschedulable: boolean
}

export interface KubernetesNamespaceDetail {
  phase: string
}

export interface KubernetesJobDetail {
  active: number
  succeeded: number
  failed: number
  completions: number
  parallelism: number
  start_time?: string
  completion_time?: string
}

export interface KubernetesCronJobDetail {
  schedule: string
  time_zone: string
  suspend: boolean
  concurrency_policy: string
  last_schedule_time?: string
  active: number
}

// KubernetesResource is the detail view. Exactly one kind block is populated,
// matching summary.kind; the others are absent. related_pods is populated for
// workloads so an operator can drill from a workload to the pods it owns.
export interface KubernetesResource {
  summary: KubernetesResourceSummary
  // annotations carries only read-only, non-sensitive entries: the server filters
  // out anything whose key suggests configuration material.
  annotations?: Record<string, string>
  workload?: KubernetesWorkloadDetail
  pod?: KubernetesPodDetail
  service?: KubernetesServiceDetail
  ingress?: KubernetesIngressDetail
  node?: KubernetesNodeDetail
  namespace_info?: KubernetesNamespaceDetail
  job?: KubernetesJobDetail
  cron_job?: KubernetesCronJobDetail
  related_pods: KubernetesResourceSummary[]
}

export interface KubernetesEvent {
  namespace: string
  type: string
  reason: string
  message: string
  count: number
  first_timestamp?: string
  last_timestamp?: string
  involved_kind: string
  involved_namespace: string
  involved_name: string
  involved_uid: string
  reporting_component: string
}

export interface KubernetesPodLogs {
  pod_name: string
  container: string
  previous: boolean
  content: string
  // truncated reports that the server's byte cap was hit, so an operator knows
  // the log is incomplete rather than genuinely short.
  truncated: boolean
  byte_size: number
  line_count: number
}

// KubernetesFieldChange is one field's before and after value. Both are rendered
// as strings by the server because they come from different types, and both are
// already sanitized: no credential or Secret reference content appears here.
export interface KubernetesFieldChange {
  field: string
  before: string
  after: string
}

// KubernetesRolloutStatus is the replica and generation progress of a workload at
// read-back time. It is the object's current state, never a prediction.
export interface KubernetesRolloutStatus {
  desired_replicas: number
  updated_replicas: number
  ready_replicas: number
  available_replicas: number
  status: string
  generation: number
  observed_generation: number
}

// KubernetesWriteOutcome separates what the API server accepted from what the
// object looks like right now. A merged response would let an operator believe a
// rollout finished when it has only been accepted.
export interface KubernetesWriteOutcome {
  accepted: boolean
  resource_version: string
  generation: number
  observed_generation: number
  object?: KubernetesResource
  // rollout is present for workload writes and absent for an Ingress, which has no
  // replicas to roll.
  rollout?: KubernetesRolloutStatus
  // traffic_verified is always false: this API never claims request traffic has
  // switched, because only the operator can verify that.
  traffic_verified: boolean
  // note explains the accepted-versus-observed distinction in one sentence.
  note: string
}

export interface KubernetesWriteResult {
  outcome: KubernetesWriteOutcome
  changes: KubernetesFieldChange[]
}

// The three workload mutations and the Ingress route replacement, as the console
// submits them. target.resource_version is the version the operator read and based
// the decision on; it is required, and a stale one is refused rather than applied.
export interface KubernetesWriteTarget {
  cluster_id: string
  namespace: string
  name: string
  resource_version: string
}

export interface UpdateWorkloadImageInput {
  target: KubernetesWriteTarget
  kind: string
  container_name: string
  image: string
}

export interface ScaleWorkloadInput {
  target: KubernetesWriteTarget
  kind: string
  replicas: number
}

export interface RestartWorkloadInput {
  target: KubernetesWriteTarget
  kind: string
}

export interface KubernetesIngressRoute {
  rules: KubernetesIngressRule[]
  tls: KubernetesIngressTLS[]
}

export interface UpdateIngressInput {
  target: KubernetesWriteTarget
  route: KubernetesIngressRoute
}
