package api_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/netip"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/piwi3910/nexora/e2e/harness"
	"github.com/piwi3910/nexora/mgmt/internal/api"
	"github.com/piwi3910/nexora/mgmt/internal/dnssec"
	"github.com/piwi3910/nexora/mgmt/internal/secrets"
	"github.com/piwi3910/nexora/mgmt/internal/zone"
)

type zvEnv struct {
	t        *testing.T
	env      *apiEnv
	op, view *client
	admin    *client
	zones    *zone.Service
	blockers []zone.Blocker // what the fake capability gate reports
	gateRuns int
}

type zvErr struct {
	Code     string `json:"code"`
	Message  string `json:"message"`
	Blockers []struct {
		Kind    string   `json:"kind"`
		ID      string   `json:"id"`
		Name    string   `json:"name"`
		Missing []string `json:"missing"`
		Reason  string   `json:"reason"`
	} `json:"blockers"`
}

type zvView struct {
	ID             string   `json:"id"`
	FamilyID       string   `json:"family_id"`
	Name           string   `json:"name"`
	IsDefault      bool     `json:"is_default"`
	Kind           string   `json:"kind"`
	State          string   `json:"state"`
	MatchCIDRs     []string `json:"match_cidrs"`
	Revision       int64    `json:"revision"`
	ConfigRevision int64    `json:"config_revision"`
}

type zvList struct {
	Items []zvView `json:"items"`
}

type zvPreview struct {
	Address     string   `json:"address"`
	View        zvView   `json:"view"`
	MatchedCIDR *string  `json:"matched_cidr"`
	QueryACL    struct { //nolint:revive
		Allowed bool     `json:"allowed"`
		Source  string   `json:"source"`
		CIDRs   []string `json:"cidrs"`
	} `json:"query_acl"`
}

func newZVEnv(t *testing.T) *zvEnv { return newZVEnvSigning(t, false) }

// newZVEnvSigning is newZVEnv with the real DNSSEC signer and activation trust check when signing.
func newZVEnvSigning(t *testing.T, signing bool) *zvEnv {
	t.Helper()
	box, err := secrets.Open(secrets.Config{KEKFile: harness.WriteKEK(t)})
	if err != nil {
		t.Fatal(err)
	}
	z := &zvEnv{t: t}
	op, viewer, env := roleClientsWith(t, func(d *api.Deps) {
		d.Secrets, d.TSIGKeys.Box = box, box
		z.zones = d.Zones
		d.Zones.ActivationTrust = func(context.Context, pgx.Tx, uuid.UUID) error { return nil }
		if signing {
			d.Zones.Signer, d.Zones.Now = &dnssec.Store{Box: box}, time.Now
			d.ZoneDNSSEC.Box = box
			d.Zones.ActivationTrust = dnssec.CheckActivationTrust
		}
		d.Zones.SplitDNSGate = func(context.Context, pgx.Tx, *uuid.UUID) ([]zone.Blocker, error) {
			z.gateRuns++
			return z.blockers, nil
		}
	})
	z.env, z.op, z.view = env, op, viewer
	z.admin = env.client(t)
	if code := z.admin.do("POST", "/auth/login", map[string]string{"username": "admin", "password": "admin-password-1"}, nil); code != 200 {
		t.Fatalf("admin login = %d", code)
	}
	return z
}

func (z *zvEnv) must(c *client, method, path string, body any, want int, out any) {
	z.t.Helper()
	if code := c.do(method, path, body, out); code != want {
		z.t.Fatalf("%s %s = %d, want %d (%+v)", method, path, code, want, out)
	}
}

func (z *zvEnv) expectErr(c *client, method, path string, body any, status int, code string) zvErr {
	z.t.Helper()
	var e zvErr
	if got := c.do(method, path, body, &e); got != status || (code != "" && e.Code != code) {
		z.t.Fatalf("%s %s = %d %+v, want %d %s", method, path, got, e, status, code)
	}
	return e
}

