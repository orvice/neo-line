// Package connectapi serves the neo-line API over Connect (gRPC, gRPC-Web, and
// the Connect protocol) backed by the same store layer the dashboard uses. It
// is mounted on the existing Gin engine under the /api/grpc path prefix.
package connectapi

import (
	"net/http"

	"connectrpc.com/connect"
	"github.com/gin-gonic/gin"
	"github.com/orvice/neo-line/internal/certmanager"
	"github.com/orvice/neo-line/internal/grafanawebhook"
	"github.com/orvice/neo-line/internal/iphistory"
	"github.com/orvice/neo-line/internal/iprotation/executor"
	"github.com/orvice/neo-line/internal/k8s"
	nlssh "github.com/orvice/neo-line/internal/ssh"
	"github.com/orvice/neo-line/internal/store"
	"github.com/orvice/neo-line/pkg/proto/neoline/v1/neolinev1connect"
)

// BasePath is the URL prefix the Connect handlers are mounted under. Browser
// clients point their transport baseUrl here.
const BasePath = "/api/grpc"

// Service implements every neoline.v1 Connect handler against the store.
type Service struct {
	store          store.Store
	certManager    *certmanager.Manager
	ssh            *nlssh.Runner
	ipHistory      *iphistory.Manager
	ipRotationExec *executor.Service
	loginLimiter   *loginLimiter
	// grafanaAlerts backs the read-only GrafanaAlertService. It is optional so
	// deployments that never enable the Grafana receiver are unaffected; when
	// it is nil those four procedures fail closed instead of answering with an
	// empty page.
	grafanaAlerts grafanawebhook.EventQuery
	// kubernetes backs the KubernetesService. It is optional: when no cluster is
	// configured the handlers answer a precise "not configured" instead of
	// reporting an empty cluster list.
	kubernetes *k8s.Service
}

// Option customises the Connect service at registration time. Options are
// variadic so existing callers (and tests) keep working unchanged.
type Option func(*Service)

// WithGrafanaAlertQuery backs the read-only Grafana alert queries with query.
func WithGrafanaAlertQuery(query grafanawebhook.EventQuery) Option {
	return func(s *Service) { s.grafanaAlerts = query }
}

// WithKubernetes attaches the shared Kubernetes domain service, enabling the
// KubernetesService handlers. Without it those procedures report "not
// configured" rather than serving an empty list that looks like a working
// feature with no clusters.
func WithKubernetes(svc *k8s.Service) Option {
	return func(s *Service) { s.kubernetes = svc }
}

// New builds the Connect service. ipHistory may be nil when the DDNS observation
// worker is disabled; RefreshServerIP then reports Unimplemented instead of
// pretending to sample.
func New(st store.Store, certMgr *certmanager.Manager, ssh *nlssh.Runner, ipHistory *iphistory.Manager, opts ...Option) *Service {
	svc := &Service{store: st, certManager: certMgr, ssh: ssh, ipHistory: ipHistory, loginLimiter: newLoginLimiter()}
	for _, opt := range opts {
		if opt != nil {
			opt(svc)
		}
	}
	return svc
}

// WithIPRotation attaches the IP rotation executor, enabling the
// IPRotationService handlers. Without it those procedures fail closed.
func (s *Service) WithIPRotation(exec *executor.Service) *Service {
	s.ipRotationExec = exec
	return s
}

// Register mounts the Connect handlers on the Gin engine under BasePath.
//
// ipHistory may be nil when the DDNS observation worker is disabled. ipRotation
// may be nil too; the IPRotationService handlers then fail closed.
func Register(r *gin.Engine, st store.Store, certMgr *certmanager.Manager, ssh *nlssh.Runner, ipHistory *iphistory.Manager, ipRotation *executor.Service, serviceOpts ...Option) {
	svc := New(st, certMgr, ssh, ipHistory, serviceOpts...).WithIPRotation(ipRotation)
	// Audit must wrap auth so rejected (unauthenticated/forbidden) calls are
	// recorded too; auth fills the session holder for actor attribution.
	handlerOpts := connect.WithInterceptors(svc.auditInterceptor(), svc.authInterceptor())

	mux := http.NewServeMux()
	mux.Handle(neolinev1connect.NewAuthServiceHandler(svc, handlerOpts))
	mux.Handle(neolinev1connect.NewAuditLogServiceHandler(svc, handlerOpts))
	// Read-only Grafana alert queries. Admin-only via requiresAdmin and audited
	// by the same auditInterceptor as every other procedure.
	mux.Handle(neolinev1connect.NewGrafanaAlertServiceHandler(svc, handlerOpts))
	mux.Handle(neolinev1connect.NewSettingsServiceHandler(svc, handlerOpts))
	mux.Handle(neolinev1connect.NewStatusServiceHandler(svc, handlerOpts))
	mux.Handle(neolinev1connect.NewServerServiceHandler(svc, handlerOpts))
	mux.Handle(neolinev1connect.NewMonitorServiceHandler(svc, handlerOpts))
	mux.Handle(neolinev1connect.NewMonitorGroupServiceHandler(svc, handlerOpts))
	mux.Handle(neolinev1connect.NewNotifyGroupServiceHandler(svc, handlerOpts))
	mux.Handle(neolinev1connect.NewDNSProviderAccountServiceHandler(svc, handlerOpts))
	mux.Handle(neolinev1connect.NewCertificateIssuerServiceHandler(svc, handlerOpts))
	mux.Handle(neolinev1connect.NewManagedCertificateServiceHandler(svc, handlerOpts))
	mux.Handle(neolinev1connect.NewCertificateAccessTokenServiceHandler(svc, handlerOpts))
	mux.Handle(neolinev1connect.NewMcpTokenServiceHandler(svc, handlerOpts))
	mux.Handle(neolinev1connect.NewSshServiceHandler(svc, handlerOpts))
	mux.Handle(neolinev1connect.NewServerIPHistoryServiceHandler(svc, handlerOpts))
	mux.Handle(neolinev1connect.NewIPRotationServiceHandler(svc, handlerOpts))
	mux.Handle(neolinev1connect.NewDataServiceHandler(svc, handlerOpts, connect.WithReadMaxBytes(16<<20)))
	// Kubernetes cluster access. Mounted unconditionally: with no cluster
	// configured the handlers answer "not configured", which is more useful to an
	// operator than a 404 that looks like a routing bug. The shared auth and
	// audit interceptors already apply, and the Kubernetes role check lives in
	// the domain service.
	mux.Handle(neolinev1connect.NewKubernetesServiceHandler(svc, handlerOpts))

	certDistSvc := &ServerCertService{parent: svc}
	certDistOpts := connect.WithInterceptors(
		svc.certDistributionAuditInterceptor(),
		svc.certDistributionAuthInterceptor(),
		svc.certDistributionRateLimitInterceptor(),
	)
	mux.Handle(neolinev1connect.NewServerCertificateServiceHandler(certDistSvc, certDistOpts))

	handler := http.StripPrefix(BasePath, mux)
	r.Any(BasePath+"/*any", gin.WrapH(handler))
}

func pageLimit(size uint32) int64 {
	if size == 0 {
		return 50
	}
	return int64(size)
}
