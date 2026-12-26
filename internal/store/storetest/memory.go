// Package storetest provides an in-memory store.Store for tests that need the
// server, monitor, group, session and cache behaviour behind the status page
// without MongoDB or Redis. Anything not implemented here panics through the
// embedded nil interface, which proves a request never reached that code.
package storetest

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/orvice/neo-line/internal/store"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// Memory is a concurrency-safe in-memory store. Visibility handling mirrors
// MongoStore: create defaults to public, update keeps the stored value when the
// field is omitted, and invalid values are rejected.
type Memory struct {
	store.Store

	mu       sync.Mutex
	servers  map[string]store.Server
	monitors map[string]store.Monitor // key: serverID/monitorID
	groups   []store.MonitorGroup
	sessions map[string]store.Session
	cache    map[string][]byte
	users    map[string]memoryUser
	// k8sClusters holds console-managed cluster connections by id.
	k8sClusters map[string]store.KubernetesCluster

	sessionSeq int

	// CacheReads counts CacheGet calls; tests use it to prove a response was
	// served from a hot cache entry.
	CacheReads int
	// UptimeReads records every monitor whose history was read.
	UptimeReads []string
	// Builds counts ListMonitorGroups calls, i.e. overview rebuilds.
	Builds int
}

// NewMemory returns an empty store.
func NewMemory() *Memory {
	return &Memory{
		servers:     map[string]store.Server{},
		monitors:    map[string]store.Monitor{},
		sessions:    map[string]store.Session{},
		cache:       map[string][]byte{},
		k8sClusters: map[string]store.KubernetesCluster{},
	}
}

func monitorKey(serverID, monitorID string) string { return serverID + "/" + monitorID }

// Seed inserts records verbatim, without defaults, so tests can create legacy
// documents that predate the visibility field.
func (m *Memory) Seed(servers []store.Server, monitors []store.Monitor, groups []store.MonitorGroup) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range servers {
		m.servers[s.ID] = s
	}
	for _, mon := range monitors {
		m.monitors[monitorKey(mon.ServerID, mon.ID)] = mon
	}
	m.groups = append(m.groups, groups...)
}

// AddSession registers a session token valid until expiresAt.
func (m *Memory) AddSession(token, role string, expiresAt time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions[token] = store.Session{Token: token, UserID: "u-" + token, Email: token + "@example.com", Role: role, ExpiresAt: expiresAt}
}

func (m *Memory) GetSession(_ context.Context, token string) (store.Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[token]
	if !ok || time.Now().After(s.ExpiresAt) {
		return store.Session{}, mongo.ErrNoDocuments
	}
	return s, nil
}

func (m *Memory) DeleteSession(_ context.Context, token string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sessions, token)
	return nil
}

func (m *Memory) CacheGet(_ context.Context, key string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.CacheReads++
	v, ok := m.cache[key]
	return v, ok, nil
}

// CacheSet ignores the TTL: tests control freshness through the version key.
func (m *Memory) CacheSet(_ context.Context, key string, data []byte, _ time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cache[key] = append([]byte(nil), data...)
	return nil
}

func (m *Memory) CacheIncr(_ context.Context, key string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := int64(0)
	if raw, ok := m.cache[key]; ok {
		parsed, err := strconv.ParseInt(string(raw), 10, 64)
		if err != nil {
			return 0, err
		}
		n = parsed
	}
	n++
	m.cache[key] = []byte(strconv.FormatInt(n, 10))
	return n, nil
}

// CacheKeys returns every cache key, for isolation assertions.
func (m *Memory) CacheKeys() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	keys := make([]string, 0, len(m.cache))
	for k := range m.cache {
		keys = append(keys, k)
	}
	return keys
}

func (m *Memory) CreateServer(_ context.Context, server store.Server) (store.Server, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if server.ID == "" {
		server.ID = fmt.Sprintf("srv_%d", len(m.servers)+1)
	}
	v, err := store.ResolveVisibility(server.Visibility, store.VisibilityPublic)
	if err != nil {
		return store.Server{}, err
	}
	server.Visibility = v
	m.servers[server.ID] = server
	return server, nil
}

func (m *Memory) GetServer(_ context.Context, id string) (store.Server, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.servers[id]
	if !ok {
		return store.Server{}, mongo.ErrNoDocuments
	}
	return s, nil
}