func (z *zvEnv) tsigKey(name string) string {
	z.t.Helper()
	var k map[string]any
	secret := base64.StdEncoding.EncodeToString([]byte("zone-views-secret-" + name))
	z.must(z.admin, "POST", "/tsig-keys", map[string]any{"name": name, "algorithm": "hmac-sha256", "secret": secret}, 201, &k)
	return k["id"].(string)
}

func (z *zvEnv) zone(name string) map[string]any {
	z.t.Helper()
	var out map[string]any
	z.must(z.op, "POST", "/zones", map[string]any{"name": name, "kind": "primary", "soa": map[string]any{"mname": "ns." + name, "rname": "h." + name},
		"nameservers": []string{"ns." + name}}, 201, &out)
	return out
}

func (z *zvEnv) createView(zoneID, name string, cidrs ...string) zvView {
	z.t.Helper()
	var v zvView
	z.must(z.op, "POST", "/zones/"+zoneID+"/views", map[string]any{"name": name, "cidrs": cidrs, "clone_default": true}, 201, &v)
	return v
}

func (z *zvEnv) audit(action string) int {
	z.t.Helper()
	var n int
	if err := z.env.st.Pool.QueryRow(z.env.ctx, "SELECT count(*) FROM audit_log WHERE action = $1", action).Scan(&n); err != nil {
		z.t.Fatal(err)
	}
	return n
}

func zvRev(v any) int64 { return int64(v.(float64)) }

// setTransfer gives a zone the explicit transfer settings a split family needs.
func (z *zvEnv) setTransfer(zoneID string, revision int64, keyID string) {
	z.t.Helper()
	z.must(z.op, "PATCH", "/zones/"+zoneID, map[string]any{"revision": revision,
		"transfer": map[string]any{"allow_cidrs": []string{"192.0.2.0/24"}, "tsig_key_id": keyID}}, 200, nil)
}

