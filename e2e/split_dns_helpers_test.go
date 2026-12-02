package e2e

import (
	"net/http"
	"sync"
	"testing"

	"github.com/miekg/dns"

	"github.com/piwi3910/nexora/e2e/harness"
)

// Split-horizon DNS end-to-end suite (issue #107, unit U16). Clients are told apart by the
// 127.0.0.0/8 address their socket is bound to: the engine selects the view by the transport peer.

const (
	srcDefault = "127.0.0.1"
	srcB       = "127.0.0.2"
	srcC       = "127.0.0.3"
	srcD       = "127.0.0.4"
)

// startSplitEnv is startAuthEnv with a key-encryption key, which TSIG keys and DNSSEC need.
func startSplitEnv(t *testing.T, nodes ...string) authEnv {
	t.Helper()
	return startAuthEnv(t, []string{"NEXORA_KEK_FILE=" + harness.WriteKEK(t)}, nodes...)
}

var (
	guardMu   sync.Mutex
	guardKeys = map[*harness.API]tsigKeyResp{}
)

// guardTransfer gives every listed zone or view explicit transfer peer CIDRs (loopback) and one
// shared TSIG key: management refuses to activate a split family unless each of its views has
// both (spec S-8). The key is created once per management instance.
func guardTransfer(t *testing.T, api *harness.API, ids ...string) {
	t.Helper()
	guardMu.Lock()
	key, ok := guardKeys[api]
	if !ok {
		key = newTSIGKey(t, api, "split-guard.")
		guardKeys[api] = key
	}
	guardMu.Unlock()
	for _, id := range ids {
		api.PatchZone(id, map[string]any{"transfer": map[string]any{"allow_cidrs": []string{"127.0.0.1/32"}, "tsig_key_id": key.ID}})
	}
}

// newSplitZone creates primary zone zn with nameserver glue and www A www. Unless extra sets its
// own transfer policy, the default gets the guard transfer settings a split family requires.
func newSplitZone(t *testing.T, api *harness.API, zn, www string, extra map[string]any) zoneResp {
	t.Helper()
	z := createPrimaryZone(t, api, zn, extra)
	if _, own := extra["transfer"]; !own {
		guardTransfer(t, api, z.ID)
	}
	addRecord(t, api, z.ID, "ns1."+zn, "A", "192.0.2.1")
	addRecord(t, api, z.ID, "www."+zn, "A", www)
	return z
}

// newSplitView creates a staged, non-cloned primary view of family famID with its own nameserver
// glue and www A www (with the guard transfer settings), and returns its concrete zone ID.
// Clients of cidrs are served by it only after activateView.
func newSplitView(t *testing.T, api *harness.API, famID, zn, name string, cidrs []string, www string) string {
	t.Helper()
	v := api.CreateView(famID, map[string]any{"name": name, "cidrs": cidrs, "nameservers": []string{"ns1." + zn}})
	if v.State != "staged" || v.IsDefault || v.Name != name {
		t.Fatalf("new view %s: %+v, want staged named view", name, v)
	}
	guardTransfer(t, api, v.ID)
	addRecord(t, api, v.ID, "ns1."+zn, "A", "192.0.2.1")
	if www != "" {
		addRecord(t, api, v.ID, "www."+zn, "A", www)
	}
	return v.ID
}

// activateView activates view viewID and waits until every node applied the result.
func activateView(t *testing.T, api *harness.API, famID, viewID string, nodes ...string) {
	t.Helper()
	if v := api.ActivateView(famID, viewID); v.State != "active" {
		t.Fatalf("activate view %s: %+v", viewID, v)
	}
	waitLatestApplied(t, api, nodes...)
}

// wantSplitA requires name to resolve to want from src over UDP and TCP.
func wantSplitA(t *testing.T, eng *harness.Engine, src, name, want string) {
	t.Helper()
	harness.WaitAFrom(t, src, eng.DNS, name, want)
}

// wantRcode requires rcode for name/qtype from src, over UDP and TCP.
func wantRcode(t *testing.T, eng *harness.Engine, src, name string, qtype uint16, rcode int) {
	t.Helper()
	for _, tcp := range []bool{false, true} {
		r := harness.MustQueryFrom(t, src, eng.DNS, name, qtype, harness.QueryOpts{TCP: tcp})
		if r.Rcode != rcode {
			t.Fatalf("%s %s from %s (tcp=%v): rcode %s, want %s: %v", name, dns.TypeToString[qtype], src, tcp, dns.RcodeToString[r.Rcode], dns.RcodeToString[rcode], r)
		}
	}
}

// newTSIGKey creates a TSIG key through the API.
func newTSIGKey(t *testing.T, api *harness.API, name string) tsigKeyResp {
	t.Helper()
	var key tsigKeyResp
	api.Must(http.MethodPost, "/tsig-keys", map[string]any{"name": name, "algorithm": "hmac-sha256"}, &key, http.StatusCreated)
	return key
}
