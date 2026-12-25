package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	nlssh "github.com/orvice/neo-line/internal/ssh"
	"github.com/orvice/neo-line/internal/ssh/sshtest"
	"github.com/orvice/neo-line/internal/sshjob"
	"github.com/orvice/neo-line/internal/store"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

const jobsToken = "test-token-abcdef"

// jobsStore is the in-memory store.Store stub: it serves Server lookups and
// collects audit logs, like the existing auth/ssh test stubs.
type jobsStore struct {
	store.Store
	servers map[string]store.Server

	mu     sync.Mutex
	audits []store.AuditLog
}

func (s *jobsStore) GetServer(_ context.Context, id string) (store.Server, error) {
	srv, ok := s.servers[id]
	if !ok {
		return store.Server{}, mongo.ErrNoDocuments
	}
	return srv, nil
}

// No stored tokens: only the static MCP_AUTH_TOKEN authorises.
func (s *jobsStore) ValidateMcpToken(context.Context, string) (bool, error) { return false, nil }
func (s *jobsStore) CountMcpTokens(context.Context) (int64, error)          { return 0, nil }

func (s *jobsStore) SaveAuditLog(_ context.Context, e store.AuditLog) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.audits = append(s.audits, e)
	return nil
}

func (s *jobsStore) auditsFor(action string) []store.AuditLog {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.AuditLog
	for _, a := range s.audits {
		if a.Action == action {
			out = append(out, a)
		}
	}
	return out
}

type jobsEnv struct {
	ssh      *sshtest.Server
	st       *jobsStore
	jobStore *sshjob.MemoryStore
	runner   *nlssh.Runner
}

func newJobsEnv(t *testing.T) *jobsEnv {
	t.Helper()
	t.Setenv("MCP_AUTH_TOKEN", jobsToken)
	srv := sshtest.Start(t)
	runner, err := nlssh.New(nlssh.Config{KeyPath: srv.KeyPath, InsecureSkipHostKey: true, User: "tester"})
	if err != nil {
		t.Fatalf("ssh.New: %v", err)
	}
	st := &jobsStore{servers: map[string]store.Server{
		"srv-1":  {ID: "srv-1", Host: "127.0.0.1", SSH: &store.ServerSSH{Enabled: true, Port: uint32(srv.Port)}},
		"srv-2":  {ID: "srv-2", Host: "127.0.0.1", SSH: &store.ServerSSH{Enabled: true, Port: uint32(srv.Port)}},
		"no-ssh": {ID: "no-ssh", Host: "127.0.0.1", SSH: &store.ServerSSH{Enabled: false}},
	}}
	return &jobsEnv{ssh: srv, st: st, jobStore: sshjob.NewMemoryStore(), runner: runner}
}

// replica starts one neo-line instance (HTTP /api/mcp) and returns an MCP
// client connected to it with the bearer token.
func (e *jobsEnv) replica(t *testing.T, instance string, cfg sshjob.Config) *client {
	t.Helper()
	cfg.InstanceID = instance
	if cfg.HeartbeatInterval == 0 {
		cfg.HeartbeatInterval = 50 * time.Millisecond
	}
	mgr := sshjob.NewManager(e.jobStore, e.runner, cfg)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		mgr.Shutdown(ctx)
	})
	gin.SetMode(gin.TestMode)
	r := gin.New()
	Register(r, e.st, e.runner, mgr, nil, nil)
	ts := httptest.NewServer(r)
	t.Cleanup(ts.Close)

	httpClient := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		req = req.Clone(req.Context())
		req.Header.Set("Authorization", "Bearer "+jobsToken)
		return http.DefaultTransport.RoundTrip(req)
	})}
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	session, err := c.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: ts.URL + "/api/mcp", HTTPClient: httpClient, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return &client{session: session}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type client struct{ session *mcp.ClientSession }

// call invokes a tool; on a tool error it returns the error text.
func (c *client) call(t *testing.T, name string, args map[string]any) (map[string]any, string) {
	t.Helper()
	res, err := c.session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool(%s) protocol error: %v", name, err)
	}
	if res.IsError {
		var text strings.Builder
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				text.WriteString(tc.Text)
			}
		}
		return nil, text.String()
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal structured content: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode structured content %s: %v", raw, err)
	}
	return out, ""
}