func TestZoneViewsCRUDPermissionsAndErrors(t *testing.T) {
	z := newZVEnv(t)
	def := z.zone("split.test.")
	id := def["id"].(string)
	base := "/zones/" + id + "/views"

	// A zone without views: the default is the only entry, and /zones carries view_count 0.
	var list zvList
	z.must(z.view, "GET", base, nil, 200, &list)
	if len(list.Items) != 1 || !list.Items[0].IsDefault || list.Items[0].Name != "default" || list.Items[0].ID != id || list.Items[0].State != "active" {
		t.Fatalf("views of a plain zone: %+v", list)
	}

	// Permissions: viewers read and preview, operators write.
	z.expectErr(z.view, "POST", base, map[string]any{"name": "lan", "cidrs": []string{"10.0.0.0/8"}, "clone_default": true}, 403, "forbidden")
	z.expectErr(z.view, "PATCH", base+"/"+id, map[string]any{"revision": 1}, 403, "forbidden")
	z.expectErr(z.view, "DELETE", base+"/"+id+"?revision=1", nil, 403, "forbidden")
	z.expectErr(z.view, "POST", base+"/"+id+"/activate", map[string]any{"revision": 1}, 403, "forbidden")
	z.expectErr(z.view, "PUT", "/zones/"+id+"/engine-group", map[string]any{"revision": 1, "engine_group_id": nil}, 403, "forbidden")
	key := uuid.NewString()
	z.expectErr(z.view, "PUT", base+"/"+id+"/transfer-keys/"+key, map[string]any{"revision": 1}, 403, "forbidden")
	z.expectErr(z.view, "DELETE", base+"/"+id+"/transfer-keys/"+key+"?revision=1", nil, 403, "forbidden")
	z.must(z.view, "POST", base+"/preview", map[string]any{"address": "10.1.1.1"}, 200, nil)
	z.must(z.view, "GET", "/zones/"+id+"/transfer-bindings", nil, 200, nil)
	z.must(z.view, "GET", base+"/"+id, nil, 200, nil)

	// Create: staged, cloned records, family fields.
	lan := z.createView(id, "lan", "10.0.0.0/8")
	if lan.State != "staged" || lan.IsDefault || lan.FamilyID != id || lan.Kind != "primary" || len(lan.MatchCIDRs) != 1 || lan.MatchCIDRs[0] != "10.0.0.0/8" {
		t.Fatalf("created view: %+v", lan)
	}
	var recs struct{ Items []map[string]any }
	z.must(z.view, "GET", "/zones/"+lan.ID+"/records", nil, 200, &recs)
	if len(recs.Items) != 1 || recs.Items[0]["type"] != "NS" {
		t.Fatalf("clone_default copied %v", recs.Items)
	}

	// Error mapping: ValidationError -> 400 with its code, ConflictError -> 409 with its code.
	z.expectErr(z.op, "POST", base, map[string]any{"name": "Bad Name", "cidrs": []string{"10.9.0.0/16"}, "clone_default": true}, 400, "invalid_view_name")
	z.expectErr(z.op, "POST", base, map[string]any{"name": "x", "cidrs": []string{"nonsense"}, "clone_default": true}, 400, "invalid_cidr")
	z.expectErr(z.op, "POST", base, map[string]any{"name": "x", "cidrs": []string{"::ffff:10.0.0.0/104"}, "clone_default": true}, 400, "mapped_v6_cidr")
	z.expectErr(z.op, "POST", base, map[string]any{"name": "x", "cidrs": []string{}, "clone_default": true}, 400, "view_needs_cidr")
	z.expectErr(z.op, "POST", base, map[string]any{"name": "x", "cidrs": []string{"10.9.0.0/16"}}, 400, "nameservers_needed")
	z.expectErr(z.op, "POST", base, map[string]any{"name": "x", "cidrs": []string{"10.9.0.0/16"}, "kind": "secondary", "clone_default": true}, 400, "invalid_view")
	z.expectErr(z.op, "POST", base, map[string]any{"name": "lan2", "cidrs": []string{"10.0.0.0/8"}, "clone_default": true}, 409, "duplicate_prefix")
	z.expectErr(z.op, "POST", base, map[string]any{"name": "lan", "cidrs": []string{"10.9.0.0/16"}, "clone_default": true}, 409, "view_name_taken")
	z.expectErr(z.op, "POST", "/zones/"+lan.ID+"/views", map[string]any{"name": "nested", "cidrs": []string{"10.9.0.0/16"}, "clone_default": true}, 400, "not_a_family")
	z.expectErr(z.op, "POST", "/zones/"+uuid.NewString()+"/views", map[string]any{"name": "x", "cidrs": []string{"10.9.0.0/16"}, "clone_default": true}, 404, "not_found")

	// A view of another family is not found under this one.
	other := z.zone("other.test.")
	z.expectErr(z.op, "GET", base+"/"+other["id"].(string), nil, 404, "not_found")

	// Update: revision, label and matcher.
	upd := map[string]any{"revision": lan.Revision, "name": "office", "cidrs": []string{"10.0.0.0/8", "172.16.0.0/12"}}
	var updated zvView
	z.must(z.op, "PATCH", base+"/"+lan.ID, upd, 200, &updated)
	if updated.Name != "office" || len(updated.MatchCIDRs) != 2 || updated.ConfigRevision <= lan.ConfigRevision {
		t.Fatalf("updated view: %+v", updated)
	}
	z.expectErr(z.op, "PATCH", base+"/"+lan.ID, upd, 409, "conflict") // stale revision
	z.expectErr(z.op, "PATCH", base+"/"+id, map[string]any{"revision": 1, "name": "x"}, 400, "not_a_view")
	z.expectErr(z.op, "PATCH", base+"/"+lan.ID, map[string]any{"revision": updated.Revision, "cidrs": []string{"::ffff:10.0.0.0/104"}}, 400, "mapped_v6_cidr")
	second := z.createView(id, "dmz", "192.168.0.0/16")
	z.expectErr(z.op, "PATCH", base+"/"+second.ID, map[string]any{"revision": second.Revision, "cidrs": []string{"172.16.0.0/12"}}, 409, "duplicate_prefix")

	// /zones lists the default only, with view_count and the new family fields.
	var zones []map[string]any
	z.must(z.view, "GET", "/zones", nil, 200, &zones)
	count := -1
	for _, row := range zones {
		if row["id"] == id {
			count = int(row["view_count"].(float64))
			if row["view_of"] != nil || row["state"] != "active" {
				t.Fatalf("default row: %v", row)
			}
		}
		if row["id"] == lan.ID {
			t.Fatalf("a named view is listed as a logical zone")
		}
	}
	if count != 2 {
		t.Fatalf("view_count = %d, want 2", count)
	}
	var viewRow map[string]any
	z.must(z.view, "GET", "/zones/"+lan.ID, nil, 200, &viewRow)
	if viewRow["view_of"] != id || viewRow["view_name"] != "office" || viewRow["state"] != "staged" || viewRow["view_count"].(float64) != 0 {
		t.Fatalf("view as zone: %v", viewRow)
	}

	// Delete: stale revision conflicts, then success; the default cannot be deleted as a view.
	z.expectErr(z.op, "DELETE", base+"/"+second.ID+"?revision=999", nil, 409, "conflict")
	z.expectErr(z.op, "DELETE", base+"/"+id+"?revision=1", nil, 400, "not_a_view")
	z.must(z.op, "DELETE", fmt.Sprintf("%s/%s?revision=%d", base, second.ID, second.Revision), nil, 204, nil)
	z.expectErr(z.op, "GET", base+"/"+second.ID, nil, 404, "not_found")

	for _, a := range []string{"createZoneView", "updateZoneView", "deleteZoneView"} {
		if z.audit(a) == 0 {
			t.Errorf("no audit row for %s", a)
		}
	}
}

