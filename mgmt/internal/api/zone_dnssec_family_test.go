package api_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/miekg/dns"

	"github.com/piwi3910/nexora/mgmt/internal/auth"
	"github.com/piwi3910/nexora/mgmt/internal/zone"
)

type dfEntry struct {
	ViewID   string `json:"view_id"`
	ViewName string `json:"view_name"`
	Status   string `json:"status"`
	DS       string `json:"ds"`
}

type dfDS struct {
	FamilyID  string `json:"family_id"`
	Algorithm int    `json:"algorithm"`
	Views     []struct {
		ViewID   string    `json:"view_id"`
		ViewName string    `json:"view_name"`
		State    string    `json:"state"`
		Signed   bool      `json:"signed"`
		Pending  []dfEntry `json:"pending"`
		Active   []dfEntry `json:"active"`
		Retiring []dfEntry `json:"retiring"`
	} `json:"views"`
	Desired           []string `json:"desired"`
	Count             int      `json:"count"`
	CountWithRetiring int      `json:"count_with_retiring"`
	Threshold         int      `json:"threshold"`
	Warn              bool     `json:"warn"`
	WarnTransition    bool     `json:"warn_transition"`
}

type dfCell struct {
	ParentViewID string   `json:"parent_view_id"`
	ChildViewID  string   `json:"child_view_id"`
	ParentView   string   `json:"parent_view"`
	ChildView    string   `json:"child_view"`
	ChildName    string   `json:"child_name"`
	Class        string   `json:"class"`
	Reason       string   `json:"reason"`
	ExampleCIDRs []string `json:"example_cidrs"`
	CIDRCount    int      `json:"cidr_count"`
}

type dfTrust struct {
	FamilyID string `json:"family_id"`
	Parent   struct {
		Kind           string  `json:"kind"`
		ZoneID         *string `json:"zone_id"`
		Name           *string `json:"name"`
		Acknowledged   bool    `json:"acknowledged"`
		AcknowledgedBy *string `json:"acknowledged_by"`
		AckRevision    int64   `json:"ack_revision"`
	} `json:"parent"`
	Mixed    bool     `json:"mixed"`
	Status   string   `json:"status"`
	Cells    []dfCell `json:"cells"`
	Blocking []dfCell `json:"blocking"`
}

type dfErr struct {
	Code               string `json:"code"`
	Message            string `json:"message"`
	RequestedAlgorithm int    `json:"requested_algorithm"`
	Conflicts          []struct {
		View      string `json:"view"`
		Algorithm int    `json:"algorithm"`
	} `json:"conflicts"`
	Cells []dfCell `json:"cells"`
}

// dfFamily creates the default zone name with a transfer binding and active named views (name,
// cidr), the shape a signed split family needs. It returns the default and the views.
func (z *zvEnv) dfFamily(name string, views map[string]string) (string, map[string]zvView) {
	z.t.Helper()
	def := z.zone(name)
	id := def["id"].(string)
	z.setTransfer(id, zvRev(def["revision"]), z.tsigKey("k-"+name))
	out := map[string]zvView{}
	for vn, cidr := range views {
		v := z.createView(id, vn, cidr)
		z.setTransfer(v.ID, v.Revision, z.tsigKey("k-"+vn+"-"+name))
		z.must(z.op, "GET", "/zones/"+id+"/views/"+v.ID, nil, 200, &v)
		z.must(z.op, "POST", "/zones/"+id+"/views/"+v.ID+"/activate", map[string]any{"revision": v.Revision}, 200, &v)
		out[vn] = v
	}
	return id, out
}

func (z *zvEnv) revision(id string) int64 {
	z.t.Helper()
	var cur map[string]any
	z.must(z.op, "GET", "/zones/"+id, nil, 200, &cur)
	return zvRev(cur["revision"])
}

func (z *zvEnv) putDNSSEC(c *client, id string, enabled bool, alg int, want int, out any) {
	z.t.Helper()
	z.must(c, "PUT", "/zones/"+id+"/dnssec", map[string]any{"revision": z.revision(id), "enabled": enabled, "algorithm": alg,
		"nsec_mode": "nsec3", "key_backend": "kek"}, want, out)
}

