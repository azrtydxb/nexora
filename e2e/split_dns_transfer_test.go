package e2e

import (
	"strings"
	"testing"

	"github.com/miekg/dns"

	"github.com/piwi3910/nexora/e2e/harness"
)

// axfrAddrs returns the A addresses of a transfer keyed by owner name, plus whether the transfer
// begins and ends with the apex SOA.
func axfrAddrs(rrs []dns.RR) map[string]string {
	out := map[string]string{}
	for _, rr := range rrs {
		if a, ok := rr.(*dns.A); ok {
			out[a.Hdr.Name] = a.A.String()
		}
	}
	return out
}

// TestSplitDNSTransfers covers S-8: a split family's AXFR is selected by the verified TSIG key
// (when bound) else by the transfer connection's source, then checked against that view's own
// transfer ACL and key. Unsigned, unbound and ACL-failing transfers are refused and never fall
// back to another view.
func TestSplitDNSTransfers(t *testing.T) {
	e := startSplitEnv(t, "xfrv-1")
	api, eng := e.api, e.engines[0]
	const zn = "xfrv.test."

	kDef := newTSIGKey(t, api, "xfrv-default.")
	kInt := newTSIGKey(t, api, "xfrv-internal.")
	kBnd := newTSIGKey(t, api, "xfrv-bound.")

	def := newSplitZone(t, api, zn, "203.0.113.50", map[string]any{
		"transfer": map[string]any{"allow_cidrs": []string{"127.0.0.1/32"}, "tsig_key_id": kDef.ID},
	})
	internal := newSplitView(t, api, def.ID, zn, "internal", []string{"127.0.0.2/32"}, "192.168.10.50")
	bound := newSplitView(t, api, def.ID, zn, "bound", []string{"127.0.0.3/32"}, "10.99.0.50")
	api.PatchZone(internal, map[string]any{"transfer": map[string]any{"allow_cidrs": []string{"127.0.0.2/32"}, "tsig_key_id": kInt.ID}})
	// The bound view also admits the default's peer, which is how a secondary at one address
	// replicates several views: the bound key, not the source, picks the view.
	api.PatchZone(bound, map[string]any{"transfer": map[string]any{"allow_cidrs": []string{"127.0.0.1/32", "127.0.0.3/32"}, "tsig_key_id": kBnd.ID}})
	api.BindTransferKey(def.ID, bound, kBnd.ID)
	activateView(t, api, def.ID, internal, "xfrv-1")
	activateView(t, api, def.ID, bound, "xfrv-1")
	wantSplitA(t, eng, "127.0.0.2", "www."+zn, "192.168.10.50")

	www := "www." + zn
	transfer := func(src string, key tsigKeyResp) (map[string]string, error) {
		rrs, err := harness.AXFRFrom(src, eng.DNS, zn, key.Name, key.Secret)
		if err == nil && (len(rrs) < 4 || rrs[0].Header().Rrtype != dns.TypeSOA || rrs[len(rrs)-1].Header().Rrtype != dns.TypeSOA) {
			t.Fatalf("AXFR from %s with %q: malformed transfer of %d records", src, key.Name, len(rrs))
		}
		return axfrAddrs(rrs), err
	}

	// Source-selected view with its own key.
	for _, c := range []struct {
		src  string
		key  tsigKeyResp
		want string
	}{
		{"127.0.0.1", kDef, "203.0.113.50"},
		{"127.0.0.2", kInt, "192.168.10.50"},
		// A bound key overrides the source: from the default's address it fetches the bound view.
		{"127.0.0.1", kBnd, "10.99.0.50"},
		{"127.0.0.3", kBnd, "10.99.0.50"},
	} {
		got, err := transfer(c.src, c.key)
		if err != nil || got[www] != c.want {
			t.Fatalf("AXFR from %s with %q: www=%q err=%v, want %s", c.src, c.key.Name, got[www], err, c.want)
		}
	}

	// Refusals, none of which discloses another view.
	for _, c := range []struct {
		why string
		src string
		key tsigKeyResp
	}{
		{"unsigned from the default's source", "127.0.0.1", tsigKeyResp{}},
		{"unsigned from a named view's source", "127.0.0.2", tsigKeyResp{}},
		{"the default's key from the internal view's source", "127.0.0.2", kDef},
		{"the internal key from the default's source", "127.0.0.1", kInt},
		{"a bound key from a source its view's ACL excludes", "127.0.0.4", kBnd},
		{"a key that is not in the engine's key ring", "127.0.0.1", tsigKeyResp{Name: "nobody.", Secret: kDef.Secret}},
	} {
		got, err := transfer(c.src, c.key)
		if err == nil || len(got) > 0 {
			t.Fatalf("%s: AXFR succeeded (%v, %v), want a refusal", c.why, got, err)
		}
		for _, leak := range []string{"203.0.113.50", "192.168.10.50", "10.99.0.50"} {
			for _, v := range got {
				if v == leak {
					t.Fatalf("%s: refused transfer leaked %s", c.why, leak)
				}
			}
		}
		if !strings.Contains(err.Error(), "rcode") && !strings.Contains(strings.ToLower(err.Error()), "tsig") && !strings.Contains(strings.ToLower(err.Error()), "bad") {
			t.Logf("%s: refused with %v", c.why, err)
		}
	}

	// A transfer key is not a client identity: an ordinary query keeps the source-selected answer.
	wantSplitA(t, eng, "127.0.0.1", www, "203.0.113.50")
	wantSplitA(t, eng, "127.0.0.3", www, "10.99.0.50")

	// A key bound twice is ambiguous and is refused at the API; the existing binding is kept.
	if st, _ := api.ErrorCode("PUT", "/zones/"+def.ID+"/views/"+internal+"/transfer-keys/"+kBnd.ID, map[string]any{"revision": api.ZoneRevision(internal)}); st != 409 && st != 400 {
		t.Fatalf("rebinding a bound key to another view: status %d, want 409 or 400", st)
	}
	if got, err := transfer("127.0.0.1", kBnd); err != nil || got[www] != "10.99.0.50" {
		t.Fatalf("binding changed by the refused rebind: www=%q err=%v", got[www], err)
	}
}
