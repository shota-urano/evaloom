package api

import (
	"testing"
	"time"

	"github.com/shota-urano/evaloom/backend/internal/store"
)

func setClaimedAt(t *testing.T, f *authFixture, id string, at time.Time) {
	t.Helper()
	if _, err := f.db.Exec(`UPDATE executions SET claimed_at = ? WHERE id = ?`, at.UTC().Format(time.RFC3339), id); err != nil {
		t.Fatal(err)
	}
}

// Spec 04 3.9.1: a claimed Execution its Runner does not report as running
// (lost claim response, or a job that ended before reporting a stage) is
// interrupted by a heartbeat once it was claimed UnreportedClaimGrace ago.
func TestHeartbeatInterruptsUnreportedClaimAfterGrace(t *testing.T) {
	if store.UnreportedClaimGrace != 60*time.Second {
		t.Fatalf("default grace = %s, want 60s", store.UnreportedClaimGrace)
	}
	f, token, id, _ := resultFixture(t, "claimed")
	before := recoveryState(t, f, id)

	// Within the grace the Runner may not have added it to its heartbeat yet.
	setClaimedAt(t, f, id, time.Now().Add(-store.UnreportedClaimGrace+5*time.Second))
	status, body := postHeartbeat(t, f, token, "claim-runner", heartbeatInput())
	requireHeartbeat(t, status, body)
	if got := recoveryState(t, f, id); got != before {
		t.Fatalf("interrupted within grace: %+v", got)
	}

	// Reported as running: kept however old the claim is.
	setClaimedAt(t, f, id, time.Now().Add(-time.Hour))
	status, body = postHeartbeat(t, f, token, "claim-runner", heartbeatInput(id))
	requireHeartbeat(t, status, body)
	kept := recoveryState(t, f, id)
	if kept.Execution != "claimed" || kept.Task != before.Task {
		t.Fatalf("reported claim interrupted: %+v", kept)
	}

	// Missing from the heartbeat after the grace: interrupted, task failed,
	// with the reason, as the other interruptions.
	status, body = postHeartbeat(t, f, token, "claim-runner", heartbeatInput())
	requireHeartbeat(t, status, body)
	requireInterrupted(t, f, id, kept, store.ReasonUnreportedClaim)

	// The queue is free again and a later heartbeat changes nothing.
	after := recoveryState(t, f, id)
	status, body = postHeartbeat(t, f, token, "claim-runner", heartbeatInput())
	requireHeartbeat(t, status, body)
	if got := recoveryState(t, f, id); got != after {
		t.Fatalf("repeat heartbeat mutated: %+v", got)
	}
}

// Only claimed is covered: a started stage has its own reports, so an
// Execution past claimed is not interrupted by its absence from a heartbeat.
func TestHeartbeatKeepsStartedExecutionMissingFromHeartbeat(t *testing.T) {
	for _, from := range []string{"preparing", "working"} {
		t.Run(from, func(t *testing.T) {
			f, token, id, _ := resultFixture(t, from)
			setClaimedAt(t, f, id, time.Now().Add(-time.Hour))
			before := recoveryState(t, f, id)
			status, body := postHeartbeat(t, f, token, "claim-runner", heartbeatInput())
			requireHeartbeat(t, status, body)
			if got := recoveryState(t, f, id); got != before {
				t.Fatalf("started Execution interrupted: %+v", got)
			}
		})
	}
}