func TestZoneDNSSECFamilyEndpointsAndErrors(t *testing.T) {
	z := newZVEnvSigning(t, true)
	id, views := z.dfFamily("ext.example.", map[string]string{"internal": "10.0.0.0/8"})
	internal := views["internal"]
	base := "/zones/" + id + "/dnssec"

	// 200 shapes of an unsigned family.
	var ds dfDS
	z.must(z.view, "GET", base+"/family-ds", nil, 200, &ds)
	if ds.FamilyID != id || len(ds.Views) != 2 || ds.Threshold != 8 || ds.Count != 0 || ds.Warn || ds.WarnTransition || ds.Desired == nil || len(ds.Desired) != 0 || ds.Algorithm != 0 {
		t.Fatalf("family-ds of an unsigned family: %+v", ds)
	}
	var tr dfTrust
	z.must(z.view, "GET", base+"/trust", nil, 200, &tr)
	if tr.FamilyID != id || tr.Parent.Kind != "external" || tr.Parent.Acknowledged || tr.Mixed || tr.Status != "not_required" || tr.Cells == nil || tr.Blocking == nil {
		t.Fatalf("trust of an unsigned family: %+v", tr)
	}

	// A view id is not a family; unknown zones are 404; the per-view endpoints accept it.
	for _, p := range []string{"/family-ds", "/trust"} {
		z.expectErr(z.view, "GET", "/zones/"+internal.ID+"/dnssec"+p, nil, 400, "not_a_family")
		z.expectErr(z.view, "GET", "/zones/"+uuid.NewString()+"/dnssec"+p, nil, 404, "not_found")
	}
	z.expectErr(z.op, "POST", "/zones/"+internal.ID+"/dnssec/acknowledge-external-parent", map[string]any{"revision": 1}, 400, "not_a_family")
	z.expectErr(z.op, "POST", "/zones/"+uuid.NewString()+"/dnssec/acknowledge-external-parent", map[string]any{"revision": 1}, 404, "not_found")

	// Signing only the default makes the family mixed below an external parent: refused until
	// the operator acknowledges.
	var e dfErr
	z.putDNSSEC(z.op, id, true, 13, 409, &e)
	if e.Code != "dnssec_external_parent_unacknowledged" || e.Message == "" {
		t.Fatalf("mixed unacknowledged: %+v", e)
	}

	// Permissions: viewers read, operators acknowledge.
	rev := z.revision(id)
	ack := base + "/acknowledge-external-parent"
	z.expectErr(z.view, "POST", ack, map[string]any{"revision": rev}, 403, "forbidden")
	z.expectErr(z.view, "PUT", base, map[string]any{"revision": rev, "enabled": true}, 403, "forbidden")
	z.expectErr(z.op, "POST", ack, map[string]any{"revision": rev - 1}, 409, "conflict") // stale
	if z.audit("acknowledgeExternalParent") != 0 {
		t.Fatal("a refused acknowledgement was audited")
	}
	z.must(z.op, "POST", ack, map[string]any{"revision": rev}, 200, &tr)
	if !tr.Parent.Acknowledged || tr.Parent.AcknowledgedBy == nil || *tr.Parent.AcknowledgedBy != "opal" || tr.Parent.AckRevision != rev || tr.Status != "acknowledged" {
		t.Fatalf("acknowledged trust: %+v", tr)
	}
	if z.audit("acknowledgeExternalParent") != 1 {
		t.Fatal("the acknowledgement was not audited")
	}

	// Now the default can be signed; the view stays unsigned (the per-view endpoints target one view).
	z.putDNSSEC(z.op, id, true, 13, 200, nil)
	var pv map[string]any
	z.must(z.view, "GET", "/zones/"+internal.ID+"/dnssec", nil, 200, &pv)
	if pv["enabled"] != false {
		t.Fatalf("signing the default signed the view: %+v", pv)
	}
	z.must(z.view, "GET", base+"/family-ds", nil, 200, &ds)
	if ds.Algorithm != 13 || ds.Count != 1 || len(ds.Desired) != 1 || ds.CountWithRetiring != 1 {
		t.Fatalf("family-ds after signing: %+v", ds)
	}
	for _, v := range ds.Views {
		switch v.ViewID {
		case id:
			if !v.Signed || v.ViewName != "default" || len(v.Pending) != 1 || v.Pending[0].Status != "pending" || v.Pending[0].DS != ds.Desired[0] || v.Active == nil || v.Retiring == nil {
				t.Fatalf("default view DS: %+v", v)
			}
		case internal.ID:
			if v.Signed || v.ViewName != "internal" || len(v.Pending)+len(v.Active)+len(v.Retiring) != 0 {
				t.Fatalf("internal view DS: %+v", v)
			}
		default:
			t.Fatalf("unknown view %s", v.ViewID)
		}
	}

	// Another algorithm on the second view is refused; the body names the other view.
	z.putDNSSEC(z.op, internal.ID, true, 8, 409, &e)
	if e.Code != "dnssec_algorithm_mismatch" || e.RequestedAlgorithm != 8 || len(e.Conflicts) != 1 || e.Conflicts[0].View != "default view" || e.Conflicts[0].Algorithm != 13 {
		t.Fatalf("algorithm mismatch: %+v", e)
	}
	z.must(z.view, "GET", "/zones/"+internal.ID+"/dnssec", nil, 200, &pv)
	if pv["enabled"] != false {
		t.Fatal("the refused change was applied")
	}
	// The same algorithm joins the union.
	z.putDNSSEC(z.op, internal.ID, true, 13, 200, nil)
	z.must(z.view, "GET", base+"/family-ds", nil, 200, &ds)
	if ds.Count != 2 || len(ds.Desired) != 2 {
		t.Fatalf("DS union of two views: %+v", ds)
	}
	z.must(z.view, "GET", base+"/trust", nil, 200, &tr)
	if tr.Mixed || tr.Status != "acknowledged" {
		t.Fatalf("trust of two signed views: %+v", tr)
	}
}