func TestZoneViewsTooManyAndCascadeDelete(t *testing.T) {
	z := newZVEnv(t)
	def := z.zone("many.test.")
	id := def["id"].(string)

	// Deleting a default with views needs an explicit cascade.
	first := z.createView(id, "v0", "10.0.0.0/32")
	var cur map[string]any
	z.must(z.op, "GET", "/zones/"+id, nil, 200, &cur)
	rev := zvRev(cur["revision"])
	z.expectErr(z.op, "DELETE", fmt.Sprintf("/zones/%s?revision=%d", id, rev), nil, 409, "family_has_views")
	z.expectErr(z.op, "DELETE", fmt.Sprintf("/zones/%s?revision=%d&cascade=false", id, rev), nil, 409, "family_has_views")

	for i := 1; i < zone.MaxNamedViews; i++ {
		z.createView(id, fmt.Sprintf("v%d", i), fmt.Sprintf("10.0.%d.0/24", i))
	}
	z.expectErr(z.op, "POST", "/zones/"+id+"/views", map[string]any{"name": "one-too-many", "cidrs": []string{"203.0.113.0/24"}, "clone_default": true}, 409, "too_many_views")

	z.expectErr(z.view, "DELETE", fmt.Sprintf("/zones/%s?revision=%d&cascade=true", id, rev), nil, 403, "forbidden")
	z.must(z.op, "GET", "/zones/"+id, nil, 200, &cur)
	rev = zvRev(cur["revision"])
	z.must(z.op, "DELETE", fmt.Sprintf("/zones/%s?revision=%d&cascade=true", id, rev), nil, 204, nil)
	z.expectErr(z.op, "GET", "/zones/"+id, nil, 404, "not_found")
	z.expectErr(z.op, "GET", "/zones/"+first.ID, nil, 404, "not_found")
	var left int
	if err := z.env.st.Pool.QueryRow(z.env.ctx, "SELECT count(*) FROM zones WHERE name = 'many.test.'").Scan(&left); err != nil || left != 0 {
		t.Fatalf("rows left after cascade: %d %v", left, err)
	}
	if z.audit("deleteZoneFamily") != 1 {
		t.Fatalf("cascade delete audit rows = %d, want 1", z.audit("deleteZoneFamily"))
	}
}

