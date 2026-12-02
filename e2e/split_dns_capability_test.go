package e2e

import (
	"net/http"
	"testing"

	"github.com/piwi3910/nexora/e2e/harness"
)

// TestSplitDNSCapabilityGate covers S-11. The harness cannot run an old engine binary (every
// engine it starts is the one built from this tree) and has no way to send a capability-less
// Hello, so this test drives the gate at the closest real level: management with a real database
// and a connected engine, whose recorded capabilities are cleared exactly as a pre-capability or
// never-reported engine row looks. It proves management refuses activation with per-engine
// blockers, serves nothing of the staged view meanwhile, and activates once the engine proves the
// capability. The engine-side refusal of a split snapshot is covered by the Rust tests
// (control_capabilities.rs) and the snapshot-delivery gate by the fleet Go tests.
func TestSplitDNSCapabilityGate(t *testing.T) {
	e := startSplitEnv(t, "cap-1")
	api, eng := e.api, e.engines[0]
	const zn = "cap.test."

	def := newSplitZone(t, api, zn, "203.0.113.50", nil)
	view := newSplitView(t, api, def.ID, zn, "internal", []string{"127.0.0.2/32"}, "192.168.10.50")

	// An engine without the capability (or one whose capability is unknown) blocks activation.
	harness.StripEngineCapabilities(t, e.pg.URL)
	status, conflict := api.TryActivateView(def.ID, view)
	if status != http.StatusConflict || conflict.Code != "split_dns_incompatible" {
		t.Fatalf("activation with a capability-less engine: status %d %+v, want 409 split_dns_incompatible", status, conflict)
	}
	if len(conflict.Blockers) != 1 || conflict.Blockers[0].Name != "cap-1" || conflict.Blockers[0].Kind != "engine" ||
		len(conflict.Blockers[0].Missing) != 1 || conflict.Blockers[0].Missing[0] != "split_dns.v1" {
		t.Fatalf("blockers: %+v, want engine cap-1 missing split_dns.v1", conflict.Blockers)
	}
	if v := api.View(def.ID, view); v.State != "staged" {
		t.Fatalf("refused activation left the view %s, want staged", v.State)
	}
	waitLatestApplied(t, api, "cap-1")
	// Nothing of the private view reached the engine: its client still gets the default.
	wantSplitA(t, eng, srcB, "www."+zn, "203.0.113.50")

	// Once the engine proves the capability, the same activation succeeds.
	harness.RestoreEngineCapabilities(t, e.pg.URL)
	activateView(t, api, def.ID, view, "cap-1")
	wantSplitA(t, eng, srcB, "www."+zn, "192.168.10.50")
	wantSplitA(t, eng, srcDefault, "www."+zn, "203.0.113.50")
}
