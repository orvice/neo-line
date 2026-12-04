package connectapi

import (
	"context"
	"log/slog"
	"strconv"
	"time"

	"connectrpc.com/connect"
	"github.com/orvice/neo-line/internal/statusview"
	"github.com/orvice/neo-line/internal/store"
	pb "github.com/orvice/neo-line/pkg/proto/neoline/v1"
	"google.golang.org/protobuf/proto"
)

const (
	// statusOverviewCachePrefix is distinct from the legacy REST cache key
	// because the cached payload here is a marshaled protobuf message, not JSON.
	statusOverviewCachePrefix = "status:overview:grpc"
	statusOverviewCacheTTL    = 10 * time.Second
)

// statusOverviewCacheKey isolates each audience's view and pins it to a cache
// version. Public and signed-in overviews differ, so they must never share an
// entry; the version lets a configuration write retire every entry at once.
func statusOverviewCacheKey(audience statusview.Audience, version string) string {
	return statusOverviewCachePrefix + ":" + audience.String() + ":v" + version
}

// statusOverviewCacheVersion reads the current cache version. ok is false when
// the counter cannot be read; callers then bypass the cache entirely rather
// than risk serving an entry that was meant to be retired.
func (s *Service) statusOverviewCacheVersion(ctx context.Context) (version string, ok bool) {
	raw, found, err := s.store.CacheGet(ctx, store.StatusViewVersionKey)
	if err != nil {
		slog.WarnContext(ctx, "status overview cache version read failed", "error", err)
		return "", false
	}
	if !found {
		return "0", true
	}
	if _, err := strconv.ParseInt(string(raw), 10, 64); err != nil {
		slog.WarnContext(ctx, "status overview cache version invalid", "error", err)
		return "", false
	}
	return string(raw), true
}

// GetStatusOverview serves the status page. The audience comes from the
// session the auth interceptor resolved: anonymous callers get public items,
// any valid session also gets login-required ones. The decision is made here,
// on the server, for every request, including cache hits.
func (s *Service) GetStatusOverview(ctx context.Context, _ *connect.Request[pb.GetStatusOverviewRequest]) (*connect.Response[pb.GetStatusOverviewResponse], error) {
	_, authenticated := sessionFromContext(ctx)
	audience := statusview.AudienceFor(authenticated)

	version, cacheable := s.statusOverviewCacheVersion(ctx)
	cacheKey := ""
	if cacheable {
		cacheKey = statusOverviewCacheKey(audience, version)
		if cached, found, err := s.store.CacheGet(ctx, cacheKey); err != nil {
			slog.WarnContext(ctx, "status overview cache read failed", "error", err)
		} else if found {
			out := &pb.GetStatusOverviewResponse{}
			if err := proto.Unmarshal(cached, out); err == nil {
				return connect.NewResponse(out), nil
			}
			slog.WarnContext(ctx, "status overview cache decode failed", "error", err)
		}
	}

	overview, err := statusview.Build(ctx, s.store, audience)
	if err != nil {
		return nil, toConnectError(err)
	}
	out := statusOverviewToProto(overview)

	if cacheable {
		if payload, err := proto.Marshal(out); err != nil {
			slog.WarnContext(ctx, "status overview cache encode failed", "error", err)
		} else if err := s.store.CacheSet(ctx, cacheKey, payload, statusOverviewCacheTTL); err != nil {
			slog.WarnContext(ctx, "status overview cache write failed", "error", err)
		}
	}

	return connect.NewResponse(out), nil
}

func statusOverviewToProto(overview statusview.Overview) *pb.GetStatusOverviewResponse {
	out := &pb.GetStatusOverviewResponse{Groups: make([]*pb.StatusGroup, 0, len(overview.Groups))}
	for _, group := range overview.Groups {
		pg := &pb.StatusGroup{
			Id:          group.ID,
			Name:        group.Name,
			Description: group.Description,
			SortOrder:   group.SortOrder,
			Servers:     make([]*pb.StatusServer, 0, len(group.Servers)),
		}
		for _, server := range group.Servers {
			ps := &pb.StatusServer{
				Id:          server.ID,
				Name:        server.Name,
				Environment: server.Environment,
				Tags:        server.Tags,
				Monitors:    make([]*pb.StatusMonitor, 0, len(server.Monitors)),
				Visibility:  visibilityToProto(server.Visibility),
			}
			for _, monitor := range server.Monitors {
				ps.Monitors = append(ps.Monitors, &pb.StatusMonitor{
					Id:              monitor.ID,
					ServerId:        monitor.ServerID,
					Name:            monitor.Name,
					Kind:            monitor.Kind,
					Status:          monitor.Status,
					IntervalSeconds: monitor.IntervalSeconds,
					LastCheckAt:     timeToTS(monitor.LastCheckAt),
					WarningDays:     monitor.WarningDays,
					CriticalDays:    monitor.CriticalDays,
					Certificate:     publicCertToProto(monitor.Certificate),
					Uptime:          uptimeToProto(monitor.Uptime),
					Visibility:      visibilityToProto(monitor.Visibility),
				})
			}
			pg.Servers = append(pg.Servers, ps)
		}
		out.Groups = append(out.Groups, pg)
	}
	return out
}

func publicCertToProto(cert *statusview.PublicCertificate) *pb.PublicCertificate {
	if cert == nil {
		return nil
	}
	return &pb.PublicCertificate{
		NotBefore:     timeToTS(cert.NotBefore),
		NotAfter:      timeToTS(cert.NotAfter),
		DaysRemaining: cert.DaysRemaining,
	}
}