func (c *client) mustCall(t *testing.T, name string, args map[string]any) map[string]any {
	t.Helper()
	out, errText := c.call(t, name, args)
	if errText != "" {
		t.Fatalf("%s failed: %s", name, errText)
	}
	return out
}

func (c *client) toolNames(t *testing.T) map[string]bool {
	t.Helper()
	names := map[string]bool{}
	for tool, err := range c.session.Tools(t.Context(), nil) {
		if err != nil {
			t.Fatalf("list tools: %v", err)
		}
		names[tool.Name] = true
	}
	return names
}

func str(m map[string]any, k string) string { s, _ := m[k].(string); return s }

func TestAsyncSSHToolsAreRegistered(t *testing.T) {
	e := newJobsEnv(t)
	names := e.replica(t, "a", sshjob.Config{}).toolNames(t)
	for _, want := range []string{"ssh_exec", "ssh_test_connection", "ssh_exec_start", "ssh_job_get", "ssh_job_cancel", "ssh_job_list"} {
		if !names[want] {
			t.Errorf("tool %s is not registered", want)
		}
	}
}

func TestAsyncSSHToolsAbsentWithoutSSHOrManager(t *testing.T) {
	for name, srv := range map[string]*mcp.Server{
		"ssh disabled":     NewServer(nil, nil, nil, nil, nil),
		"no job manager":   NewServer(nil, &nlssh.Runner{}, nil, nil, nil),
		"ssh disabled+mgr": NewServer(nil, nil, sshjob.NewManager(sshjob.NewMemoryStore(), &nlssh.Runner{}, sshjob.Config{}), nil, nil),
	} {
		t1, t2 := mcp.NewInMemoryTransports()
		if _, err := srv.Connect(t.Context(), t1, nil); err != nil {
			t.Fatal(err)
		}
		session, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "0"}, nil).Connect(t.Context(), t2, nil)
		if err != nil {
			t.Fatal(err)
		}
		for tool, err := range session.Tools(t.Context(), nil) {
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(tool.Name, "ssh_job") || tool.Name == "ssh_exec_start" {
				t.Errorf("%s: tool %s must not be registered", name, tool.Name)
			}
			if name != "no job manager" && strings.HasPrefix(tool.Name, "ssh") {
				t.Errorf("%s: tool %s must not be registered when ssh is disabled", name, tool.Name)
			}
		}
		_ = session.Close()
	}
}

func TestExistingSSHExecStillWorks(t *testing.T) {
	e := newJobsEnv(t)
	c := e.replica(t, "a", sshjob.Config{})
	out := c.mustCall(t, "ssh_exec", map[string]any{"server_id": "srv-1", "command": "out legacy; err e; exit 5"})
	if str(out, "stdout") != "legacy\n" || str(out, "stderr") != "e\n" || out["exit_code"] != float64(5) {
		t.Fatalf("ssh_exec = %v", out)
	}
	out = c.mustCall(t, "ssh_test_connection", map[string]any{"id": "srv-1"})
	if _, ok := out["ok"]; !ok {
		t.Fatalf("ssh_test_connection = %v", out)
	}
}

func TestExecStartWithWaitReturnsFinishedResult(t *testing.T) {
	e := newJobsEnv(t)
	c := e.replica(t, "a", sshjob.Config{})
	out := c.mustCall(t, "ssh_exec_start", map[string]any{"server_id": "srv-1", "command": "out hello; err warn", "wait_seconds": 5})
	if str(out, "status") != "succeeded" || out["exit_code"] != float64(0) {
		t.Fatalf("result = %v", out)
	}
	if str(out, "stdout") != "hello\n" || str(out, "stderr") != "warn\n" || str(out, "job_id") == "" || str(out, "host") != "127.0.0.1" {
		t.Fatalf("result = %v", out)
	}
	if str(out, "next_cursor") == "" || out["has_more"] != false || out["truncated"] != false || str(out, "finished_at") == "" || str(out, "started_at") == "" {
		t.Fatalf("result = %v", out)
	}
}

