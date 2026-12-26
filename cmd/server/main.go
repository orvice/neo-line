package main

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"butterfly.orx.me/core/app"
	corelog "butterfly.orx.me/core/log"
	bfredis "butterfly.orx.me/core/store/redis"
	bfs3 "butterfly.orx.me/core/store/s3"
	"github.com/gin-gonic/gin"
	"github.com/orvice/FishOps/internal/alert"
	"github.com/orvice/FishOps/internal/archive"
	"github.com/orvice/FishOps/internal/bootstrap"
	"github.com/orvice/FishOps/internal/certmanager"
	"github.com/orvice/FishOps/internal/cloudsigma"
	"github.com/orvice/FishOps/internal/cloudsigmaapi"
	"github.com/orvice/FishOps/internal/connectapi"
	"github.com/orvice/FishOps/internal/grafanawebhook"
	"github.com/orvice/FishOps/internal/iprotation"
	"github.com/orvice/FishOps/internal/iprotation/executor"
	"github.com/orvice/FishOps/internal/iprotation/httppost"
	"github.com/orvice/FishOps/internal/iprotation/policy/automation"
	"github.com/orvice/FishOps/internal/k8s"
	"github.com/orvice/FishOps/internal/mcpserver"
	"github.com/orvice/FishOps/internal/scheduler"
	nlssh "github.com/orvice/FishOps/internal/ssh"
	"github.com/orvice/FishOps/internal/sshjob"
	"github.com/orvice/FishOps/internal/store"
)

type runtimeConfig struct {
	Mongo      mongoConfig      `yaml:"mongo"`
	Redis      redisConfig      `yaml:"redis"`
	Archive    archiveConfig    `yaml:"archive"`
	SSH        sshConfig        `yaml:"ssh"`
	CloudSigma cloudSigmaConfig `yaml:"cloudsigma"`
	IPHistory  ipHistoryConfig  `yaml:"ip_history"`
	IPRotation ipRotationConfig `yaml:"ip_rotation"`
	// IPRotationPolicy is the automation kill switch and consumer cadence. It is
	// a separate section from ip_rotation so an operator can stop automation
	// without disabling manual rotations, which is the usual emergency response.
	IPRotationPolicy ipRotationPolicyConfig `yaml:"ip_rotation_policy"`
	GrafanaWebhook   grafanaWebhookConfig   `yaml:"grafana_webhook"`
}

// grafanaWebhookConfig configures the Grafana alert webhook receiver.
//
// Secrets come only from runtime configuration or environment overrides and
// are never stored in MongoDB or exported by config import/export. An empty
// bearer_token and hmac_secret leave the endpoint unmounted; if it is mounted,
// authentication is strictly fail-closed (no anonymous path exists).
type grafanaWebhookConfig struct {
	// BearerToken is the shared secret Grafana must present. Empty means the
	// endpoint is not mounted unless HMACSecret is set.
	BearerToken string `yaml:"bearer_token"`
	// HMACSecret enables HMAC-SHA256 signature and timestamp verification.
	// When set, signature checks are mandatory and cannot be downgraded.
	HMACSecret string `yaml:"hmac_secret"`
	// TimestampWindowSeconds is the allowed clock skew for signatures.
	// Zero uses the package default of 300 seconds.
	TimestampWindowSeconds int `yaml:"timestamp_window_seconds"`
	// RateLimitPerMinute caps requests per source IP per minute.
	// Zero uses the package default of 120.
	RateLimitPerMinute int64 `yaml:"rate_limit_per_minute"`
	// MaxBodyBytes caps the request body size. Zero uses 1 MiB.
	MaxBodyBytes int64 `yaml:"max_body_bytes"`
	// MaxAlertsPerBatch caps alerts in one delivery. Zero uses 100.
	MaxAlertsPerBatch int `yaml:"max_alerts_per_batch"`
}

// cloudSigmaConfig enables the CloudSigma Clark read-only surface. It is off
// unless BindingsPath is set: the feature reaches an external supplier with a
// protected credential, so an operator must opt in explicitly.
//
// The section intentionally has no field for a credential or an API URL. Credentials
// are resolved by name from the environment (see internal/cloudsigma), and the API
// root comes from the compiled-in region whitelist.
type cloudSigmaConfig struct {
	// BindingsPath is the local YAML file that declares which instances may be
	// read. Empty disables the Admin API and the MCP tools entirely.
	BindingsPath string `yaml:"bindings_path"`
	// TimeoutSeconds bounds one upstream request. Zero uses the package default.
	TimeoutSeconds int `yaml:"timeout_seconds"`
}

