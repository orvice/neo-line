package store

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orvice/neo-line/internal/iprotation/policy"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// newPolicyTestStore connects to the MongoDB named by NEOLINE_TEST_MONGO_URI and
// uses a throwaway database, exactly like the other IP Rotation integration
// tests. The tests skip when it is unset, so `go test ./...` needs no database.
func newPolicyTestStore(t *testing.T) *MongoStore {
	t.Helper()
	uri := os.Getenv("NEOLINE_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("NEOLINE_TEST_MONGO_URI not set")
	}
	ctx := context.Background()
	client, err := mongo.Connect(options.Client().ApplyURI(uri).SetServerSelectionTimeout(5 * time.Second))
	if err != nil {
		t.Fatal(err)
	}
	db := client.Database("neoline_iprpolicy_test_" + strings.ReplaceAll(uuid.NewString(), "-", ""))
	t.Cleanup(func() {
		_ = db.Drop(context.Background())
		_ = client.Disconnect(context.Background())
	})
	s := &MongoStore{client: client, database: db}
	if err := s.EnsureIPRotationIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureIPRotationPolicyIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	// Index creation must be idempotent: startup runs it on every boot.
	if err := s.EnsureIPRotationPolicyIndexes(ctx); err != nil {
		t.Fatalf("second EnsureIPRotationPolicyIndexes: %v", err)
	}
	return s
}

// seedPolicyServer creates a Server with a complete, enabled rotation config so
// policy tests exercise the real config-revision binding rather than a stub.
func seedPolicyServer(t *testing.T, s *MongoStore, id string) IPRotationConfig {
	t.Helper()
	seedServer(t, s, id)
	cfg, err := s.UpsertIPRotationConfig(context.Background(), IPRotationConfig{
		ServerID: id, Enabled: true,
		EndpointURL:   "https://" + id + ".sim.test/rotate",
		CredentialRef: id + "-token",
	})
	if err != nil {
		t.Fatalf("seed config for %s: %v", id, err)
	}
	return cfg
}

// Every collection's indexes must be created, idempotently, and the three
// uniqueness constraints that carry the safety story must actually exist.
func TestPolicyIndexesIntegration(t *testing.T) {
	s := newPolicyTestStore(t)
	ctx := context.Background()
	for coll, want := range map[string][]string{
		policyCollectionPolicies:  {policyIdxPoliciesServer},
		policyCollectionAutoAuth:  {policyIdxAutoAuthServer},
		policyCollectionApprovals: {policyIdxApprovalID, policyIdxApprovalServerEpisode, policyIdxApprovalServerStatus, policyIdxApprovalPendingExpiry},
		policyCollectionEpisodes:  {policyIdxEpisodeServerEpisode, policyIdxEpisodeServer},
		policyCollectionDecisions: {policyIdxDecisionID, policyIdxDecisionServer, policyIdxDecisionEpisode},
	} {
		cur, err := s.database.Collection(coll).Indexes().List(ctx)
		if err != nil {
			t.Fatalf("%s list indexes: %v", coll, err)
		}
		var docs []struct {
			Name   string `bson:"name"`
			Unique bool   `bson:"unique"`
		}
		if err := cur.All(ctx, &docs); err != nil {
			t.Fatalf("%s decode indexes: %v", coll, err)
		}
		got := map[string]bool{}
		for _, d := range docs {
			got[d.Name] = d.Unique
		}
		for _, name := range want {
			unique, ok := got[name]
			if !ok {
				t.Errorf("%s: index %s missing (have %v)", coll, name, keysOf(got))
				continue
			}
			shouldBeUnique := strings.HasPrefix(name, "uniq_")
			if unique != shouldBeUnique {
				t.Errorf("%s: index %s unique = %t, want %t", coll, name, unique, shouldBeUnique)
			}
		}
	}
}