func (m *Memory) UpdateServer(_ context.Context, id string, server store.Server) (store.Server, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, ok := m.servers[id]
	if !ok {
		return store.Server{}, mongo.ErrNoDocuments
	}
	v, err := store.ResolveVisibility(server.Visibility, existing.Visibility)
	if err != nil {
		return store.Server{}, err
	}
	server.ID = id
	server.Visibility = v
	m.servers[id] = server
	return server, nil
}

func (m *Memory) DeleteServer(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.servers[id]; !ok {
		return mongo.ErrNoDocuments
	}
	delete(m.servers, id)
	return nil
}

func (m *Memory) CreateMonitor(_ context.Context, serverID string, monitor store.Monitor) (store.Monitor, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.servers[serverID]; !ok {
		return store.Monitor{}, mongo.ErrNoDocuments
	}
	if monitor.ID == "" {
		monitor.ID = fmt.Sprintf("mon_%d", len(m.monitors)+1)
	}
	v, err := store.ResolveVisibility(monitor.Visibility, store.VisibilityPublic)
	if err != nil {
		return store.Monitor{}, err
	}
	monitor.ServerID = serverID
	monitor.Visibility = v
	m.monitors[monitorKey(serverID, monitor.ID)] = monitor
	return monitor, nil
}

func (m *Memory) GetMonitor(_ context.Context, serverID, monitorID string) (store.Monitor, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	mon, ok := m.monitors[monitorKey(serverID, monitorID)]
	if !ok {
		return store.Monitor{}, mongo.ErrNoDocuments
	}
	return mon, nil
}

func (m *Memory) UpdateMonitor(_ context.Context, serverID, monitorID string, monitor store.Monitor) (store.Monitor, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, ok := m.monitors[monitorKey(serverID, monitorID)]
	if !ok {
		return store.Monitor{}, mongo.ErrNoDocuments
	}
	v, err := store.ResolveVisibility(monitor.Visibility, existing.Visibility)
	if err != nil {
		return store.Monitor{}, err
	}
	monitor.ID = monitorID
	monitor.ServerID = serverID
	monitor.Visibility = v
	monitor.Status = existing.Status
	m.monitors[monitorKey(serverID, monitorID)] = monitor
	return monitor, nil
}

func (m *Memory) DeleteMonitor(_ context.Context, serverID, monitorID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.monitors[monitorKey(serverID, monitorID)]; !ok {
		return mongo.ErrNoDocuments
	}
	delete(m.monitors, monitorKey(serverID, monitorID))
	return nil
}

func (m *Memory) ListMonitorGroups(_ context.Context, _ int64, _ string) ([]store.MonitorGroup, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Builds++
	return append([]store.MonitorGroup(nil), m.groups...), "", nil
}

func (m *Memory) CreateMonitorGroup(_ context.Context, group store.MonitorGroup) (store.MonitorGroup, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.groups = append(m.groups, group)
	return group, nil
}

// ListMonitorsByGroup returns monitors in a stable order (by server then
// monitor id) so assertions do not depend on map iteration.
func (m *Memory) ListMonitorsByGroup(_ context.Context, groupID string, _ int64, _ string) ([]store.Monitor, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []store.Monitor
	for _, mon := range m.monitors {
		for _, g := range mon.GroupIDs {
			if g == groupID {
				out = append(out, mon)
				break
			}
		}
	}
	sortMonitors(out)
	return out, "", nil
}

func sortMonitors(ms []store.Monitor) {
	for i := 1; i < len(ms); i++ {
		for j := i; j > 0 && monitorKey(ms[j].ServerID, ms[j].ID) < monitorKey(ms[j-1].ServerID, ms[j-1].ID); j-- {
			ms[j], ms[j-1] = ms[j-1], ms[j]
		}
	}
}

func (m *Memory) GetMonitorUptime(_ context.Context, serverID, monitorID string) (store.MonitorUptime, error) {
	m.mu.Lock()
	m.UptimeReads = append(m.UptimeReads, monitorKey(serverID, monitorID))
	m.mu.Unlock()
	return store.MonitorUptime{Windows: map[string]store.UptimeWindow{}, Heartbeats: []store.Heartbeat{}}, nil
}

// AddUser registers a login with a plaintext password (test only).
func (m *Memory) AddUser(email, password, role string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.users == nil {
		m.users = map[string]memoryUser{}
	}
	m.users[email] = memoryUser{password: password, user: store.User{ID: "user-" + email, Email: email, Role: role}}
}