// ipHistoryConfig holds the DDNS IP tracking runtime parameters that are not
// monitoring business configuration, so they may live in Butterfly config.
type ipHistoryConfig struct {
	// Enabled gates the background DDNS sampler. Nil keeps it enabled; it only
	// queries DNS for Servers an admin explicitly configured.
	Enabled *bool `yaml:"enabled"`
	// RetentionDays is how long server_ip_history rows are kept. Zero keeps
	// store.DefaultIPHistoryRetentionDays (365 days).
	RetentionDays int `yaml:"retention_days"`
	// DNSServers overrides the recursive resolvers. Empty reads
	// /etc/resolv.conf.
	DNSServers []string `yaml:"dns_servers"`
	// DNSTimeoutSeconds bounds one lookup.
	DNSTimeoutSeconds int `yaml:"dns_timeout_seconds"`
	// MinSampleIntervalSeconds / MaxSampleIntervalSeconds clamp the cadence
	// derived from the observed DNS TTL. Zero keeps 60s / 300s.
	MinSampleIntervalSeconds int `yaml:"min_sample_interval_seconds"`
	MaxSampleIntervalSeconds int `yaml:"max_sample_interval_seconds"`
	// PollIntervalSeconds is how often the worker looks for due trackers.
	PollIntervalSeconds int `yaml:"poll_interval_seconds"`
	// LeaseDurationSeconds is how long one replica owns a tracker per attempt.
	LeaseDurationSeconds int `yaml:"lease_duration_seconds"`
}

// ipRotationConfig tunes the manual public-IPv4 rotation executor. All fields
// are optional; the defaults are safe for a single replica and for several.
type ipRotationConfig struct {
	// AllowInsecureHTTP permits http:// provider endpoints. Local simulators
	// only; production must keep it false so endpoints are https.
	AllowInsecureHTTP bool `yaml:"allow_insecure_http"`
	// AllowPrivateDestinations permits loopback/private provider destinations.
	// Local simulators only.
	AllowPrivateDestinations bool `yaml:"allow_private_destinations"`
	// PollIntervalSeconds is how often the executor runs a pass. Default 5.
	PollIntervalSeconds int `yaml:"poll_interval_seconds"`
	// ConfirmationTTLSeconds is how long a preflight confirmation stays usable.
	// Default 120.
	ConfirmationTTLSeconds int `yaml:"confirmation_ttl_seconds"`
	// DispatchLeaseSeconds bounds how long a dispatch marker is trusted before
	// a takeover concludes the sender died. Default 120.
	DispatchLeaseSeconds int `yaml:"dispatch_lease_seconds"`
	// Disabled turns the executor off entirely; the API then fails closed.
	Disabled bool `yaml:"disabled"`
}

// ipRotationPolicyConfig tunes the automation policy surface.
//
// What automation may do (modes, match rules, guard windows, pauses and the
// explicit auto-authorization) is MongoDB business configuration; this section
// only carries the kill switch and the consumer cadence.
type ipRotationPolicyConfig struct {
	// Disabled turns the whole automation surface off: no consumer runs, the
	// Connect handlers answer failed_precondition and the MCP policy tools are
	// not registered.
	//
	// Note the polarity: this is an opt-OUT switch, so a missing section leaves
	// the surface AVAILABLE. That is safe because availability is not action:
	// each Server still needs its own policy document (no document means
	// disabled), and mode=automatic additionally needs a live explicit
	// auto-authorization granted by a human admin. The per-Server default-closed
	// guarantee lives in the policy domain, not here.
	Disabled bool `yaml:"disabled"`
	// PollIntervalSeconds is how often the consumer scans for new events when no
	// wakeup arrives. Zero uses 30.
	PollIntervalSeconds int `yaml:"poll_interval_seconds"`
	// BatchSize caps events evaluated per pass. Zero uses 50.
	BatchSize int32 `yaml:"batch_size"`
}

type sshConfig struct {
	// KeyPath is the local private key used for all SSH connections. Empty
	// disables SSH remote execution APIs and MCP tools.
	KeyPath string `yaml:"key_path"`
	// User is the default SSH user when a server does not override it.
	User string `yaml:"user"`
	// Port is the default SSH port when a server does not override it.
	Port int `yaml:"port"`
	// KnownHostsPath enables host key verification. Required when SSH is
	// enabled unless InsecureSkipHostKey is set.
	KnownHostsPath string `yaml:"known_hosts_path"`
	// InsecureSkipHostKey explicitly disables host key verification. Only for
	// trusted networks or local development.
	InsecureSkipHostKey bool `yaml:"insecure_skip_host_key"`
}

type mongoConfig struct {
	// ClientKey selects the Butterfly Mongo client configured at store.mongo.<key>.
	ClientKey string `yaml:"client_key"`
	// Database is the MongoDB database used by FishOps collections.
	Database string `yaml:"database"`
}

type redisConfig struct {
	// SessionClientKey selects the Butterfly Redis client configured at store.redis.<key>.
	SessionClientKey string `yaml:"session_client_key"`
}

type archiveConfig struct {
	// ClientKey selects the Butterfly S3 client configured at store.s3.<key>.
	// Empty disables check-result archiving.
	ClientKey string `yaml:"client_key"`
	// Prefix is the object-key prefix for archived NDJSON batches.
	Prefix string `yaml:"prefix"`
	// BatchSize is the max number of results per uploaded object.
	BatchSize int `yaml:"batch_size"`
	// FlushIntervalSeconds is the upper bound between flushes.
	FlushIntervalSeconds int `yaml:"flush_interval_seconds"`
}