func keysOf(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestPolicyCRUDIntegration(t *testing.T) {
	s := newPolicyTestStore(t)
	ctx := context.Background()
	seedPolicyServer(t, s, "tw1")
	seedPolicyServer(t, s, "vn1")

	// A missing policy is not an error the caller has to guess about.
	if _, err := s.GetIPRotationPolicy(ctx, "tw1"); !errors.Is(err, ErrIPRotationPolicyNotFound) {
		t.Fatalf("expected not found, got %v", err)
	}
	// The engine state for a Server with no policy must be DISABLED, with the
	// global pause off and no auto-authorization.
	st, err := s.GetIPRotationPolicyEngineState(ctx, "tw1", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if st.HasPolicy || st.Policy.Mode != policy.ModeDisabled {
		t.Errorf("state without a policy: %+v", st)
	}
	if st.GlobalPaused() {
		t.Error("global pause must default to off")
	}
	if st.AutoAuthState() != policy.AutoAuthMissing {
		t.Errorf("auto auth state = %q, want missing", st.AutoAuthState())
	}
	if code, blocked := st.BlockedReason(); !blocked || code != policy.ReasonPolicyMissing {
		t.Errorf("blocked = %q,%t; want policy_missing", code, blocked)
	}

	// An unknown Server is refused, like every other per-Server write.
	if _, err := s.UpsertIPRotationPolicy(ctx, policy.Policy{ServerID: "ghost", Mode: policy.ModeNotifyOnly}, 0); !errors.Is(err, ErrInvalidServerIDs) {
		t.Fatalf("unknown server: %v", err)
	}
	group, err := s.CreateNotifyGroup(ctx, NotifyGroup{Name: "policy-crud"})
	if err != nil {
		t.Fatal(err)
	}

	p, err := s.UpsertIPRotationPolicy(ctx, policy.Policy{
		ServerID: "tw1", Mode: policy.ModeNotifyOnly,
		Match:          policy.MatchRules{AlertNames: []string{"HighCPU"}},
		NotifyGroupIDs: []string{group.ID},
	}, 0)
	if err != nil || p.Revision != 1 {
		t.Fatalf("create: %+v %v", p, err)
	}
	// A create that races an existing document loses with a conflict, never a
	// silent overwrite.
	if _, err := s.UpsertIPRotationPolicy(ctx, policy.Policy{ServerID: "tw1", Mode: policy.ModeAutomatic}, 0); !errors.Is(err, ErrIPRotationPolicyConflict) {
		t.Fatalf("duplicate create: %v", err)
	}
	// A replace must name the revision it read.
	if _, err := s.UpsertIPRotationPolicy(ctx, policy.Policy{ServerID: "tw1", Mode: policy.ModeAutomatic}, 99); !errors.Is(err, ErrIPRotationPolicyConflict) {
		t.Fatalf("stale revision: %v", err)
	}
	// Every successful write bumps the revision and keeps created_at.
	updated, err := s.UpsertIPRotationPolicy(ctx, policy.Policy{
		ServerID: "tw1", Mode: policy.ModeAutomatic,
		Match:          policy.MatchRules{AlertNames: []string{"HighCPU"}},
		NotifyGroupIDs: []string{group.ID},
	}, p.Revision)
	if err != nil || updated.Revision != 2 {
		t.Fatalf("update: %+v %v", updated, err)
	}
	if !updated.CreatedAt.Equal(p.CreatedAt.Truncate(time.Millisecond)) && !updated.CreatedAt.Equal(p.CreatedAt) {
		t.Errorf("created_at changed: %v -> %v", p.CreatedAt, updated.CreatedAt)
	}

	// NotifyGroup references are validated, so a typo cannot silently disable
	// every notification for the policy.
	if _, err := s.UpsertIPRotationPolicy(ctx, policy.Policy{
		ServerID: "vn1", Mode: policy.ModeNotifyOnly, NotifyGroupIDs: []string{"ntf_missing"},
	}, 0); !errors.Is(err, ErrInvalidNotifyGroupIDs) {
		t.Fatalf("unknown notify group: %v", err)
	}

	// Servers are independent.
	if _, err := s.UpsertIPRotationPolicy(ctx, policy.Policy{
		ServerID: "vn1", Mode: policy.ModeRequireApproval,
		Match: policy.MatchRules{AlertNames: []string{"HighCPU"}},
	}, 0); err != nil {
		t.Fatal(err)
	}
	list, next, err := s.ListIPRotationPolicies(ctx, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	if next != "" || len(list) != 2 {
		t.Errorf("list = %d items, next %q", len(list), next)
	}
	if got, _ := s.GetIPRotationPolicy(ctx, "tw1"); got.Mode != policy.ModeAutomatic || got.Revision != 2 {
		t.Errorf("tw1 clobbered: %+v", got)
	}

	// Delete removes the policy; a second delete reports not found.
	if err := s.DeleteIPRotationPolicy(ctx, "vn1"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteIPRotationPolicy(ctx, "vn1"); !errors.Is(err, ErrIPRotationPolicyNotFound) {
		t.Errorf("second delete: %v", err)
	}
	// Deleting a policy is equivalent to disabling it.
	st, err = s.GetIPRotationPolicyEngineState(ctx, "vn1", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if st.HasPolicy || st.AllowAction() {
		t.Errorf("a deleted policy must not act: %+v", st)
	}
}

// policy_revision is a compare-and-set: under contention exactly one writer per
// revision wins and the rest see a conflict, so two operators editing the same
// policy can never silently overwrite each other.
func TestPolicyRevisionCASIntegration(t *testing.T) {
	s := newPolicyTestStore(t)
	ctx := context.Background()
	seedPolicyServer(t, s, "tw1")

	p, err := s.UpsertIPRotationPolicy(ctx, policy.Policy{
		ServerID: "tw1", Mode: policy.ModeNotifyOnly,
		Match: policy.MatchRules{AlertNames: []string{"HighCPU"}},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}

	const writers = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	var wins, conflicts int
	var finalErr error
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// Every writer read the same revision, so at most one can succeed.
			_, err := s.UpsertIPRotationPolicy(ctx, policy.Policy{
				ServerID: "tw1", Mode: policy.ModeNotifyOnly,
				Match: policy.MatchRules{AlertNames: []string{"HighCPU", "writer"}},
			}, p.Revision)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				wins++
			case errors.Is(err, ErrIPRotationPolicyConflict):
				conflicts++
			default:
				finalErr = err
			}
		}(i)
	}
	wg.Wait()
	if finalErr != nil {
		t.Fatalf("unexpected error: %v", finalErr)
	}
	if wins != 1 {
		t.Errorf("wins = %d, want exactly 1", wins)
	}
	if conflicts != writers-1 {
		t.Errorf("conflicts = %d, want %d", conflicts, writers-1)
	}
	got, err := s.GetIPRotationPolicy(ctx, "tw1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Revision != p.Revision+1 {
		t.Errorf("revision = %d, want %d", got.Revision, p.Revision+1)
	}
}

// ClaimEpisode is the database-level proof of at-most-once per alert lifecycle:
// eight goroutines race the same (server_id, episode_id) and exactly one wins.
func TestClaimEpisodeConcurrencyIntegration(t *testing.T) {
	s := newPolicyTestStore(t)
	ctx := context.Background()
	seedPolicyServer(t, s, "tw1")

	const racers = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	var mu sync.Mutex
	var wins []policy.EpisodeClaim
	var claimedErrs, otherErrs int
	var firstErr error
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			c, err := s.ClaimIPRotationPolicyEpisode(ctx, policy.EpisodeClaim{
				ServerID: "tw1", EpisodeID: "gaep_shared_episode", EventID: "gaev_event",
				Outcome: policy.OutcomeApprovalPending, PolicyRevision: 1,
			})
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				wins = append(wins, c)
			case errors.Is(err, ErrIPRotationEpisodeClaimed):
				claimedErrs++
			default:
				otherErrs++
				firstErr = err
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if otherErrs > 0 {
		t.Fatalf("unexpected errors (%d): %v", otherErrs, firstErr)
	}
	if len(wins) != 1 {
		t.Fatalf("wins = %d, want exactly 1", len(wins))
	}
	if claimedErrs != racers-1 {
		t.Errorf("claimed errors = %d, want %d", claimedErrs, racers-1)
	}
	if wins[0].ID == "" {
		t.Error("the winner must have an id")
	}
	// The stored claim is readable and identifies the winning transition.
	stored, err := s.GetIPRotationPolicyEpisode(ctx, "tw1", "gaep_shared_episode")
	if err != nil {
		t.Fatal(err)
	}
	if stored.ID != wins[0].ID || stored.EventID != "gaev_event" {
		t.Errorf("stored claim = %+v, want id %s", stored, wins[0].ID)
	}
	// A different episode on the same Server is a different lifecycle and must
	// still be claimable.
	if _, err := s.ClaimIPRotationPolicyEpisode(ctx, policy.EpisodeClaim{
		ServerID: "tw1", EpisodeID: "gaep_other_episode", EventID: "gaev_event2",
		Outcome: policy.OutcomeBlocked, PolicyRevision: 1,
	}); err != nil {
		t.Errorf("second episode: %v", err)
	}
	// The same episode on a different Server is independent, because the
	// deduplication key is (server_id, episode_id).
	seedPolicyServer(t, s, "vn1")
	if _, err := s.ClaimIPRotationPolicyEpisode(ctx, policy.EpisodeClaim{
		ServerID: "vn1", EpisodeID: "gaep_shared_episode", EventID: "gaev_event",
		Outcome: policy.OutcomeBlocked, PolicyRevision: 1,
	}); err != nil {
		t.Errorf("same episode on another server: %v", err)
	}
}

// Consuming an approval is a compare-and-set: eight goroutines race the same
// pending approval and exactly one wins. An expired or already decided approval
// is refused, so one approval can never produce two executions.
func TestConsumeApprovalConcurrencyIntegration(t *testing.T) {
	s := newPolicyTestStore(t)
	ctx := context.Background()
	cfg := seedPolicyServer(t, s, "tw1")

	mkApproval := func(id, episode string, ttl time.Duration) policy.Approval {
		a, err := s.CreateIPRotationApproval(ctx, policy.Approval{
			ID: id, ServerID: "tw1", EpisodeID: episode, EventID: "gaev_" + id,
			PolicyRevision: 1, ConfigRevision: cfg.Revision,
			ExpectedCurrentIP: "203.0.113.9", AlertSummary: "HighCPU",
			ExpiresAt: time.Now().UTC().Add(ttl),
		})
		if err != nil {
			t.Fatalf("create approval %s: %v", id, err)
		}
		return a
	}

	a := mkApproval("iprap_race", "gaep_race", 10*time.Minute)
	if _, err := s.DecideIPRotationApproval(ctx, a.ID, "admin@example.test", "ok", policy.ApprovalApproved); err != nil {
		t.Fatalf("approve: %v", err)
	}

	const racers = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	var mu sync.Mutex
	var wins int
	var conflicts int
	var firstErr error
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, err := s.ClaimIPRotationApprovalExecution(ctx, a.ID, "iprop_"+strings.Repeat("x", 6))
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				wins++
			case errors.Is(err, ErrIPRotationApprovalConflict):
				conflicts++
			default:
				firstErr = err
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if firstErr != nil {
		t.Fatalf("unexpected error: %v", firstErr)
	}
	if wins != 1 {
		t.Errorf("wins = %d, want exactly 1", wins)
	}
	if conflicts != racers-1 {
		t.Errorf("conflicts = %d, want %d", conflicts, racers-1)
	}
	stored, err := s.GetIPRotationApproval(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != policy.ApprovalApproved || stored.OperationID == "" {
		t.Errorf("stored approval = %+v", stored)
	}

	// A decided approval can never be decided again, in either direction. The
	// domain state machine refuses it before the compare-and-set is attempted.
	if _, err := s.DecideIPRotationApproval(ctx, a.ID, "other@example.test", "", policy.ApprovalRejected); err == nil {
		t.Error("re-deciding an approval must fail")
	}

	// An expired request is refused and settled to expired rather than executed.
	expired := mkApproval("iprap_expired", "gaep_expired", 50*time.Millisecond)
	time.Sleep(80 * time.Millisecond)
	if _, err := s.DecideIPRotationApproval(ctx, expired.ID, "admin@example.test", "", policy.ApprovalApproved); err == nil {
		t.Error("approving an expired request must fail")
	}
	settled, err := s.GetIPRotationApproval(ctx, expired.ID)
	if err != nil {
		t.Fatal(err)
	}
	if settled.Status != policy.ApprovalExpired {
		t.Errorf("expired approval status = %q, want expired", settled.Status)
	}
	if settled.Decidable(time.Now().UTC()) {
		t.Error("an expired approval must not be decidable")
	}

	// One alert lifecycle may produce exactly one approval request.
	if _, err := s.CreateIPRotationApproval(ctx, policy.Approval{
		ID: "iprap_dup", ServerID: "tw1", EpisodeID: "gaep_race", EventID: "gaev_dup",
		PolicyRevision: 1, ConfigRevision: cfg.Revision, ExpectedCurrentIP: "203.0.113.9",
		ExpiresAt: time.Now().UTC().Add(time.Minute),
	}); !errors.Is(err, ErrIPRotationEpisodeClaimed) {
		t.Errorf("duplicate approval for one episode: %v", err)
	}
}

// Revoking an auto-authorization must fail closed immediately and must not touch
// the policy's mode or match rules: that orthogonality is what lets an operator
// stop automation without losing the configured alert matching.
func TestAutoAuthorizationIntegration(t *testing.T) {
	s := newPolicyTestStore(t)
	ctx := context.Background()
	cfg := seedPolicyServer(t, s, "tw1")

	if _, err := s.GetIPRotationAutoAuthorization(ctx, "tw1"); !errors.Is(err, ErrIPRotationAutoAuthNotFound) {
		t.Fatalf("expected not found, got %v", err)
	}
	// Automatic without a grant is blocked before anything else is checked.
	p, err := s.UpsertIPRotationPolicy(ctx, policy.Policy{
		ServerID: "tw1", Mode: policy.ModeAutomatic,
		Match: policy.MatchRules{AlertNames: []string{"HighCPU"}},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	st, err := s.GetIPRotationPolicyEngineState(ctx, "tw1", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if code, blocked := st.BlockedReason(); !blocked || code != policy.ReasonAutoAuthMissing {
		t.Fatalf("blocked = %q,%t; want auto_auth_missing", code, blocked)
	}

	grant, err := s.GrantIPRotationAutoAuthorization(ctx, "tw1", "admin@example.test", nil, "CAB-1234")
	if err != nil {
		t.Fatal(err)
	}
	if grant.BoundConfigRevision != cfg.Revision {
		t.Errorf("bound_config_revision = %d, want %d", grant.BoundConfigRevision, cfg.Revision)
	}
	st, err = s.GetIPRotationPolicyEngineState(ctx, "tw1", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if code, blocked := st.BlockedReason(); blocked {
		t.Fatalf("a live grant must allow the mode to act, got %q", code)
	}

	// A config change bumps the revision and invalidates the grant immediately,
	// without rewriting the grant document.
	if _, err := s.UpsertIPRotationConfig(ctx, IPRotationConfig{
		ServerID: "tw1", Enabled: true, CredentialRef: "tw1-token-rotated",
	}); err != nil {
		t.Fatal(err)
	}
	st, err = s.GetIPRotationPolicyEngineState(ctx, "tw1", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if code, blocked := st.BlockedReason(); !blocked || code != policy.ReasonAutoAuthRevisionMismatch {
		t.Fatalf("after a config change blocked = %q,%t; want auto_auth_revision_mismatch", code, blocked)
	}

	// Re-granting binds the live revision again.
	if _, err := s.GrantIPRotationAutoAuthorization(ctx, "tw1", "admin@example.test", nil, "CAB-1234"); err != nil {
		t.Fatal(err)
	}
	st, err = s.GetIPRotationPolicyEngineState(ctx, "tw1", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if code, blocked := st.BlockedReason(); blocked {
		t.Fatalf("re-grant must restore action, got %q", code)
	}

	// Revoking fails closed and leaves mode and match rules intact.
	revoked, err := s.RevokeIPRotationAutoAuthorization(ctx, "tw1", "second@example.test", "incident")
	if err != nil {
		t.Fatal(err)
	}
	if revoked.RevokedAt == nil || revoked.RevokedBy != "second@example.test" {
		t.Errorf("revocation not recorded: %+v", revoked)
	}
	after, err := s.GetIPRotationPolicy(ctx, "tw1")
	if err != nil {
		t.Fatal(err)
	}
	if after.Mode != policy.ModeAutomatic || len(after.Match.AlertNames) != 1 {
		t.Errorf("revoking the grant must not touch the policy: %+v", after)
	}
	if after.Revision != p.Revision {
		t.Errorf("revoking the grant must not bump the policy revision: %d -> %d", p.Revision, after.Revision)
	}
	st, err = s.GetIPRotationPolicyEngineState(ctx, "tw1", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if code, blocked := st.BlockedReason(); !blocked || code != policy.ReasonAutoAuthRevoked {
		t.Fatalf("after revoke blocked = %q,%t; want auto_auth_revoked", code, blocked)
	}
	// Revoking twice is idempotent and keeps the original revoker.
	again, err := s.RevokeIPRotationAutoAuthorization(ctx, "tw1", "third@example.test", "")
	if err != nil {
		t.Fatal(err)
	}
	if again.RevokedBy != "second@example.test" || again.Revision != revoked.Revision {
		t.Errorf("second revoke rewrote history: %+v", again)
	}
	// An expired grant is reported as expired.
	expires := time.Now().UTC().Add(40 * time.Millisecond)
	if _, err := s.GrantIPRotationAutoAuthorization(ctx, "tw1", "admin@example.test", &expires, ""); err != nil {
		t.Fatal(err)
	}
	time.Sleep(70 * time.Millisecond)
	st, err = s.GetIPRotationPolicyEngineState(ctx, "tw1", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if code, blocked := st.BlockedReason(); !blocked || code != policy.ReasonAutoAuthExpired {
		t.Errorf("after expiry blocked = %q,%t; want auto_auth_expired", code, blocked)
	}
}

// A global emergency pause must stop every Server, and must be settable even
// while another writer is editing the document: an emergency stop never fails.
func TestGlobalPauseIntegration(t *testing.T) {
	s := newPolicyTestStore(t)
	ctx := context.Background()
	seedPolicyServer(t, s, "tw1")
	if _, err := s.UpsertIPRotationPolicy(ctx, policy.Policy{
		ServerID: "tw1", Mode: policy.ModeNotifyOnly,
		Match: policy.MatchRules{AlertNames: []string{"HighCPU"}},
	}, 0); err != nil {
		t.Fatal(err)
	}
	if gp, err := s.GetIPRotationGlobalPause(ctx); err != nil || gp.Paused {
		t.Fatalf("default global pause = %+v %v", gp, err)
	}
	if code, blocked := mustEngineState(t, s, "tw1").BlockedReason(); blocked {
		t.Fatalf("a notify_only policy with rules must not be blocked, got %q", code)
	}

	paused, err := s.SetIPRotationGlobalPause(ctx, true, "admin@example.test", "provider incident", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !paused.Paused || paused.PausedAt == nil || paused.Revision != 1 {
		t.Errorf("global pause = %+v", paused)
	}
	if code, blocked := mustEngineState(t, s, "tw1").BlockedReason(); !blocked || code != policy.ReasonGlobalPaused {
		t.Errorf("blocked = %q,%t; want global_paused", code, blocked)
	}

	// A concurrent edit must not make the stop fail: an unspecified expected
	// revision means "whatever it is now".
	if _, err := s.SetIPRotationGlobalPause(ctx, true, "second@example.test", "still going", 0); err != nil {
		t.Errorf("re-pause without an expected revision: %v", err)
	}
	// A caller that explicitly asks for a stale revision is told so.
	if _, err := s.SetIPRotationGlobalPause(ctx, true, "third@example.test", "", 1); !errors.Is(err, ErrIPRotationGlobalPauseConflict) {
		t.Errorf("stale expected revision: %v", err)
	}

	resumed, err := s.SetIPRotationGlobalPause(ctx, false, "admin@example.test", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if resumed.Paused || resumed.PausedBy != "" || resumed.PausedAt != nil {
		t.Errorf("resume must clear the pause: %+v", resumed)
	}
	if code, blocked := mustEngineState(t, s, "tw1").BlockedReason(); blocked {
		t.Errorf("after resume the policy must act again, got %q", code)
	}
}

func mustEngineState(t *testing.T, s *MongoStore, serverID string) policy.EngineState {
	t.Helper()
	st, err := s.GetIPRotationPolicyEngineState(context.Background(), serverID, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// An emergency stop must survive a race: several operators pressing stop at the
// same instant must all succeed, and the document must end up paused.
func TestGlobalPauseConcurrentIntegration(t *testing.T) {
	s := newPolicyTestStore(t)
	ctx := context.Background()
	seedPolicyServer(t, s, "tw1")
	if _, err := s.UpsertIPRotationPolicy(ctx, policy.Policy{
		ServerID: "tw1", Mode: policy.ModeNotifyOnly,
		Match: policy.MatchRules{AlertNames: []string{"HighCPU"}},
	}, 0); err != nil {
		t.Fatal(err)
	}

	const racers = 6
	var wg sync.WaitGroup
	start := make(chan struct{})
	var mu sync.Mutex
	var failures []error
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := s.SetIPRotationGlobalPause(ctx, true, "admin@example.test", "provider incident", 0); err != nil {
				mu.Lock()
				failures = append(failures, err)
				mu.Unlock()
			}
		}()
	}
	close(start)
	wg.Wait()
	if len(failures) > 0 {
		t.Fatalf("concurrent emergency stop must not fail: %v", failures)
	}
	gp, err := s.GetIPRotationGlobalPause(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !gp.Paused {
		t.Error("the document must end up paused")
	}
	if gp.Revision != racers {
		t.Errorf("revision = %d, want one bump per successful stop (%d)", gp.Revision, racers)
	}
	if code, blocked := mustEngineState(t, s, "tw1").BlockedReason(); !blocked || code != policy.ReasonGlobalPaused {
		t.Errorf("blocked = %q,%t; want global_paused", code, blocked)
	}
}

// Deleting a NotifyGroup must pull its id from every policy, exactly as it does
// for monitor groups and managed certificates.
func TestNotifyGroupCascadeIntegration(t *testing.T) {
	s := newPolicyTestStore(t)
	ctx := context.Background()
	seedPolicyServer(t, s, "tw1")

	group, err := s.CreateNotifyGroup(ctx, NotifyGroup{
		Name:     "ops",
		Channels: []AlertChannel{{Type: "webhook", Target: "https://hooks.example.test/ops"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertIPRotationPolicy(ctx, policy.Policy{
		ServerID: "tw1", Mode: policy.ModeNotifyOnly,
		Match:          policy.MatchRules{AlertNames: []string{"HighCPU"}},
		NotifyGroupIDs: []string{group.ID},
	}, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteNotifyGroup(ctx, group.ID); err != nil {
		t.Fatal(err)
	}
	p, err := s.GetIPRotationPolicy(ctx, "tw1")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.NotifyGroupIDs) != 0 {
		t.Errorf("notify_group_ids not pulled: %+v", p.NotifyGroupIDs)
	}
	// The policy itself must survive the cascade: losing the notification target
	// must not silently disable the policy's matching rules.
	if p.Mode != policy.ModeNotifyOnly || len(p.Match.AlertNames) != 1 {
		t.Errorf("policy damaged by the cascade: %+v", p)
	}
}

// Decision audit entries are stored redacted and are queryable by Server and by
// alert lifecycle, which is what makes an incident review possible without
// keeping the raw payload.
func TestPolicyDecisionAuditIntegration(t *testing.T) {
	s := newPolicyTestStore(t)
	ctx := context.Background()
	seedPolicyServer(t, s, "tw1")

	d1, err := s.AppendIPRotationPolicyDecision(ctx, policy.Decision{
		ServerID: "tw1", EpisodeID: "gaep_one", EventID: "gaev_one",
		Mode: policy.ModeAutomatic, Outcome: policy.OutcomeBlocked,
		ReasonCode: policy.ReasonAutoAuthRevoked, PolicyRevision: 3,
		Summary: "blocked: Bearer abcdefghijklmnop leaked via https://x.test/?token=SECRET",
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(d1.Summary, "abcdefghijklmnop") || strings.Contains(d1.Summary, "token=SECRET") {
		t.Errorf("decision summary not redacted: %q", d1.Summary)
	}
	if d1.ID == "" || d1.DecidedAt.IsZero() {
		t.Errorf("decision identity not filled: %+v", d1)
	}
	if _, err := s.AppendIPRotationPolicyDecision(ctx, policy.Decision{
		ServerID: "tw1", EpisodeID: "gaep_two", EventID: "gaev_two",
		Mode: policy.ModeNotifyOnly, Outcome: policy.OutcomeNotified, ReasonCode: policy.ReasonAllowed,
	}); err != nil {
		t.Fatal(err)
	}

	got, err := s.GetIPRotationPolicyDecision(ctx, d1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != policy.OutcomeBlocked || got.ReasonCode != policy.ReasonAutoAuthRevoked {
		t.Errorf("stored decision = %+v", got)
	}
	all, _, err := s.ListIPRotationPolicyDecisions(ctx, "tw1", "", 10, "")
	if err != nil || len(all) != 2 {
		t.Fatalf("list by server = %d %v", len(all), err)
	}
	one, _, err := s.ListIPRotationPolicyDecisions(ctx, "tw1", "gaep_one", 10, "")
	if err != nil || len(one) != 1 {
		t.Fatalf("list by episode = %d %v", len(one), err)
	}
	if _, err := s.GetIPRotationPolicyDecision(ctx, "missing"); !errors.Is(err, ErrIPRotationDecisionNotFound) {
		t.Errorf("missing decision: %v", err)
	}
}

// An operation persisted with an automated trigger must keep its frozen
// provenance, and a manual operation must not gain any.
func TestOperationProvenanceIntegration(t *testing.T) {
	s := newPolicyTestStore(t)
	ctx := context.Background()
	cfg := seedPolicyServer(t, s, "tw1")
	if _, err := s.SetIPRotationCurrentIP(ctx, "tw1", "203.0.113.9"); err != nil {
		t.Fatal(err)
	}

	op, _, err := s.CreateIPRotationOperation(ctx, IPRotationOperation{
		ServerID: "tw1", IdempotencyKey: "auto-key-0001",
		Authorization: IPRotationAuthorization{
			Actor: "policy:automation", AuthorizedBy: "policy:automation", Source: "policy",
			Trigger: "automatic", PolicyRevision: 4,
			AlertEpisodeID: "gaep_abc12345", AlertEventID: "gaev_abc12345",
			ProviderKind: "http_post", ConfigRevision: cfg.Revision, ExpectedCurrentIP: "203.0.113.9",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := s.GetIPRotationOperation(ctx, "tw1", op.ID)
	if err != nil {
		t.Fatal(err)
	}
	a := stored.Authorization
	if a.Trigger != "automatic" || a.Source != "policy" || a.PolicyRevision != 4 {
		t.Errorf("provenance lost: %+v", a)
	}
	if a.AlertEpisodeID != "gaep_abc12345" || a.AlertEventID != "gaev_abc12345" {
		t.Errorf("alert identity lost: %+v", a)
	}
	// The manual invariants still hold: the slot is held and the operation is
	// accepted, exactly as for a manual one.
	if stored.Status != "accepted" || stored.ExecutionState != "pending_dispatch" {
		t.Errorf("status/execution_state = %q/%q", stored.Status, stored.ExecutionState)
	}
	if _, err := s.FindInFlightIPRotationOperation(ctx, "tw1"); err != nil {
		t.Errorf("the automated operation must hold the slot: %v", err)
	}
	// A second operation on the same Server is refused while it is in flight,
	// whatever the trigger.
	if _, _, err := s.CreateIPRotationOperation(ctx, IPRotationOperation{
		ServerID: "tw1", IdempotencyKey: "auto-key-0002",
		Authorization: IPRotationAuthorization{
			Actor: "policy:automation", Source: "policy", Trigger: "automatic", PolicyRevision: 4,
			AlertEpisodeID: "gaep_abc12346", AlertEventID: "gaev_abc12346",
			ProviderKind: "http_post", ExpectedCurrentIP: "203.0.113.9",
		},
	}); !errors.Is(err, ErrIPRotationInFlight) {
		t.Errorf("second operation while in flight: %v", err)
	}
}

// The BSON documents must not gain an endpoint, a credential or a raw payload:
// ADR-0006 is a storage rule, not only an API rule.
func TestPolicyDocumentsCarryNoSecretsIntegration(t *testing.T) {
	s := newPolicyTestStore(t)
	ctx := context.Background()
	cfg := seedPolicyServer(t, s, "tw1")
	if _, err := s.UpsertIPRotationPolicy(ctx, policy.Policy{
		ServerID: "tw1", Mode: policy.ModeAutomatic,
		Match: policy.MatchRules{AlertNames: []string{"HighCPU"}},
	}, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GrantIPRotationAutoAuthorization(ctx, "tw1", "admin@example.test", nil, "CAB"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateIPRotationApproval(ctx, policy.Approval{
		ID: "iprap_secret", ServerID: "tw1", EpisodeID: "gaep_secret", EventID: "gaev_secret",
		PolicyRevision: 1, ConfigRevision: cfg.Revision, ExpectedCurrentIP: "203.0.113.9",
		AlertSummary: "provider https://p.example.test/rotate?token=LEAKME Bearer abcdefghijklmnop",
		ExpiresAt:    time.Now().UTC().Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	for _, coll := range []string{
		policyCollectionPolicies, policyCollectionAutoAuth, policyCollectionApprovals,
		policyCollectionEpisodes, policyCollectionDecisions, policyCollectionGlobal,
	} {
		cur, err := s.database.Collection(coll).Find(ctx, bson.M{})
		if err != nil {
			t.Fatalf("%s find: %v", coll, err)
		}
		var docs []bson.M
		if err := cur.All(ctx, &docs); err != nil {
			t.Fatalf("%s decode: %v", coll, err)
		}
		for _, d := range docs {
			raw, err := bson.MarshalExtJSON(d, false, false)
			if err != nil {
				t.Fatalf("%s marshal: %v", coll, err)
			}
			for _, leak := range []string{
				"tw1.sim.test", "tw1-token", "LEAKME", "abcdefghijklmnop", "p.example.test",
			} {
				if strings.Contains(string(raw), leak) {
					t.Errorf("%s leaked %q: %s", coll, leak, raw)
				}
			}
		}
	}
}

// Pausing a Server keeps its configuration and bumps the revision; the engine
// state reflects the pause and the resume.
func TestPolicyPauseIntegration(t *testing.T) {
	s := newPolicyTestStore(t)
	ctx := context.Background()
	seedPolicyServer(t, s, "tw1")
	p, err := s.UpsertIPRotationPolicy(ctx, policy.Policy{
		ServerID: "tw1", Mode: policy.ModeNotifyOnly,
		Match: policy.MatchRules{AlertNames: []string{"HighCPU"}},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	paused, err := s.SetIPRotationPolicyPaused(ctx, "tw1", true, "admin@example.test", "maintenance")
	if err != nil {
		t.Fatal(err)
	}
	if !paused.Paused || paused.PausedBy != "admin@example.test" || paused.PausedAt == nil {
		t.Errorf("pause not recorded: %+v", paused)
	}
	if paused.Revision != p.Revision+1 {
		t.Errorf("revision = %d, want %d", paused.Revision, p.Revision+1)
	}
	if paused.Mode != policy.ModeNotifyOnly || len(paused.Match.AlertNames) != 1 {
		t.Errorf("pause lost configuration: %+v", paused)
	}
	if code, blocked := mustEngineState(t, s, "tw1").BlockedReason(); !blocked || code != policy.ReasonPolicyPaused {
		t.Errorf("blocked = %q,%t; want policy_paused", code, blocked)
	}
	resumed, err := s.SetIPRotationPolicyPaused(ctx, "tw1", false, "admin@example.test", "")
	if err != nil {
		t.Fatal(err)
	}
	if resumed.Paused || resumed.PausedBy != "" || resumed.PauseReason != "" {
		t.Errorf("resume must clear pause metadata: %+v", resumed)
	}
	if resumed.Revision != paused.Revision+1 {
		t.Errorf("revision = %d, want %d", resumed.Revision, paused.Revision+1)
	}
	if code, blocked := mustEngineState(t, s, "tw1").BlockedReason(); blocked {
		t.Errorf("after resume the policy must act, got %q", code)
	}
}

// An empty match rule set is fail-closed at the storage level too: a policy
// stored without rules can never be actionable, whatever its mode.
func TestPolicyEmptyRulesFailClosedIntegration(t *testing.T) {
	s := newPolicyTestStore(t)
	ctx := context.Background()
	cfg := seedPolicyServer(t, s, "tw1")
	if _, err := s.UpsertIPRotationPolicy(ctx, policy.Policy{
		ServerID: "tw1", Mode: policy.ModeAutomatic,
	}, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GrantIPRotationAutoAuthorization(ctx, "tw1", "admin@example.test", nil, ""); err != nil {
		t.Fatal(err)
	}
	st, err := s.GetIPRotationPolicyEngineState(ctx, "tw1", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if st.ConfigRevision != cfg.Revision {
		t.Errorf("config revision = %d, want %d", st.ConfigRevision, cfg.Revision)
	}
	if code, blocked := st.BlockedReason(); !blocked || code != policy.ReasonNoMatchRules {
		t.Fatalf("blocked = %q,%t; want no_match_rules", code, blocked)
	}
}