func TestZoneViewsActivationGateAndPreview(t *testing.T) {
	z := newZVEnv(t)
	def := z.zone("gate.test.")
	id := def["id"].(string)
	base := "/zones/" + id + "/views"
	lan := z.createView(id, "lan", "10.0.0.0/8")
	mgmt := z.createView(id, "mgmt", "10.1.0.0/16")

	// A split family needs explicit transfer settings before any view is active.
	z.expectErr(z.op, "POST", base+"/"+lan.ID+"/activate", map[string]any{"revision": lan.Revision}, 400, "split_settings")
	var st zvView
	z.must(z.op, "GET", base+"/"+lan.ID, nil, 200, &st)
	if st.State != "staged" {
		t.Fatalf("refused activation changed the state: %+v", st)
	}
	var cur map[string]any
	for _, v := range []struct {
		id, key string
	}{{id, z.tsigKey("def.")}, {lan.ID, z.tsigKey("lan.")}, {mgmt.ID, z.tsigKey("mgmt.")}} {
		z.must(z.op, "GET", "/zones/"+v.id, nil, 200, &cur)
		z.setTransfer(v.id, zvRev(cur["revision"]), v.key)
	}
	z.must(z.op, "GET", base+"/"+lan.ID, nil, 200, &lan)
	z.must(z.op, "GET", base+"/"+mgmt.ID, nil, 200, &mgmt)

	// Before activation, staged views take no part: everyone gets the default.
	var pv zvPreview
	z.must(z.view, "POST", base+"/preview", map[string]any{"address": "10.1.2.3"}, 200, &pv)
	if !pv.View.IsDefault || pv.MatchedCIDR != nil {
		t.Fatalf("staged views must not select: %+v", pv)
	}

	// The capability gate refuses with blockers: kind, id, name, missing.
	z.blockers = []zone.Blocker{{Kind: "engine", ID: "e-1", Name: "node-a", Missing: []string{"split_dns.v1"}},
		{Kind: "instance", ID: "mgmt-0", Missing: []string{"split_dns.v1", "other"}}}
	e := z.expectErr(z.op, "POST", base+"/"+lan.ID+"/activate", map[string]any{"revision": lan.Revision}, 409, "split_dns_incompatible")
	if len(e.Blockers) != 2 || e.Blockers[0].Kind != "engine" || e.Blockers[0].ID != "e-1" || e.Blockers[0].Name != "node-a" ||
		len(e.Blockers[0].Missing) != 1 || e.Blockers[0].Missing[0] != "split_dns.v1" ||
		e.Blockers[1].Kind != "instance" || len(e.Blockers[1].Missing) != 2 {
		t.Fatalf("blockers: %+v", e.Blockers)
	}
	z.must(z.op, "GET", base+"/"+lan.ID, nil, 200, &st)
	if st.State != "staged" {
		t.Fatalf("gate refusal left the view %s", st.State)
	}
	if z.audit("activateZoneView") != 0 {
		t.Fatal("a refused activation was audited as done")
	}

	// Stale revision, wrong family, then success.
	z.blockers = nil
	z.expectErr(z.op, "POST", base+"/"+lan.ID+"/activate", map[string]any{"revision": lan.Revision + 50}, 409, "conflict")
	z.expectErr(z.op, "POST", base+"/"+id+"/activate", map[string]any{"revision": 1}, 400, "not_a_view")
	var act zvView
	z.must(z.op, "POST", base+"/"+lan.ID+"/activate", map[string]any{"revision": lan.Revision}, 200, &act)
	if act.State != "active" || act.ConfigRevision <= lan.ConfigRevision {
		t.Fatalf("activated: %+v", act)
	}
	z.expectErr(z.op, "POST", base+"/"+lan.ID+"/activate", map[string]any{"revision": act.Revision}, 409, "view_state")
	z.must(z.op, "GET", base+"/"+mgmt.ID, nil, 200, &mgmt)
	z.must(z.op, "POST", base+"/"+mgmt.ID+"/activate", map[string]any{"revision": mgmt.Revision}, 200, &act)
	if z.gateRuns == 0 || z.audit("activateZoneView") != 2 {
		t.Fatalf("gate runs %d, activation audit rows %d", z.gateRuns, z.audit("activateZoneView"))
	}

	// Preview: nested CIDRs pick the longest prefix; mapped IPv4 is looked up as IPv4.
	for _, c := range []struct {
		in, want, view, matched string
	}{
		{"10.1.2.3", "10.1.2.3", "mgmt", "10.1.0.0/16"},
		{"10.2.3.4", "10.2.3.4", "lan", "10.0.0.0/8"},
		{"::ffff:10.1.2.3", "10.1.2.3", "mgmt", "10.1.0.0/16"},
		{"::ffff:10.2.3.4", "10.2.3.4", "lan", "10.0.0.0/8"},
		{"8.8.8.8", "8.8.8.8", "default", ""},
		{"2001:db8::1", "2001:db8::1", "default", ""},
	} {
		var p zvPreview
		z.must(z.view, "POST", base+"/preview", map[string]any{"address": c.in}, 200, &p)
		got := ""
		if p.MatchedCIDR != nil {
			got = *p.MatchedCIDR
		}
		if p.Address != c.want || p.View.Name != c.view || got != c.matched || p.View.FamilyID != id {
			t.Errorf("preview %s = %+v matched %q, want %s via %q", c.in, p, got, c.view, c.matched)
		}
	}
	z.expectErr(z.view, "POST", base+"/preview", map[string]any{"address": "not-an-ip"}, 400, "invalid_address")

	// Query ACL: the global authoritative list unless the selected view has its own.
	var ac map[string]any
	z.must(z.view, "GET", "/access-control", nil, 200, &ac)
	var p zvPreview
	z.must(z.view, "POST", base+"/preview", map[string]any{"address": "8.8.8.8"}, 200, &p)
	if p.QueryACL.Source != "access_control" || len(p.QueryACL.CIDRs) != len(ac["authoritative_allow_cidrs"].([]any)) {
		t.Fatalf("default ACL: %+v vs %v", p.QueryACL, ac["authoritative_allow_cidrs"])
	}
	z.must(z.op, "GET", "/zones/"+mgmt.ID, nil, 200, &cur)
	z.must(z.op, "PATCH", "/zones/"+mgmt.ID, map[string]any{"revision": cur["revision"], "allow_query_cidrs": []string{"10.1.5.0/24"}}, 200, nil)
	z.must(z.view, "POST", base+"/preview", map[string]any{"address": "10.1.5.9"}, 200, &p)
	if p.View.Name != "mgmt" || p.QueryACL.Source != "zone" || !p.QueryACL.Allowed || len(p.QueryACL.CIDRs) != 1 {
		t.Fatalf("allowed by the view ACL: %+v", p)
	}
	z.must(z.view, "POST", base+"/preview", map[string]any{"address": "10.1.6.9"}, 200, &p)
	if p.View.Name != "mgmt" || p.QueryACL.Source != "zone" || p.QueryACL.Allowed {
		t.Fatalf("denied by the view ACL, never another view: %+v", p)
	}
}