func (c *runtimeConfig) Print() {}

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var mongoStore *store.MongoStore
	var certRuntime *bootstrap.CertificateRuntime
	var ipHistoryRuntime *bootstrap.IPHistoryRuntime
	var certRunnerCancel context.CancelFunc
	var sshRunner *nlssh.Runner
	var sshJobs *sshjob.Manager
	var cloudSigmaRegistry *cloudsigma.Registry
	var ipRotationExec *executor.Service
	// ipRotationGuardSlot lets the executor be built before the automation engine
	// that supplies its pre-dispatch guard. Until the engine fills it the slot
	// refuses automated operations, which is the safe answer.
	ipRotationGuardSlot := bootstrap.NewAutomationGuardSlot()
	var ipRotationAutomation *bootstrap.IPRotationAutomationRuntime
	// ipRotationPolicyDone closes when the automation consumer returns, so
	// teardown can stop policy evaluation before waiting for an in-flight POST.
	ipRotationPolicyDone := make(chan struct{})
	var k8sService *k8s.Service
	// k8sClusterManager backs the admin KubernetesClusterService. It is separate
	// from k8sService because the two have different audiences: the domain service
	// serves k8s_viewer and k8s_operator, while this one is admin-only.
	var k8sClusterManager *k8s.ClusterManager
	var archiver archive.Archiver = archive.Noop{}
	var webhookHandler *grafanawebhook.Handler
	// webhookSinkSlot is the receiver's EventSink. It starts as a no-op and is
	// filled with the automation consumer's wakeup sink once the consumer exists.
	// The receiver never depends on automation being on.
	webhookSinkSlot := bootstrap.NewWakeupSinkSlot()
	// grafanaAlertQuery backs the read-only admin RPC and MCP alert tools. It is
	// independent of whether the receiver endpoint is mounted: alert history is
	// queryable whenever MongoDB is, and reads an empty collection as "no alerts
	// recorded" rather than failing.
	var grafanaAlertQuery grafanawebhook.EventQuery
	// grafanaAlertScanner is the *policy* store viewed through the consumer's
	// ascending scan port. It is not the webhook store: the consumer needs an
	// ascending compound-cursor scan, while the webhook store's ListAlertEvents is
	// a descending paged query for the admin read API.
	var grafanaAlertScanner automation.AscendingScanner
	// grafanaAlertReader is the same store viewed through the automation
	// engine's event/episode read port. It is a distinct variable from
	// grafanaAlertQuery because EventQuery (the admin read surface) does not
	// expose episodes.
	var grafanaAlertReader automation.AlertReader
	archiveEnabled := false
	appCfg := &runtimeConfig{}

	schedCtx, cancelSched := context.WithCancel(context.Background())
	archiveDone := make(chan struct{})
	schedDone := make(chan struct{})
	certReconcilerDone := make(chan struct{})
	ipHistoryCtx, cancelIPHistory := context.WithCancel(context.Background())
	// ipRotationDone closes when the rotation executor's loop returns, so
	// teardown can wait for an in-flight POST before closing MongoDB.
	ipRotationDone := make(chan struct{})

	config := &app.Config{
		// Service is Butterfly's config key and the telemetry service_name. It
		// keeps the pre-rename value on purpose: a Consul-backed deployment
		// looks its config document up under this key, and existing Prometheus
		// target_info series, dashboards and traces are keyed on it. The
		// product name FishOps is not this identifier.
		Service: "neo-line",
		Config:  appCfg,
		Router: func(r *gin.Engine) {
			r.GET("/ping", func(c *gin.Context) {
				c.JSON(http.StatusOK, gin.H{"message": "pong"})
			})
			// Writes made through the API, config import and MCP must retire
			// cached status overviews immediately (visibility can tighten).
			apiStore := store.WithStatusViewInvalidation(mongoStore)
			// The DDNS observation manager is wired by InitFunc, which the
			// framework runs before this Router callback. It is nil when the
			// worker is disabled, which makes the API report Unimplemented and
			// keeps the MCP tools unregistered.
			ipMgr := ipHistoryRuntime.ManagerOrNil()
			// The alert query surface is read-only and admin-only on the Connect
			// side; it can never write, rotate an IP, or call a provider.
			connectapi.Register(r, apiStore, certRuntime.Manager, sshRunner, ipMgr, ipRotationExec,
				connectapi.WithGrafanaAlertQuery(grafanaAlertQuery),
				connectapi.WithKubernetes(k8sService),
				// The cluster-connection management surface. Admin-only, enforced
				// both by the auth interceptor and by the domain manager.
				connectapi.WithKubernetesClusterManager(k8sClusterManager),
				// The automation surface is wired only when it was enabled at
				// startup. When it is absent every procedure answers
				// failed_precondition rather than an empty policy list.
				connectapi.WithIPRotationPolicy(connectapi.IPRotationPolicyDeps{
					Policies:   ipRotationPolicyStore(apiStore),
					Approvals:  ipRotationAutomation.ApprovalsOrNil(),
					Engine:     ipRotationAutomation.EngineOrNil(),
					Alerts:     grafanaAlertReader,
					Operations: apiStore,
				}))
			// The MCP mount carries both optional capabilities: the read-only
			// Grafana alert tools and the read-only CloudSigma tools. Neither can
			// write, and both are absent when their engine is unconfigured.
			// The automation policy tools are read-only by construction: they are
			// handed a projection with no write method.
			mcpserver.Register(r, apiStore, sshRunner, sshJobs, ipMgr, ipRotationExec,
				mcpserver.WithGrafanaAlertQuery(grafanaAlertQuery),
				mcpserver.WithCloudSigma(cloudSigmaRegistry),
				mcpserver.WithKubernetes(k8sService),
				mcpserver.WithIPRotationPolicy(ipRotationAutomation.PoliciesOrNil(), ipRotationAutomation.EngineOrNil()))
			// The CloudSigma admin surface is a separate read-only route group.
			if err := cloudsigmaapi.Register(r, apiStore, cloudSigmaRegistry); err != nil {
				slog.Error("mount cloudsigma admin api", "error", err.Error())
			}
			// Grafana alert webhook receiver. Mounted only when a secret is
			// configured: an endpoint that can only reject is not mounted, so
			// operators are not misled into thinking it is live. Once mounted
			// it is strictly fail-closed and never executes server actions.
			if webhookHandler != nil {
				r.POST(grafanawebhook.WebhookPath, webhookHandler.Handle)
			}
		},
		InitFunc: []func() error{
			func() error {
				var err error
				mongoStore, err = store.New(ctx, appCfg.Mongo.ClientKey, appCfg.Mongo.Database, appCfg.Redis.SessionClientKey)
				if err != nil {
					return fmt.Errorf("connect MongoDB: %w", err)
				}
				if err := mongoStore.EnsureAuthIndexes(ctx); err != nil {
					return fmt.Errorf("ensure auth indexes: %w", err)
				}
				if err := mongoStore.EnsureServerIndexes(ctx); err != nil {
					return fmt.Errorf("ensure server indexes: %w", err)
				}
				if err := mongoStore.EnsureMonitorIndexes(ctx); err != nil {
					return fmt.Errorf("ensure monitor indexes: %w", err)
				}
				if err := mongoStore.EnsureAuditIndexes(ctx); err != nil {
					return fmt.Errorf("ensure audit indexes: %w", err)
				}
				if err := mongoStore.EnsureGroupIndexes(ctx); err != nil {
					return fmt.Errorf("ensure group indexes: %w", err)
				}
				if err := bootstrap.EnsureCertificateIndexes(ctx, mongoStore); err != nil {
					return err
				}
				if err := bootstrap.EnsureServerIPHistoryIndexes(ctx, mongoStore, appCfg.IPHistory.RetentionDays); err != nil {
					return err
				}
				if err := mongoStore.EnsureMcpTokenIndexes(ctx); err != nil {
					return fmt.Errorf("ensure mcp token indexes: %w", err)
				}
				if err := mongoStore.EnsureResultIndexes(ctx); err != nil {
					return fmt.Errorf("ensure result indexes: %w", err)
				}
				if err := mongoStore.EnsureIPRotationIndexes(ctx); err != nil {
					return fmt.Errorf("ensure ip rotation indexes: %w", err)
				}
				if err := mongoStore.EnsureIPRotationPolicyIndexes(ctx); err != nil {
					return fmt.Errorf("ensure ip rotation policy indexes: %w", err)
				}
				// The consumer cursor lives in its own collection, so its index is
				// created separately. It is a performance hint rather than a
				// correctness mechanism, but an unindexed collection would make
				// operator lag inspection a scan.
				if err := mongoStore.EnsureIPRotationPolicyCursorIndexes(ctx); err != nil {
					return fmt.Errorf("ensure ip rotation policy cursor indexes: %w", err)
				}
				if n, err := mongoStore.ScrubLegacyIPRotationSecrets(ctx); err != nil {
					return fmt.Errorf("scrub legacy ip rotation secrets: %w", err)
				} else if n > 0 {
					log.Printf("ip rotation: removed legacy inline secrets from %d config(s); they are disabled until re-configured with credential_ref", n)
				}
				if err := bootstrapAdmin(ctx, mongoStore); err != nil {
					return fmt.Errorf("bootstrap admin user: %w", err)
				}

				archiver, archiveEnabled, err = newArchiver(appCfg.Archive)
				if err != nil {
					return fmt.Errorf("init archive: %w", err)
				}
				if archiveEnabled {
					log.Println("S3 check-result archiving enabled")
				}

				sshRunner, err = nlssh.New(nlssh.Config{
					KeyPath:             appCfg.SSH.KeyPath,
					User:                appCfg.SSH.User,
					Port:                appCfg.SSH.Port,
					KnownHostsPath:      appCfg.SSH.KnownHostsPath,
					InsecureSkipHostKey: appCfg.SSH.InsecureSkipHostKey,
				})
				if err != nil {
					return fmt.Errorf("init ssh: %w", err)
				}
				if sshRunner != nil {
					log.Println("SSH remote execution enabled")
					// Async SSH jobs keep their runtime state in the same
					// Redis instance that already backs sessions.
					redisKey := appCfg.Redis.SessionClientKey
					if redisKey == "" {
						redisKey = "session"
					}
					rdb := bfredis.GetClient(redisKey)
					if rdb == nil {
						return fmt.Errorf("init ssh jobs: redis client %q is not configured", redisKey)
					}
					sshJobs = sshjob.NewManager(sshjob.NewRedisStore(rdb, sshjob.RedisStoreOptions{}), sshRunner, sshjob.Config{})
					log.Println("async SSH jobs enabled")
				}
				cloudSigmaRegistry, err = newCloudSigmaRegistry(appCfg.CloudSigma)
				if err != nil {
					return fmt.Errorf("init cloudsigma: %w", err)
				}
				// Kubernetes cluster connections live in MongoDB and are managed
				// from the Web console. The registry is built from the stored
				// records at startup and hot-reloaded after every write, so adding,
				// rotating, disabling or deleting a cluster needs no restart.
				//
				// Credentials never come from a file path or an environment
				// variable: every connection is built from material an
				// administrator submitted through the console, and a record that
				// cannot be built is kept as unavailable rather than falling back
				// to the host's default kubeconfig. Zero clusters is a normal
				// state, not a disabled feature: the console mounts so the first
				// cluster can be added.
				if err := mongoStore.EnsureKubernetesClusterIndexes(ctx); err != nil {
					return fmt.Errorf("ensure kubernetes cluster indexes: %w", err)
				}
				k8sLogger := slog.Default().With("component", "kubernetes")
				k8sRegistry := k8s.NewRegistry(k8s.WithLogger(k8sLogger))
				// Page through the collection rather than taking one page: a
				// deployment with more clusters than a single page would otherwise
				// silently start with only the first batch, and the missing
				// clusters would look deleted.
				pageToken := ""
				for {
					storedClusters, next, err := mongoStore.ListKubernetesClusters(ctx, 200, pageToken)
					if err != nil {
						return fmt.Errorf("load kubernetes clusters: %w", err)
					}
					for _, record := range storedClusters {
						// A record that cannot be built is recorded as unavailable
						// by Upsert itself; a startup must not fail because one
						// document is damaged, or an operator could not reach the
						// console that would fix it.
						_ = k8sRegistry.Upsert(record)
					}
					if next == "" {
						break
					}
					pageToken = next
				}
				k8sService = k8s.NewService(k8sRegistry, k8s.WithAuditSink(mongoStore), k8s.WithServiceLogger(k8sLogger))
				// The cluster-connection manager is the only writer of the
				// kubernetes_clusters collection and the only caller of the
				// registry's hot-reload methods. It is a separate object from the
				// domain service because the two serve different audiences: the
				// service answers k8s_viewer and k8s_operator, while the manager is
				// admin-only and decides which clusters exist at all.
				//
				// The store is the narrow cluster interface, not the wide store, so
				// the manager cannot reach any other collection even by mistake.
				clusterStore, clusterStoreOK := store.KubernetesClusterStoreOf(mongoStore)
				if !clusterStoreOK {
					return fmt.Errorf("init kubernetes cluster manager: cluster store unavailable")
				}
				k8sClusterManager = k8s.NewClusterManager(
					clusterStore, k8sRegistry, mongoStore,
					k8s.WithClusterManagerLogger(k8sLogger),
				)
				log.Printf("kubernetes multi-cluster surface enabled with %d cluster(s)", k8sRegistry.Len())
				if err := initGrafanaWebhook(ctx, appCfg.GrafanaWebhook, mongoStore, webhookSinkSlot, &webhookHandler); err != nil {
					return err
				}
				// Reads share the receiver's collections but do not depend on the
				// endpoint being mounted. The consumer scans the same store through
				// its own narrow port, so alert evaluation and alert history cannot
				// drift apart.
				if db := mongoStore.Database(); db != nil {
					alertStore := grafanawebhook.NewMongoStore(db)
					grafanaAlertQuery = alertStore
					grafanaAlertReader = alertStore
					// The consumer scans through the store's ascending method, so a
					// backlog larger than one page cannot make it skip older events.
					grafanaAlertScanner = mongoStore
				}
				certRuntime = bootstrap.InitCertificates(mongoStore, corelog.FromContext(context.Background()))
				ipHistoryRuntime, err = bootstrap.InitIPHistory(bootstrap.IPHistoryConfig{
					Enabled:                  appCfg.IPHistory.Enabled,
					RetentionDays:            appCfg.IPHistory.RetentionDays,
					DNSServers:               appCfg.IPHistory.DNSServers,
					DNSTimeoutSeconds:        appCfg.IPHistory.DNSTimeoutSeconds,
					MinSampleIntervalSeconds: appCfg.IPHistory.MinSampleIntervalSeconds,
					MaxSampleIntervalSeconds: appCfg.IPHistory.MaxSampleIntervalSeconds,
					PollIntervalSeconds:      appCfg.IPHistory.PollIntervalSeconds,
					LeaseDurationSeconds:     appCfg.IPHistory.LeaseDurationSeconds,
				}, mongoStore, corelog.FromContext(context.Background()))
				if err != nil {
					return err
				}

				// The IP rotation executor is the only path that can send a
				// rotation POST. Its credential resolver reads the deployment's
				// environment, never MongoDB.
				if appCfg.IPRotation.Disabled {
					log.Println("ip rotation executor disabled by configuration")
				} else {
					factory := ipRotationProviderFactory{inner: &httppost.Factory{
						Configs:     mongoStore,
						Credentials: httppost.EnvCredentialResolver{},
						Policy: httppost.Policy{
							AllowInsecureHTTP:        appCfg.IPRotation.AllowInsecureHTTP,
							AllowPrivateDestinations: appCfg.IPRotation.AllowPrivateDestinations,
							Logger:                   slog.Default().With("component", "ip-rotation-provider"),
						},
					}}
					ipRotationExec = executor.New(
						mongoStore,
						factory,
						executor.NetObserver{
							AllowPrivateDestinations: appCfg.IPRotation.AllowPrivateDestinations,
						},
						func(ctx context.Context, ref string) error {
							_, err := (httppost.EnvCredentialResolver{}).Resolve(ctx, ref)
							return err
						},
						slog.Default().With("component", "ip-rotation-executor"),
						executor.Config{
							PollInterval:             time.Duration(appCfg.IPRotation.PollIntervalSeconds) * time.Second,
							ConfirmationTTL:          time.Duration(appCfg.IPRotation.ConfirmationTTLSeconds) * time.Second,
							DispatchLease:            time.Duration(appCfg.IPRotation.DispatchLeaseSeconds) * time.Second,
							AllowInsecureHTTP:        appCfg.IPRotation.AllowInsecureHTTP,
							AllowPrivateDestinations: appCfg.IPRotation.AllowPrivateDestinations,
						},
						// The pre-dispatch automation re-check. It is installed here,
						// before the engine exists, and filled by the automation
						// initialisation below. Until then it refuses automated
						// operations, which is the safe answer: an automated POST
						// whose authorization cannot be re-checked must not be sent.
						// The manual path never consults it.
						executor.WithAutomationGuard(ipRotationGuardSlot),
					)
					log.Println("ip rotation executor enabled")
				}
				// The automation engine evaluates recorded alerts against policies
				// and, for the two acting modes, submits through the executor
				// above. It is off unless explicitly enabled, and it needs both the
				// executor and the alert reader: automation without either would
				// record operations nobody dispatches, or evaluate nothing.
				automationCfg := bootstrap.IPRotationAutomationConfig{
					Disabled:            appCfg.IPRotationPolicy.Disabled,
					PollIntervalSeconds: appCfg.IPRotationPolicy.PollIntervalSeconds,
					BatchSize:           appCfg.IPRotationPolicy.BatchSize,
				}
				if ipRotationExec == nil && !automationCfg.Disabled {
					log.Println("ip rotation automation policy disabled: the rotation executor is off")
					automationCfg.Disabled = true
				}
				if automationCfg.Disabled {
					if appCfg.IPRotationPolicy.Disabled {
						log.Println("ip rotation automation policy disabled by configuration")
					}
				} else {
					ipRotationAutomation, err = bootstrap.InitIPRotationAutomation(
						automationCfg, mongoStore, grafanaAlertReader, grafanaAlertScanner,
						ipRotationExec, ipRotationGuardSlot, webhookSinkSlot,
						slog.Default().With("component", "iprotation-automation"),
					)
					if err != nil {
						return err
					}
				}
				return nil
			},
			func() error {
				certCtx, cancel := context.WithCancel(schedCtx)
				certRunnerCancel = cancel
				certRuntime.StartBackground(certCtx, certReconcilerDone)
				// DDNS IP tracking samples only Servers an admin explicitly
				// configured, and never touches the monitor scheduler.
				ipHistoryRuntime.StartBackground(ipHistoryCtx)
				go func() {
					archiver.Run(schedCtx)
					close(archiveDone)
				}()
				alerter := alert.New(mongoStore, slog.Default().With("component", "alert"))
				sched := scheduler.New(mongoStore, archiver).WithAlerter(alerter)
				go func() {
					sched.Start(schedCtx)
					close(schedDone)
				}()
				if ipRotationExec != nil {
					go func() {
						ipRotationExec.Run(schedCtx)
						close(ipRotationDone)
					}()
				} else {
					close(ipRotationDone)
				}
				// The automation consumer is a separate worker on its own schedule.
				// It reads recorded events and submits through the executor; it is
				// never on the webhook HTTP path, so a slow policy, notifier or
				// provider cannot delay an inbound delivery.
				ipRotationAutomation.StartBackground(schedCtx, ipRotationPolicyDone)
				return nil
			},
		},
		TeardownFunc: []func() error{
			func() error {
				// Abort this instance's async SSH jobs and mark them lost
				// while Redis is still open.
				if sshJobs != nil {
					jobsCtx, jobsCancel := context.WithTimeout(context.Background(), 10*time.Second)
					sshJobs.Shutdown(jobsCtx)
					jobsCancel()
				}
				cancelSched()
				if certRunnerCancel != nil {
					certRunnerCancel()
				}
				if ipHistoryRuntime != nil && ipHistoryRuntime.ManagerOrNil() != nil {
					// Shutdown order matters. The poll loop is tracked by the
					// worker's task WaitGroup and only exits on ctx.Done(), so it
					// must be cancelled BEFORE waiting — otherwise the wait can
					// never observe it finish and blocks for the whole timeout.
					//
					// Stop admission first, cancel the loop so it can observe
					// Done, then wait for the loop and any in-flight attempt. Each
					// in-flight attempt runs on a detached, lease-bounded context,
					// so cancelling here does not abort its commit or orphan the
					// tracker lease.
					ipHistoryRuntime.StopClaiming()
					cancelIPHistory()
					ipWaitCtx, ipWaitCancel := context.WithTimeout(context.Background(), 30*time.Second)
					ipHistoryRuntime.Teardown(ipWaitCtx)
					ipWaitCancel()
				}
				if certRuntime != nil && certRuntime.Manager != nil {
					certRuntime.Manager.SetClaimingLeases(false)
					opGrace := certmanager.OperationAttemptGracePeriod + 30*time.Second
					opWaitCtx, opWaitCancel := context.WithTimeout(context.Background(), opGrace)
					certRuntime.Manager.WaitForInflightOperations(opWaitCtx)
					opWaitCancel()
				}
				select {
				case <-certReconcilerDone:
				case <-time.After(certmanager.OperationAttemptGracePeriod + 30*time.Second):
					log.Println("certificate background shutdown timed out")
				}
				// Wait for in-flight probes to finish before closing the store
				// so no probe writes to a closed MongoDB client.
				select {
				case <-schedDone:
				case <-time.After(15 * time.Second):
					log.Println("scheduler shutdown timed out")
				}
				// Wait for the rotation executor too: it may be inside the one
				// POST an operation is allowed, and its result must be recorded
				// before the client closes. A provider timeout bounds this.
				//
				// Order matters and is deliberate: the policy consumer is waited for
				// FIRST (below, before the executor), because it is what submits new
				// automated operations. Draining it before waiting on the executor
				// means no new operation is recorded while we are waiting for the
				// executor to finish, so the wait cannot be extended indefinitely by
				// fresh submissions. Only then is the executor awaited, and only
				// after both is MongoDB closed.
				select {
				case <-ipRotationPolicyDone:
				case <-time.After(30 * time.Second):
					log.Println("ip rotation automation consumer shutdown timed out")
				}
				select {
				case <-ipRotationDone:
				case <-time.After(70 * time.Second):
					log.Println("ip rotation executor shutdown timed out")
				}
				// Wait for the archiver to drain and flush any buffered
				// results before the process exits.
				select {
				case <-archiveDone:
				case <-time.After(35 * time.Second):
					log.Println("archive flush timed out on shutdown")
				}
				if mongoStore != nil {
					shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer shutdownCancel()
					if err := mongoStore.Close(shutdownCtx); err != nil {
						log.Printf("close MongoDB: %v", err)
					}
				}
				return nil
			},
		},
	}

	application := app.New(config)
	application.Run()
}

