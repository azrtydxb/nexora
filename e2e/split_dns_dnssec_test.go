package e2e

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/piwi3910/nexora/e2e/harness"
)

// validatesFrom runs delv for a positive, a wildcard, an NXDOMAIN and a NODATA answer of zone from
// the view src selects, with only the given trust anchors.
func validatesFrom(t *testing.T, src, server, anchors, zone, stage string) {
	t.Helper()
	root := strings.TrimSuffix(zone, ".")
	for _, q := range []struct{ name, qtype string }{
		{"www." + zone, "A"},      // positive
		{"x.wild." + zone, "TXT"}, // wildcard expansion
		{"nosuch." + zone, "A"},   // NXDOMAIN
		{"www." + zone, "TXT"},    // NODATA
	} {
		if out := harness.DelvFrom(t, src, server, anchors, root, q.name, q.qtype); !harness.DelvValidated(out) {
			t.Fatalf("%s: delv %s %s from %s did not validate:\n%s", stage, q.name, q.qtype, src, out)
		}
	}
}

func dnskeyPublicKeys(t *testing.T, server, src, zone string) map[string]bool {
	t.Helper()
	r := harness.MustQueryFrom(t, src, server, zone, dns.TypeDNSKEY, harness.QueryOpts{TCP: true, DO: true})
	out := map[string]bool{}
	for _, rr := range r.Answer {
		if k, ok := rr.(*dns.DNSKEY); ok {
			out[k.PublicKey] = true
		}
	}
	return out
}

// TestSplitDNSSECViews covers S-10: two signed views of one family own independent keys, validate
// independently through a real validating resolver (delv, bound to each view's client source),
// never validate against the other view's trust anchor, and the family DS summary is the union
// of both views' KSKs.
func TestSplitDNSSECViews(t *testing.T) {
	e := startSplitEnv(t, "sigv-1")
	api, eng := e.api, e.engines[0]
	const zn = "sigv.test."

	defID, defState := createSignedZone(t, api, zn, "kek")
	guardTransfer(t, api, defID)
	view := newSplitView(t, api, defID, zn, "internal", []string{"127.0.0.2/32"}, "192.168.10.10")
	addRecord(t, api, view, "*.wild."+zn, "TXT", `"wild-internal"`)
	api.Must(http.MethodPut, "/zones/"+view+"/dnssec", map[string]any{
		"revision": api.ZoneRevision(view), "enabled": true, "algorithm": 13, "nsec_mode": "nsec3", "key_backend": "kek",
		"propagation_delay_seconds": 2, "parent_ds_ttl_seconds": 2, "zsk_lifetime_days": 0,
	}, nil, http.StatusOK)
	viewState := dnssecState(t, api, view)
	activateView(t, api, defID, view, "sigv-1")

	defKSK, viewKSK := keysWith(defState, "ksk", "active"), keysWith(viewState, "ksk", "active")
	if len(defKSK) != 1 || len(viewKSK) != 1 {
		t.Fatalf("each view owns one active KSK: default %+v, view %+v", defState.Keys, viewState.Keys)
	}
	if defKSK[0].ID == viewKSK[0].ID || defKSK[0].PublicKey == viewKSK[0].PublicKey {
		t.Fatalf("the views share signing material: %+v / %+v", defKSK[0], viewKSK[0])
	}
	defAnchors := anchorsFor(t, zn, defKSK)
	viewAnchors := anchorsFor(t, zn, viewKSK)

	harness.Eventually(t, 30*time.Second, func() error {
		for _, c := range []struct{ src, anchors, want string }{{srcDefault, defAnchors, "192.0.2.10"}, {srcB, viewAnchors, "192.168.10.10"}} {
			out := harness.DelvFrom(t, c.src, eng.DNS, c.anchors, strings.TrimSuffix(zn, "."), "www."+zn, "A")
			if !harness.DelvValidated(out) || !strings.Contains(out, c.want) {
				return &delvErr{c.src, out}
			}
		}
		return nil
	})
	validatesFrom(t, srcDefault, eng.DNS, defAnchors, zn, "default view")
	validatesFrom(t, srcB, eng.DNS, viewAnchors, zn, "internal view")

	// Each view validates only against its own anchor: the other view's KSK is not a trust path.
	for _, c := range []struct{ src, anchors string }{{srcDefault, viewAnchors}, {srcB, defAnchors}} {
		if out := harness.DelvFrom(t, c.src, eng.DNS, c.anchors, strings.TrimSuffix(zn, "."), "www."+zn, "A"); harness.DelvValidated(out) {
			t.Fatalf("answer from %s validated against the other view's anchor:\n%s", c.src, out)
		}
	}

	// The DNSKEY RRsets and the signatures follow the selected view.
	defKeys, viewKeys := dnskeyPublicKeys(t, eng.DNS, srcDefault, zn), dnskeyPublicKeys(t, eng.DNS, srcB, zn)
	if len(defKeys) != 2 || len(viewKeys) != 2 {
		t.Fatalf("DNSKEY RRsets: default %d, view %d keys, want 2 each", len(defKeys), len(viewKeys))
	}
	for k := range viewKeys {
		if defKeys[k] {
			t.Fatalf("a DNSKEY is served by both views: %s", k)
		}
	}
	viewZSK := keysWith(viewState, "zsk", "active")
	r := harness.MustQueryFrom(t, srcB, eng.DNS, "www."+zn, dns.TypeA, harness.QueryOpts{TCP: true, DO: true})
	signedBy := uint16(0)
	for _, rr := range r.Answer {
		if s, ok := rr.(*dns.RRSIG); ok {
			signedBy = s.KeyTag
		}
	}
	if len(viewZSK) != 1 || signedBy != viewZSK[0].KeyTag || harness.FirstA(r) != "192.168.10.10" {
		t.Fatalf("internal answer %v: signed by tag %d, want the view's ZSK %+v", r.Answer, signedBy, viewZSK)
	}

	// The family DS summary is the union of both views' DS.
	ds := api.FamilyDS(defID)
	if ds.Count != 2 || len(ds.Desired) != 2 || len(ds.Views) != 2 {
		t.Fatalf("family DS: count %d, desired %v, %d views, want 2/2/2", ds.Count, ds.Desired, len(ds.Views))
	}
	for _, v := range ds.Views {
		if !v.Signed {
			t.Fatalf("family DS lists an unsigned view: %+v", v)
		}
	}
	want := map[string]bool{}
	for _, d := range append(append([]string{}, defState.DS...), viewState.DS...) {
		want[strings.Join(strings.Fields(d), " ")] = true
	}
	for _, d := range ds.Desired {
		if !want[strings.Join(strings.Fields(d), " ")] {
			t.Fatalf("family DS %q is not one of the views' DS %v", d, want)
		}
	}
}

type delvErr struct{ src, out string }

func (e *delvErr) Error() string { return "delv from " + e.src + " not validated:\n" + e.out }