func TestZoneViewsEngineGroupAndTransferBindings(t *testing.T) {
	z := newZVEnv(t)
	def := z.zone("grp.test.")
	id := def["id"].(string)
	base := "/zones/" + id + "/views"
	lan := z.createView(id, "lan", "10.0.0.0/8")
	dmz := z.createView(id, "dmz", "192.168.0.0/16")

	var group uuid.UUID
	if err := z.env.st.Pool.QueryRow(z.env.ctx, `INSERT INTO engine_groups (name) VALUES ('edge') RETURNING id`).Scan(&group); err != nil {
		t.Fatal(err)
	}
	var cur map[string]any
	z.must(z.op, "GET", "/zones/"+id, nil, 200, &cur)
	rev := zvRev(cur["revision"])
	path := "/zones/" + id + "/engine-group"
	z.expectErr(z.op, "PUT", path, map[string]any{"revision": rev, "engine_group_id": uuid.NewString()}, 422, "engine_group_not_found")
	z.expectErr(z.op, "PUT", path, map[string]any{"revision": rev + 7, "engine_group_id": group}, 409, "conflict")
	var moved zvList
	z.must(z.op, "PUT", path, map[string]any{"revision": rev, "engine_group_id": group}, 200, &moved)
	if len(moved.Items) != 3 || !moved.Items[0].IsDefault {
		t.Fatalf("family after the move: %+v", moved)
	}
	var row map[string]any
	for _, v := range moved.Items {
		z.must(z.op, "GET", "/zones/"+v.ID, nil, 200, &row)
		if row["engine_group_id"] != group.String() {
			t.Fatalf("view %s not moved: %v", v.Name, row["engine_group_id"])
		}
	}
	if z.audit("setZoneFamilyEngineGroup") != 1 {
		t.Fatal("engine group move not audited")
	}
	z.expectErr(z.op, "PUT", "/zones/"+lan.ID+"/engine-group", map[string]any{"revision": 1, "engine_group_id": nil}, 400, "not_a_family")

	// Transfer-key bindings: bind, list, one view per key, idempotent, unbind.
	k1 := z.tsigKey("bind1.")
	k2 := z.tsigKey("bind2.")
	bind := func(view zvView, key string, rev int64) (int, zvErr) {
		var e zvErr
		code := z.op.do("PUT", base+"/"+view.ID+"/transfer-keys/"+key, map[string]any{"revision": rev}, &e)
		return code, e
	}
	var v zvView
	z.must(z.op, "GET", base+"/"+lan.ID, nil, 200, &lan)
	z.must(z.op, "PUT", base+"/"+lan.ID+"/transfer-keys/"+k1, map[string]any{"revision": lan.Revision}, 200, &v)
	z.must(z.op, "PUT", base+"/"+lan.ID+"/transfer-keys/"+k1, map[string]any{"revision": v.Revision}, 200, &v) // idempotent
	z.must(z.op, "GET", base+"/"+dmz.ID, nil, 200, &dmz)
	if code, e := bind(dmz, k1, dmz.Revision); code != 409 || e.Code != "tsig_key_bound" {
		t.Fatalf("key bound to two views: %d %+v", code, e)
	}
	if code, e := bind(dmz, k1, dmz.Revision+40); code != 409 || e.Code != "conflict" {
		t.Fatalf("stale bind: %d %+v", code, e)
	}
	if code, e := bind(dmz, uuid.NewString(), dmz.Revision); code < 400 || code == 500 {
		t.Fatalf("unknown key: %d %+v", code, e)
	}
	z.must(z.op, "PUT", base+"/"+id+"/transfer-keys/"+k2, map[string]any{"revision": zvRev(cur["revision"]) + 1}, 200, nil) // the default can hold a binding too
	var bs struct {
		Items []struct {
			ViewID string `json:"view_id"`
			KeyID  string `json:"key_id"`
		}
	}
	z.must(z.view, "GET", "/zones/"+id+"/transfer-bindings", nil, 200, &bs)
	if len(bs.Items) != 2 {
		t.Fatalf("bindings: %+v", bs)
	}
	got := map[string]string{}
	for _, b := range bs.Items {
		got[b.KeyID] = b.ViewID
	}
	if got[k1] != lan.ID || got[k2] != id {
		t.Fatalf("bindings: %+v", got)
	}
	z.must(z.op, "GET", base+"/"+lan.ID, nil, 200, &lan)
	z.expectErr(z.op, "DELETE", fmt.Sprintf("%s/%s/transfer-keys/%s?revision=%d", base, lan.ID, k1, lan.Revision+40), nil, 409, "conflict")
	z.must(z.op, "DELETE", fmt.Sprintf("%s/%s/transfer-keys/%s?revision=%d", base, lan.ID, k1, lan.Revision), nil, 200, nil)
	z.must(z.view, "GET", "/zones/"+id+"/transfer-bindings", nil, 200, &bs)
	if len(bs.Items) != 1 {
		t.Fatalf("bindings after unbind: %+v", bs)
	}
	for _, a := range []string{"bindZoneTransferKey", "unbindZoneTransferKey"} {
		if z.audit(a) == 0 {
			t.Errorf("no audit row for %s", a)
		}
	}
}