// ipRotationPolicyStore reaches the automation policy persistence behind the
// status-view invalidation wrapper. A deployment whose store has no policy
// surface gets nil, which the Connect layer treats as "automation not
// available" rather than as an empty policy list.
func ipRotationPolicyStore(st store.Store) store.IPRotationPolicyStore {
	policies, ok := store.IPRotationPolicyStoreOf(st)
	if !ok {
		return nil
	}
	return policies
}

// newArchiver wires the S3 archiver against a Butterfly-managed S3 client.
// When ArchiveConfig.ClientKey is empty or the client/bucket are missing from
// Butterfly configuration, archiving is disabled and a Noop archiver is
// returned.
func newArchiver(cfg archiveConfig) (archive.Archiver, bool, error) {
	if cfg.ClientKey == "" {
		return archive.Noop{}, false, nil
	}
	client := bfs3.GetClient(cfg.ClientKey)
	bucket := bfs3.GetBucket(cfg.ClientKey)
	if client == nil || bucket == "" {
		return nil, false, fmt.Errorf("archive.client_key %q is not configured; set store.s3.%s.bucket in Butterfly configuration", cfg.ClientKey, cfg.ClientKey)
	}
	return archive.New(client, archive.Config{
		Bucket:        bucket,
		Prefix:        cfg.Prefix,
		BatchSize:     cfg.BatchSize,
		FlushInterval: time.Duration(cfg.FlushIntervalSeconds) * time.Second,
	}, slog.Default())
}

