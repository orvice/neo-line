// Package connectapi serves the neo-line API over Connect (gRPC, gRPC-Web, and
// the Connect protocol) backed by the same store layer the dashboard uses. It
// is mounted on the existing Gin engine under the /api/grpc path prefix.
package connectapi

import (
	"net/http"

	"connectrpc.com/connect"
	"github.com/gin-gonic/gin"
	"github.com/orvice/neo-line/internal/certmanager"
	"github.com/orvice/neo-line/internal/iphistory"
	"github.com/orvice/neo-line/internal/iprotation/executor"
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
}

// New builds the Connect service. ipHistory may be nil when the DDNS observation
// worker is disabled; RefreshServerIP then reports Unimplemented instead of
// pretending to sample.
func New(st store.Store, certMgr *certmanager.Manager, ssh *nlssh.Runner, ipHistory *iphistory.Manager) *Service {
	return &Service{store: st, certManager: certMgr, ssh: ssh, ipHistory: ipHistory, loginLimiter: newLoginLimiter()}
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
func Register(r *gin.Engine, st store.Store, certMgr *certmanager.Manager, ssh *nlssh.Runner, ipHistory *iphistory.Manager, ipRotation *executor.Service) {
	svc := New(st, certMgr, ssh, ipHistory).WithIPRotation(ipRotation)
	// Audit must wrap auth so rejected (unauthenticated/forbidden) calls are
	// recorded too; auth fills the session holder for actor attribution.
	opts := connect.WithInterceptors(svc.auditInterceptor(), svc.authInterceptor())

	mux := http.NewServeMux()
	mux.Handle(neolinev1connect.NewAuthServiceHandler(svc, opts))
	mux.Handle(neolinev1connect.NewAuditLogServiceHandler(svc, opts))
	mux.Handle(neolinev1connect.NewSettingsServiceHandler(svc, opts))
	mux.Handle(neolinev1connect.NewStatusServiceHandler(svc, opts))
	mux.Handle(neolinev1connect.NewServerServiceHandler(svc, opts))
	mux.Handle(neolinev1connect.NewMonitorServiceHandler(svc, opts))
	mux.Handle(neolinev1connect.NewMonitorGroupServiceHandler(svc, opts))
	mux.Handle(neolinev1connect.NewNotifyGroupServiceHandler(svc, opts))
	mux.Handle(neolinev1connect.NewDNSProviderAccountServiceHandler(svc, opts))
	mux.Handle(neolinev1connect.NewCertificateIssuerServiceHandler(svc, opts))
	mux.Handle(neolinev1connect.NewManagedCertificateServiceHandler(svc, opts))
	mux.Handle(neolinev1connect.NewCertificateAccessTokenServiceHandler(svc, opts))
	mux.Handle(neolinev1connect.NewMcpTokenServiceHandler(svc, opts))
	mux.Handle(neolinev1connect.NewSshServiceHandler(svc, opts))
	mux.Handle(neolinev1connect.NewServerIPHistoryServiceHandler(svc, opts))
	mux.Handle(neolinev1connect.NewIPRotationServiceHandler(svc, opts))
	mux.Handle(neolinev1connect.NewDataServiceHandler(svc, opts, connect.WithReadMaxBytes(16<<20)))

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