func TestSlowJobLifecycleOverMCP(t *testing.T) {
	e := newJobsEnv(t)
	c := e.replica(t, "a", sshjob.Config{})
	start := c.mustCall(t, "ssh_exec_start", map[string]any{"server_id": "srv-1", "command": "out one; sleep 300ms; out two; err three; exit 2"})
	id := str(start, "job_id")
	if str(start, "status") != "running" {
		t.Fatalf("start = %v, want running", start)
	}
	if _, present := start["exit_code"]; present {
		t.Fatalf("running job must not report an exit_code: %v", start)
	}

	var stdout, stderr strings.Builder
	stdout.WriteString(str(start, "stdout"))
	cursor := str(start, "next_cursor")
	var last map[string]any
	deadline := time.Now().Add(10 * time.Second)
	for {
		last = c.mustCall(t, "ssh_job_get", map[string]any{"job_id": id, "cursor": cursor, "wait_seconds": 5})
		stdout.WriteString(str(last, "stdout"))
		stderr.WriteString(str(last, "stderr"))
		cursor = str(last, "next_cursor")
		if str(last, "status") != "running" && last["has_more"] == false {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("job did not finish")
		}
	}
	if stdout.String() != "one\ntwo\n" || stderr.String() != "three\n" {
		t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if str(last, "status") != "failed" || last["exit_code"] != float64(2) || str(last, "error") == "" {
		t.Fatalf("final = %v", last)
	}
	if str(last, "command") == "" || str(last, "heartbeat_at") == "" {
		t.Fatalf("ssh_job_get should include command and heartbeat_at: %v", last)
	}
}

func TestCancelAndListOverMCP(t *testing.T) {
	e := newJobsEnv(t)
	c := e.replica(t, "a", sshjob.Config{})
	slow := c.mustCall(t, "ssh_exec_start", map[string]any{"server_id": "srv-1", "command": "out up; sleep 30s"})
	other := c.mustCall(t, "ssh_exec_start", map[string]any{"server_id": "srv-2", "command": "out quick", "wait_seconds": 5})
	waitUntil(t, func() bool { return len(e.ssh.Started()) == 2 })

	listed := c.mustCall(t, "ssh_job_list", map[string]any{})
	jobs, _ := listed["jobs"].([]any)
	if len(jobs) != 2 {
		t.Fatalf("list = %v", listed)
	}
	newest, _ := jobs[0].(map[string]any)
	if str(newest, "job_id") != str(other, "job_id") {
		t.Fatalf("list not newest first: %v", jobs)
	}
	if _, hasOutput := newest["stdout"]; hasOutput {
		t.Fatalf("list entries must not carry output bodies: %v", newest)
	}
	running := c.mustCall(t, "ssh_job_list", map[string]any{"status": "running"})
	if rj, _ := running["jobs"].([]any); len(rj) != 1 {
		t.Fatalf("running filter = %v", running)
	}
	byServer := c.mustCall(t, "ssh_job_list", map[string]any{"server_id": "srv-2", "limit": 5})
	if bj, _ := byServer["jobs"].([]any); len(bj) != 1 {
		t.Fatalf("server filter = %v", byServer)
	}

	res := c.mustCall(t, "ssh_job_cancel", map[string]any{"job_id": str(slow, "job_id")})
	if str(res, "status") != "canceled" || res["canceled"] != true {
		t.Fatalf("cancel = %v", res)
	}
	again := c.mustCall(t, "ssh_job_cancel", map[string]any{"job_id": str(slow, "job_id")})
	if str(again, "status") != "canceled" || again["canceled"] != false {
		t.Fatalf("second cancel = %v", again)
	}
	done := c.mustCall(t, "ssh_job_cancel", map[string]any{"job_id": str(other, "job_id")})
	if str(done, "status") != "succeeded" || done["canceled"] != false {
		t.Fatalf("cancel of finished job = %v", done)
	}
}

func TestJobTimeoutOverMCP(t *testing.T) {
	e := newJobsEnv(t)
	c := e.replica(t, "a", sshjob.Config{})
	start := c.mustCall(t, "ssh_exec_start", map[string]any{"server_id": "srv-1", "command": "sleep 30s", "timeout_seconds": 1})
	var got map[string]any
	waitUntil(t, func() bool {
		got = c.mustCall(t, "ssh_job_get", map[string]any{"job_id": str(start, "job_id")})
		return str(got, "status") != "running"
	})
	if str(got, "status") != "timed_out" || str(got, "error") == "" {
		t.Fatalf("got = %v", got)
	}
}

func TestTruncationFlagOverMCP(t *testing.T) {
	e := newJobsEnv(t)
	c := e.replica(t, "a", sshjob.Config{MaxOutputBytes: 20000})
	out := c.mustCall(t, "ssh_exec_start", map[string]any{"server_id": "srv-1", "command": "big 100000", "wait_seconds": 10})
	if str(out, "status") != "succeeded" || out["truncated"] != true {
		t.Fatalf("out status=%v truncated=%v", out["status"], out["truncated"])
	}
}

func TestOutputIsPagedByMaxBytes(t *testing.T) {
	e := newJobsEnv(t)
	c := e.replica(t, "a", sshjob.Config{ChunkBytes: 1024})
	start := c.mustCall(t, "ssh_exec_start", map[string]any{"server_id": "srv-1", "command": "big 6000", "wait_seconds": 10})
	page := c.mustCall(t, "ssh_job_get", map[string]any{"job_id": str(start, "job_id"), "max_bytes": 2048})
	if page["has_more"] != true || len(str(page, "stdout")) != 2048 {
		t.Fatalf("page: has_more=%v len=%d", page["has_more"], len(str(page, "stdout")))
	}
	next := c.mustCall(t, "ssh_job_get", map[string]any{"job_id": str(start, "job_id"), "cursor": str(page, "next_cursor"), "max_bytes": 262144})
	if next["has_more"] != false || len(str(page, "stdout"))+len(str(next, "stdout")) != 6000 {
		t.Fatalf("second page: has_more=%v len=%d", next["has_more"], len(str(next, "stdout")))
	}
}

func TestPerServerLimitOverMCP(t *testing.T) {
	e := newJobsEnv(t)
	c := e.replica(t, "a", sshjob.Config{MaxActivePerServer: 1})
	c.mustCall(t, "ssh_exec_start", map[string]any{"server_id": "srv-1", "command": "sleep 30s"})
	_, errText := c.call(t, "ssh_exec_start", map[string]any{"server_id": "srv-1", "command": "true"})
	if !strings.Contains(errText, "too many running ssh jobs") {
		t.Fatalf("error = %q", errText)
	}
	c.mustCall(t, "ssh_exec_start", map[string]any{"server_id": "srv-2", "command": "true", "wait_seconds": 5})
}

func TestToolErrors(t *testing.T) {
	e := newJobsEnv(t)
	c := e.replica(t, "a", sshjob.Config{})
	cases := []struct {
		name string
		tool string
		args map[string]any
		want string
	}{
		{"server without ssh", "ssh_exec_start", map[string]any{"server_id": "no-ssh", "command": "true"}, `ssh is not enabled for server "no-ssh"`},
		{"unknown server", "ssh_exec_start", map[string]any{"server_id": "ghost", "command": "true"}, "not found"},
		{"blank command", "ssh_exec_start", map[string]any{"server_id": "srv-1", "command": "   "}, "command is required"},
		{"timeout too large", "ssh_exec_start", map[string]any{"server_id": "srv-1", "command": "true", "timeout_seconds": 3601}, "timeout_seconds"},
		{"wait too large", "ssh_exec_start", map[string]any{"server_id": "srv-1", "command": "true", "wait_seconds": 26}, "wait_seconds"},
		{"get unknown job", "ssh_job_get", map[string]any{"job_id": "nope"}, "not found"},
		{"cancel unknown job", "ssh_job_cancel", map[string]any{"job_id": "nope"}, "not found"},
		{"bad cursor", "ssh_job_get", map[string]any{"job_id": "nope", "cursor": "garbage"}, "cursor"},
		{"max_bytes too large", "ssh_job_get", map[string]any{"job_id": "nope", "max_bytes": 999999}, "max_bytes"},
		{"bad status filter", "ssh_job_list", map[string]any{"status": "weird"}, "status"},
		{"limit too large", "ssh_job_list", map[string]any{"limit": 500}, "limit"},
	}
	for _, tc := range cases {
		_, errText := c.call(t, tc.tool, tc.args)
		if errText == "" || !strings.Contains(errText, tc.want) {
			t.Errorf("%s: error = %q, want it to contain %q", tc.name, errText, tc.want)
		}
	}
	if len(e.ssh.Started()) != 0 {
		t.Fatalf("rejected calls reached the SSH server: %v", e.ssh.Started())
	}
}

func TestStoreOutageSurfacesClearError(t *testing.T) {
	e := newJobsEnv(t)
	c := e.replica(t, "a", sshjob.Config{})
	e.jobStore.SetFailure(context.DeadlineExceeded)
	_, errText := c.call(t, "ssh_exec_start", map[string]any{"server_id": "srv-1", "command": "true"})
	if !strings.Contains(errText, "ssh job store unavailable") {
		t.Fatalf("error = %q", errText)
	}
	_, errText = c.call(t, "ssh_job_get", map[string]any{"job_id": "x"})
	if !strings.Contains(errText, "ssh job store unavailable") {
		t.Fatalf("error = %q", errText)
	}
}

func TestJobsSurviveAcrossReplicas(t *testing.T) {
	e := newJobsEnv(t)
	a := e.replica(t, "a", sshjob.Config{})
	b := e.replica(t, "b", sshjob.Config{})

	start := a.mustCall(t, "ssh_exec_start", map[string]any{"server_id": "srv-1", "command": "out from-a; sleep 30s"})
	id := str(start, "job_id")
	got := b.mustCall(t, "ssh_job_get", map[string]any{"job_id": id, "wait_seconds": 5})
	if str(got, "stdout") != "from-a\n" || str(got, "status") != "running" {
		t.Fatalf("replica b sees %v", got)
	}
	res := b.mustCall(t, "ssh_job_cancel", map[string]any{"job_id": id})
	if str(res, "status") != "canceled" || res["canceled"] != true {
		t.Fatalf("cross-replica cancel = %v", res)
	}
	waitUntil(t, func() bool { return len(e.ssh.Aborted()) == 1 })
	final := a.mustCall(t, "ssh_job_get", map[string]any{"job_id": id})
	if str(final, "status") != "canceled" {
		t.Fatalf("replica a sees %v", final)
	}
}

func TestAuditCoversAsyncSSHTools(t *testing.T) {
	e := newJobsEnv(t)
	c := e.replica(t, "a", sshjob.Config{})
	start := c.mustCall(t, "ssh_exec_start", map[string]any{"server_id": "srv-1", "command": "out audited; sleep 100ms", "wait_seconds": 5})
	id := str(start, "job_id")
	c.mustCall(t, "ssh_job_get", map[string]any{"job_id": id})
	c.mustCall(t, "ssh_job_cancel", map[string]any{"job_id": id})
	c.mustCall(t, "ssh_job_list", map[string]any{"server_id": "srv-1"})
	long := "out " + strings.Repeat("z", 800)
	c.call(t, "ssh_exec_start", map[string]any{"server_id": "no-ssh", "command": long})

	check := func(action, resourceID string) store.AuditLog {
		t.Helper()
		logs := e.st.auditsFor(action)
		if len(logs) == 0 {
			t.Fatalf("no audit log for %s", action)
		}
		l := logs[0]
		if l.Source != "mcp" || l.ResourceType != "ssh" || l.ResourceID != resourceID {
			t.Fatalf("%s audit = %+v, want resource_type ssh and resource_id %q", action, l, resourceID)
		}
		if l.TokenPrefix == "" || l.Metadata["token_source"] != "env" || !l.Success {
			t.Fatalf("%s audit = %+v, want token prefix/source recorded", action, l)
		}
		return l
	}
	startLog := check("ssh_exec_start", "srv-1")
	if startLog.Metadata["command"] != "out audited; sleep 100ms" {
		t.Fatalf("command metadata = %q", startLog.Metadata["command"])
	}
	check("ssh_job_get", id)
	check("ssh_job_cancel", id)
	check("ssh_job_list", "srv-1")

	failed := e.st.auditsFor("ssh_exec_start")[1]
	if failed.Success || failed.Error == "" {
		t.Fatalf("failed call audit = %+v", failed)
	}
	if cmd := failed.Metadata["command"]; len(cmd) > 510 || !strings.HasSuffix(cmd, "…") {
		t.Fatalf("command not truncated in audit: %d bytes", len(cmd))
	}
}

func TestAsyncSSHToolsRequireToken(t *testing.T) {
	e := newJobsEnv(t)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	mgr := sshjob.NewManager(e.jobStore, e.runner, sshjob.Config{})
	t.Cleanup(func() { mgr.Shutdown(context.Background()) })
	Register(r, e.st, e.runner, mgr, nil, nil)

	body := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ssh_exec_start","arguments":{"server_id":"srv-1","command":"true"}}}`
	for name, header := range map[string]string{"missing": "", "wrong": "Bearer nope"} {
		req := mcpRequest(body)
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s token: status = %d, want 401", name, w.Code)
		}
	}
	if len(e.ssh.Started()) != 0 {
		t.Fatal("an unauthenticated request reached the SSH server")
	}
}

func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for condition")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