// newCloudSigmaRegistry loads the controlled local instance bindings. An empty
// bindings_path leaves the feature disabled: the returned registry is non-nil but
// refuses every lookup, so the Admin API and MCP tools are not mounted.
//
// The resolver is built from the credential references the binding file declares,
// so the environment variables an operator must set are exactly the ones the file
// names. A reference the file does not declare cannot be resolved at runtime.
func newCloudSigmaRegistry(cfg cloudSigmaConfig) (*cloudsigma.Registry, error) {
	if cfg.BindingsPath == "" {
		return cloudsigma.LoadRegistry("", cloudsigma.RegistryOptions{})
	}
	refs, err := cloudsigma.DeclaredCredentialRefs(cfg.BindingsPath)
	if err != nil {
		return nil, err
	}
	resolver, err := cloudsigma.NewEnvCredentialResolver(refs...)
	if err != nil {
		return nil, err
	}
	registry, err := cloudsigma.LoadRegistry(cfg.BindingsPath, cloudsigma.RegistryOptions{
		Resolver: resolver,
		Timeout:  time.Duration(cfg.TimeoutSeconds) * time.Second,
	})
	if err != nil {
		return nil, err
	}
	log.Printf("CloudSigma read-only surface enabled with %d binding(s)", len(registry.ServerIDs()))
	return registry, nil
}

