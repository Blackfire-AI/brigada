// Package engine enforces the mechanics so the foreman can stick to judgment:
// it is the mailbox every message passes through, it turns ready tasks into
// jobs, applies the routine rules (fix rounds, capped retries, dependency
// readiness, account cooling), dispatches each job to the best eligible agent
// by measured outcomes, and wakes the foreman only for judgment events. The
// engine's life as a process — one instance locked on its state directory,
// started on demand and shut down when idle — is `internal/lifecycle`'s;
// this package owns the engine's rules, the leases, fencing and sweeps
// among them.
package engine
