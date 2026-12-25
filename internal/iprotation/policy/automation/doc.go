// Package automation is the ZOO-16 evaluation engine: it turns recorded Grafana
// alert events into policy decisions, and only a decision that passes every guard
// may become a notification, an approval request or a rotation operation.
//
// # Decoupling from the receiver
//
// The engine never runs inside the webhook HTTP request. The receiver persists an
// event and returns; a separate consumer scans the recorded events on its own
// schedule. That is what keeps an inbound alert's 202 independent of any provider
// call, and it is why a slow or failing provider can never make Grafana retry a
// delivery it already made.
//
// The optional wakeup sink is a pure hint: it may shorten the delay before the
// next pass, and nothing more. It never carries the action itself.
//
// # One guard pipeline, two entry points
//
// Evaluate (live) and DryRun share the identical ordered guard pipeline. The only
// difference is what happens after the verdict: the live path claims the episode
// and acts, the dry run returns the verdict and writes nothing. This is deliberate
// — a preview that used different logic from the real decision would be worthless.
//
// # At-most-once
//
// The unique (server_id, episode_id) claim in MongoDB is the correctness
// mechanism, not any in-process lock. Every acting path claims before it acts, so
// concurrent replicas, a restarted process and a re-scanned event all collapse to
// one action. Re-evaluating a claimed episode is a no-op, which is what makes the
// cursor a mere performance hint.
//
// # Fail-closed
//
// Any guard that cannot be evaluated refuses the action. A nil notifier, an
// unreadable tracker, an absent policy and an empty rule set all mean "do not
// act", never "act anyway".
package automation