func TestZoneDNSSECTrustCellsAndHostedParent(t *testing.T) {
	z := newZVEnvSigning(t, true)
	ctx := context.Background()
	actor := auth.Actor{Type: "user", ID: "t", Name: "t"}

	pid, pviews := z.dfFamily("test.", map[string]string{"pv": "10.0.0.0/8"})
	cid, cviews := z.dfFamily("dyn.test.", map[string]string{"cv": "10.1.0.0/16"})
	pv, cv := pviews["pv"], cviews["cv"]

	// The grandparent "." is external: acknowledge it, then sign child family, then parent family.
	z.must(z.op, "POST", "/zones/"+pid+"/dnssec/acknowledge-external-parent", map[string]any{"revision": z.revision(pid)}, 200, nil)
	for _, s := range []string{cid, cv.ID, pid, pv.ID} {
		z.putDNSSEC(z.op, s, true, 13, 200, nil)
	}
	// Publish DS records of the child views in the parent views.
	publish := func(parentID, childID string) {
		t.Helper()
		pidU := uuid.MustParse(parentID)
		_, _ = z.zones.CreateRecord(ctx, actor, pidU, zone.RecordInput{Name: "dyn.test.", Type: "NS", TTL: 300, Data: "ns1.dyn.test."})
		rows, err := z.env.st.Pool.Query(ctx, "SELECT public_key, algorithm FROM dnssec_keys WHERE zone_id = $1 AND role = 'ksk'", childID)
		if err != nil {
			t.Fatal(err)
		}
		type k struct {
			pub string
			alg int16
		}
		var ks []k
		for rows.Next() {
			var x k
			if err := rows.Scan(&x.pub, &x.alg); err != nil {
				t.Fatal(err)
			}
			ks = append(ks, x)
		}
		rows.Close()
		for _, x := range ks {
			d := (&dns.DNSKEY{Hdr: dns.RR_Header{Name: "dyn.test.", Rrtype: dns.TypeDNSKEY, Class: dns.ClassINET}, Flags: 257, Protocol: 3, Algorithm: uint8(x.alg & 0xff), PublicKey: x.pub}).ToDS(dns.SHA256)
			if _, err := z.zones.CreateRecord(ctx, actor, pidU, zone.RecordInput{Name: "dyn.test.", Type: "DS", TTL: 300,
				Data: fmt.Sprintf("%d %d %d %s", d.KeyTag, d.Algorithm, d.DigestType, d.Digest)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	publish(pid, cid)
	publish(pid, cv.ID)
	publish(pv.ID, cv.ID)
	publish(pv.ID, cid)

	// The trust report of the child family: hosted parent and its cells.
	var tr dfTrust
	z.must(z.view, "GET", "/zones/"+cid+"/dnssec/trust", nil, 200, &tr)
	if tr.Parent.Kind != "hosted" || tr.Parent.ZoneID == nil || *tr.Parent.ZoneID != pid || tr.Parent.Name == nil || *tr.Parent.Name != "test." || tr.Status != "consistent" || len(tr.Cells) == 0 {
		t.Fatalf("hosted trust: %+v", tr)
	}
	var seen bool
	for _, c := range tr.Cells {
		if c.ParentViewID == pv.ID && c.ChildViewID == cv.ID {
			seen = true
			if c.Class != "ok" || c.ParentView != "pv" || c.ChildView != "cv" || c.Reason == "" || c.CIDRCount == 0 || len(c.ExampleCIDRs) == 0 {
				t.Fatalf("cell (pv, cv): %+v", c)
			}
		}
	}
	if !seen {
		t.Fatalf("no (pv, cv) cell: %+v", tr.Cells)
	}

	// A hosted parent is not acknowledged.
	var e dfErr
	z.must(z.op, "POST", "/zones/"+cid+"/dnssec/acknowledge-external-parent", map[string]any{"revision": z.revision(cid)}, 409, &e)
	if e.Code != "parent_hosted" {
		t.Fatalf("hosted acknowledgement: %+v", e)
	}
	if z.audit("acknowledgeExternalParent") != 1 { // only the parent family's
		t.Fatal("a refused acknowledgement was audited")
	}

	// Unsigning cv leaves 10.1.0.0/16 unsigned below pv's DS: bogus, structured in the body.
	z.putDNSSEC(z.op, cv.ID, false, 13, 409, &e)
	if e.Code != "dnssec_trust" || len(e.Cells) == 0 {
		t.Fatalf("trust refusal: %+v", e)
	}
	c := e.Cells[0]
	if c.Class != "bogus" || c.ChildViewID != cv.ID || c.ParentViewID != pv.ID || c.ChildView != "cv" || c.ParentView != "pv" || c.Reason == "" || c.CIDRCount == 0 || len(c.ExampleCIDRs) == 0 || c.ExampleCIDRs[0] != "10.1.0.0/16" {
		t.Fatalf("refusal cell: %+v", c)
	}
	var pvDNSSEC map[string]any
	z.must(z.view, "GET", "/zones/"+cv.ID+"/dnssec", nil, 200, &pvDNSSEC)
	if pvDNSSEC["enabled"] != true {
		t.Fatal("the refused change was applied")
	}
}
