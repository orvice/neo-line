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
	nlssh "github.com/orvice/neo-line/internal/ssh"
	"github.com/orvice/neo-line/internal/store"
	"github.com/orvice/neo-line/pkg/proto/neoline/v1/neolinev1connect"
)

// BasePath is the URL prefix the Connect handlers are mounted under. Browser
// clients point their transport baseUrl here.
const BasePath = "/api/grpc"

// Service implements every neoline.v1 Connect handler against the store.
type Service struct {
	store        store.Store
	certManager  *certmanager.Manager
	ssh          *nlssh.Runner
	loginLimiter *loginLimiter
	// grafanaAlerts backs the read-only GrafanaAlertService. It is optional so
	// deployments that never enable the Grafana receiver are unaffected; when
	// it is nil those four procedures fail closed instead of answering with an
	// empty page.
	grafanaAlerts grafanawebhook.EventQuery
}

// Option customises the Connect service at registration time. Options are
// variadic so existing callers (and tests) keep working unchanged.
type Option func(*Service)

// WithGrafanaAlertQuery backs the read-only Grafana alert queries with query.
func WithGrafanaAlertQuery(query grafanawebhook.EventQuery) Option {
	return func(s *Service) { s.grafanaAlerts = query }
}

func New(st store.Store, certMgr *certmanager.Manager, ssh *nlssh.Runner, opts ...Option) *Service {
	svc := &Service{store: st, certManager: certMgr, ssh: ssh, loginLimiter: newLoginLimiter()}
	for _, opt := range opts {
		if opt != nil {
			opt(svc)
		}
	}
	return svc
}

// Register mounts the Connect handlers on the Gin engine under BasePath.
func Register(r *gin.Engine, st store.Store, certMgr *certmanager.Manager, ssh *nlssh.Runner, serviceOpts ...Option) {
	svc := New(st, certMgr, ssh, serviceOpts...)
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
	mux.Handle(neolinev1connect.NewDataServiceHandler(svc, handlerOpts, connect.WithReadMaxBytes(16<<20)))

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