// The engine-group move of a split family runs the capability gate for the target group.
func TestZoneViewsEngineGroupMoveGated(t *testing.T) {
	z := newZVEnv(t)
	id := z.zone("moved.test.")["id"].(string)
	lan := z.createView(id, "lan", "10.0.0.0/8")
	// Activate through the service so the HTTP gate stays the thing under test; the family is split afterwards.
	if _, err := z.env.st.Pool.Exec(z.env.ctx, "UPDATE zones SET state = 'active' WHERE id = $1", lan.ID); err != nil {
		t.Fatal(err)
	}
	var group uuid.UUID
	if err := z.env.st.Pool.QueryRow(z.env.ctx, `INSERT INTO engine_groups (name) VALUES ('old') RETURNING id`).Scan(&group); err != nil {
		t.Fatal(err)
	}
	var cur map[string]any
	z.must(z.op, "GET", "/zones/"+id, nil, 200, &cur)
	z.blockers = []zone.Blocker{{Kind: "engine", ID: "e-9", Name: "old-node", Missing: []string{"split_dns.v1"}}}
	e := z.expectErr(z.op, "PUT", "/zones/"+id+"/engine-group", map[string]any{"revision": cur["revision"], "engine_group_id": group}, http.StatusConflict, "split_dns_incompatible")
	if len(e.Blockers) != 1 || e.Blockers[0].Name != "old-node" || e.Blockers[0].Kind != "engine" || len(e.Blockers[0].Missing) != 1 {
		t.Fatalf("blockers: %+v", e.Blockers)
	}
	z.blockers = nil
	z.must(z.op, "PUT", "/zones/"+id+"/engine-group", map[string]any{"revision": cur["revision"], "engine_group_id": group}, 200, nil)
}