type memoryUser struct {
	password string
	user     store.User
}

func (m *Memory) Authenticate(_ context.Context, email, password string) (store.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.users[email]
	if !ok || u.password != password {
		return store.User{}, store.ErrInvalidCredentials
	}
	return u.user, nil
}

func (m *Memory) CreateSession(_ context.Context, user store.User) (store.Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessionSeq++
	token := fmt.Sprintf("login-%d", m.sessionSeq)
	s := store.Session{Token: token, UserID: user.ID, Email: user.Email, Role: user.Role, ExpiresAt: time.Now().Add(time.Hour)}
	m.sessions[token] = s
	return s, nil
}

// KubernetesClusters exposes the in-memory cluster-connection store. Memory also
// implements the narrow interface directly, so both store.KubernetesClusterStoreOf
// paths work: a direct type assertion and the accessor the production wrapper uses.
func (m *Memory) KubernetesClusters() store.KubernetesClusterStore { return m }

var _ store.KubernetesClusterStore = (*Memory)(nil)

func (m *Memory) ListKubernetesClusters(_ context.Context, _ int64, _ string) ([]store.KubernetesCluster, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]store.KubernetesCluster, 0, len(m.k8sClusters))
	for _, cluster := range m.k8sClusters {
		out = append(out, cluster)
	}
	// Newest first, then id, so the order is stable without relying on map
	// iteration.
	sortKubernetesClusters(out)
	return out, "", nil
}

func (m *Memory) GetKubernetesCluster(_ context.Context, id string) (store.KubernetesCluster, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cluster, ok := m.k8sClusters[id]
	if !ok {
		return store.KubernetesCluster{}, mongo.ErrNoDocuments
	}
	return cluster, nil
}

func (m *Memory) CreateKubernetesCluster(_ context.Context, cluster store.KubernetesCluster) (store.KubernetesCluster, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cluster.ID = strings.TrimSpace(cluster.ID)
	cluster.Name = strings.TrimSpace(cluster.Name)
	if cluster.ID == "" {
		return store.KubernetesCluster{}, store.ErrKubernetesClusterIDRequired
	}
	if cluster.Name == "" {
		return store.KubernetesCluster{}, store.ErrKubernetesClusterNameRequired
	}
	if _, exists := m.k8sClusters[cluster.ID]; exists {
		return store.KubernetesCluster{}, store.ErrKubernetesClusterIDTaken
	}
	now := time.Now().UTC()
	cluster.CreatedAt = now
	cluster.UpdatedAt = now
	m.k8sClusters[cluster.ID] = cluster
	return cluster, nil
}

func (m *Memory) UpdateKubernetesCluster(_ context.Context, id string, cluster store.KubernetesCluster) (store.KubernetesCluster, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, ok := m.k8sClusters[id]
	if !ok {
		return store.KubernetesCluster{}, mongo.ErrNoDocuments
	}
	cluster.ID = id
	cluster.CreatedAt = existing.CreatedAt
	cluster.UpdatedAt = time.Now().UTC()
	m.k8sClusters[id] = cluster
	return cluster, nil
}

func (m *Memory) DeleteKubernetesCluster(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.k8sClusters[id]; !ok {
		return mongo.ErrNoDocuments
	}
	delete(m.k8sClusters, id)
	return nil
}

func (m *Memory) TouchKubernetesClusterVerifiedAt(_ context.Context, id string, verifiedAt time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cluster, ok := m.k8sClusters[id]
	if !ok {
		return mongo.ErrNoDocuments
	}
	at := verifiedAt.UTC()
	cluster.LastVerifiedAt = &at
	cluster.UpdatedAt = time.Now().UTC()
	m.k8sClusters[id] = cluster
	return nil
}

// sortKubernetesClusters orders clusters newest first, then by id. It is an
// insertion sort because the collection is tiny and the stability keeps test
// assertions readable.
func sortKubernetesClusters(clusters []store.KubernetesCluster) {
	for i := 1; i < len(clusters); i++ {
		for j := i; j > 0; j-- {
			left, right := clusters[j-1], clusters[j]
			if left.CreatedAt.After(right.CreatedAt) ||
				(left.CreatedAt.Equal(right.CreatedAt) && left.ID <= right.ID) {
				break
			}
			clusters[j-1], clusters[j] = clusters[j], clusters[j-1]
		}
	}
}
