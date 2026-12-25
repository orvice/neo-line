// Package policy holds the provider-independent domain rules for the
// alert-driven IP rotation automation of ZOO-16: the four policy modes, the
// explicit auto-authorization, the per-Server and global pause, the approval
// request state machine, the alert-lifecycle claim and the redacted decision
// audit.
//
// The package is pure: it has no persistence, transport or scheduler
// dependency, and it never contacts a provider. It exists so the same rules are
// enforced by the evaluation engine, the Admin Connect surface and the MCP
// read-only surface instead of being re-derived in each of them.
//
// # Deliberate boundaries
//
// This package defines WHAT a decision is allowed to be, not WHEN to make one.
// The following belong to the stages that build on it and are intentionally
// absent here:
//
//   - consuming recorded Grafana events and evaluating them against a policy
//     (the evaluation engine)
//   - re-checking guards immediately before dispatch, and the executor
//     integration that performs the POST
//   - Admin Connect RPC handlers, MCP tools and their authorisation checks
//   - notification delivery through NotifyGroup
//
// # Fail-closed defaults
//
// A Server with no policy document is ModeDisabled. An empty match rule set
// matches nothing. ModeAutomatic without a live AutoAuthorization executes
// nothing. Every one of those is expressed as a value of this package so no
// caller can accidentally treat "absent" as "allow".
//
// # At-most-once per alert lifecycle
//
// An alert lifecycle is identified by (server_id, episode_id). EpisodeClaim is
// the database-level proof that one lifecycle produced at most one decision:
// its unique index is what makes concurrent replicas safe, not any in-process
// lock. Approval carries the same pair under a unique index, so one lifecycle
// can never produce two approval requests either.
//
// # No authorization material
//
// Following ADR-0006, nothing here stores an inline credential or a complete
// authorization URL. A Policy references NotifyGroup ids and, indirectly, the
// Server's IPRotationConfig; it never carries an endpoint or a secret. Decision
// and Approval summaries are always passed through iprotation.RedactSummary
// before they are persisted.
package policy