// TestZoneViewActivationTrustCells proves activateZoneView's 409 dnssec_trust carries the same
// structured cells as updateZoneDnssec, and that the refused activation changes nothing.
func TestZoneViewActivationTrustCells(t *testing.T) {
	z := newZVEnv(t)
	def := z.zone("trust.test.")
	id := def["id"].(string)
	base := "/zones/" + id + "/views"
	lan := z.createView(id, "lan", "10.0.0.0/8")
	var cur map[string]any
	for _, v := range []struct{ id, key string }{{id, z.tsigKey("def.")}, {lan.ID, z.tsigKey("lan.")}} {
		z.must(z.op, "GET", "/zones/"+v.id, nil, 200, &cur)
		z.setTransfer(v.id, zvRev(cur["revision"]), v.key)
	}
	z.must(z.op, "GET", base+"/"+lan.ID, nil, 200, &lan)

	cell := dnssec.TrustCell{
		ParentViewID: uuid.New(), ChildViewID: uuid.New(), ParentView: "default", ChildView: "lan",
		Class: "bogus", Reason: "the child is unsigned below a DS", CIDRs: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}, CIDRCount: 1,
	}
	cause := &dnssec.TrustError{Kind: dnssec.ErrTrustCells, Cells: []dnssec.TrustCell{cell}}
	z.zones.ActivationTrust = func(context.Context, pgx.Tx, uuid.UUID) error {
		return &zone.ConflictError{Code: zone.ErrDNSSECTrust.Code, Message: cause.Error(), Cause: cause}
	}
	var e struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Cells   []struct {
			Class        string   `json:"class"`
			ChildView    string   `json:"child_view"`
			ParentView   string   `json:"parent_view"`
			ChildViewID  string   `json:"child_view_id"`
			CIDRCount    int      `json:"cidr_count"`
			ExampleCIDRs []string `json:"example_cidrs"`
		} `json:"cells"`
	}
	z.must(z.op, "POST", base+"/"+lan.ID+"/activate", map[string]any{"revision": lan.Revision}, 409, &e)
	if e.Code != "dnssec_trust" || len(e.Cells) != 1 {
		t.Fatalf("activation refusal: %+v", e)
	}
	if c := e.Cells[0]; c.Class != "bogus" || c.ChildView != "lan" || c.ParentView != "default" || c.ChildViewID != cell.ChildViewID.String() ||
		c.CIDRCount != 1 || len(c.ExampleCIDRs) != 1 || c.ExampleCIDRs[0] != "10.0.0.0/8" {
		t.Fatalf("cell: %+v", c)
	}
	var st zvView
	z.must(z.op, "GET", base+"/"+lan.ID, nil, 200, &st)
	if st.State != "staged" || z.audit("activateZoneView") != 0 {
		t.Fatalf("refused activation: state %s, audit rows %d", st.State, z.audit("activateZoneView"))
	}
}