// bootstrapAdmin initializes the admin account from the environment.
// ADMIN_PASSWORD is required to (re)set the admin credentials; ADMIN_EMAIL is
// optional and defaults to admin@neo-line.local. When ADMIN_PASSWORD is unset
// the admin account is left untouched.
//
// The default email keeps the pre-rename domain on purpose: an existing
// deployment already has its admin user stored under that address, so changing
// the default would create a second admin account on the next start instead of
// rotating the existing one.
func bootstrapAdmin(ctx context.Context, st store.Store) error {
	password := os.Getenv("ADMIN_PASSWORD")
	if password == "" {
		log.Println("ADMIN_PASSWORD not set, skipping admin user initialization")
		return nil
	}
	email := os.Getenv("ADMIN_EMAIL")
	if email == "" {
		email = "admin@neo-line.local"
	}
	if err := st.EnsureAdminUser(ctx, email, password); err != nil {
		return err
	}
	log.Printf("admin user ensured: %s", email)
	return nil
}

// initGrafanaWebhook wires the Grafana alert webhook receiver.
//
// It is a no-op when no secret is configured: the endpoint stays unmounted
// rather than being mounted in an always-rejecting state. When configured, it
// ensures the receiver's own indexes and builds a handler whose sink only
// signals the automation consumer — this endpoint records alerts and never
// rotates IPs, calls providers, or touches any server.
func initGrafanaWebhook(ctx context.Context, cfg grafanaWebhookConfig, mongoStore *store.MongoStore, sink grafanawebhook.EventSink, out **grafanawebhook.Handler) error {
	bearer := strings.TrimSpace(os.Getenv("GRAFANA_WEBHOOK_BEARER_TOKEN"))
	if bearer == "" {
		bearer = strings.TrimSpace(cfg.BearerToken)
	}
	hmacSecret := strings.TrimSpace(os.Getenv("GRAFANA_WEBHOOK_HMAC_SECRET"))
	if hmacSecret == "" {
		hmacSecret = strings.TrimSpace(cfg.HMACSecret)
	}

	serviceCfg := grafanawebhook.ServiceConfig{
		BearerToken:        bearer,
		HMACSecret:         hmacSecret,
		TimestampWindow:    time.Duration(cfg.TimestampWindowSeconds) * time.Second,
		RateLimitPerMinute: cfg.RateLimitPerMinute,
		MaxBodyBytes:       cfg.MaxBodyBytes,
		MaxAlertsPerBatch:  cfg.MaxAlertsPerBatch,
	}
	if mongoStore == nil {
		return fmt.Errorf("init grafana webhook: mongo store is not ready")
	}
	db := mongoStore.Database()
	if db != nil {
		// 索引在只要有数据库句柄时就创建，与接收端是否启用无关。
		// 只读副本（例如仅提供查询的实例）同样需要查询索引，否则
		// ListAlertEvents 等会退化为 COLLSCAN。用启动超时 ctx 而非
		// context.Background()，避免建索引卡住整个启动流程（NB3）。
		if err := grafanawebhook.EnsureIndexes(ctx, db); err != nil {
			return fmt.Errorf("ensure grafana webhook indexes: %w", err)
		}
	}
	if !serviceCfg.Enabled() {
		log.Println("grafana webhook receiver disabled: no bearer_token or hmac_secret configured")
		return nil
	}
	if db == nil {
		return fmt.Errorf("init grafana webhook: mongo database is not available")
	}
	if err := grafanawebhook.EnsureMetrics(); err != nil {
		return err
	}

	serviceCfg.Mongo = db
	// The shared session Redis backs rate limiting and replay protection.
	// A nil client leaves both defences returning 503 (fail-closed) rather
	// than silently degrading to in-process state.
	serviceCfg.Redis = mongoStore.RedisClient()
	// The sink is the only permitted coupling between the receiver and
	// automation. It requests a consumer pass and returns; it never performs an
	// external action, reads a policy or writes a database row. When automation
	// is off the slot stays a no-op, and the receiver is unaffected either way:
	// this endpoint records alerts and nothing else.
	if sink == nil {
		sink = grafanawebhook.NoopEventSink{}
	}
	serviceCfg.Sink = sink

	handler, err := grafanawebhook.NewService(serviceCfg)
	if err != nil {
		return fmt.Errorf("init grafana webhook: %w", err)
	}
	*out = handler
	log.Println("grafana webhook receiver enabled at " + grafanawebhook.WebhookPath)
	return nil
}

// ipRotationProviderFactory adapts httppost.Factory to executor.ProviderFactory.
// The factory returns a concrete *httppost.Provider so its own tests stay
// straightforward; the executor only needs the iprotation.Provider contract.
type ipRotationProviderFactory struct {
	inner *httppost.Factory
}

func (f ipRotationProviderFactory) ProviderFor(ctx context.Context, serverID string, wantRevision uint64) (iprotation.Provider, error) {
	provider, err := f.inner.ProviderFor(ctx, serverID, wantRevision)
	if err != nil {
		return nil, err
	}
	return provider, nil
}
