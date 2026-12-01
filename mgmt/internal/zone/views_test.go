package zone_test

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/piwi3910/nexora/mgmt/internal/store"
	"github.com/piwi3910/nexora/mgmt/internal/zone"
)

// fakeGate is a split-DNS capability gate whose verdict the test controls.
type fakeGate struct {
	blockers []zone.Blocker
	groups   []*uuid.UUID
}

func (g *fakeGate) check(_ context.Context, _ pgx.Tx, group *uuid.UUID) ([]zone.Blocker, error) {
	g.groups = append(g.groups, group)
	return g.blockers, nil
}

// fx is a split-DNS test fixture: a service with a fake gate and helpers.
type fx struct {
	t    *testing.T
	s    *zone.Service
	gate *fakeGate
}

func newFx(t *testing.T) *fx {
	t.Helper()
	f := &fx{t: t, s: newService(t), gate: &fakeGate{}}
	f.s.SplitDNSGate = f.gate.check
	f.s.ActivationTrust = func(context.Context, pgx.Tx, uuid.UUID) error { return nil }
	return f
}

func (f *fx) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fx) get(id uuid.UUID) *zone.Zone {
	f.t.Helper()
	z, err := f.s.GetZone(context.Background(), id)
	f.must(err)
	return z
}

func (f *fx) key(name string) uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	f.must(f.s.Store.Pool.QueryRow(context.Background(),
		`INSERT INTO tsig_keys (name, algorithm, secret_envelope) VALUES ($1, 'hmac-sha256', $2) RETURNING id`,
		name, []byte("NXE1-test-envelope")).Scan(&id))
	return id
}

func (f *fx) group(name string) uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	f.must(f.s.Store.Pool.QueryRow(context.Background(), `INSERT INTO engine_groups (name) VALUES ($1) RETURNING id`, name).Scan(&id))
	return id
}

// transfer sets explicit transfer peers and a TSIG key on zone id.
func (f *fx) transfer(id uuid.UUID, cidr string, key uuid.UUID) *zone.Zone {
	f.t.Helper()
	z, err := f.s.UpdateZone(context.Background(), actor, id, zone.UpdateZoneInput{
		Revision: f.get(id).Revision, Transfer: &zone.TransferInput{AllowCIDRs: []string{cidr}, TSIGKeyID: &key},
	})
	f.must(err)
	return z
}

func (f *fx) view(familyID uuid.UUID, name string, cidrs ...string) *zone.Zone {
	f.t.Helper()
	v, err := f.s.CreateView(context.Background(), actor, familyID, zone.CreateViewInput{Name: name, CIDRs: cidrs, Nameservers: []string{"ns1.example.com."}})
	f.must(err)
	return v
}

func (f *fx) activate(id uuid.UUID) (*zone.Zone, error) {
	return f.s.ActivateView(context.Background(), actor, id, f.get(id).Revision)
}

// splitReady returns a default and a named view "internal" with explicit transfer settings, ready
// to activate.
func splitReady(t *testing.T) (f *fx, def, view *zone.Zone, k1, k2 uuid.UUID) {
	t.Helper()
	f = newFx(t)
	def = createZone(t, f.s, "example.com.")
	k1, k2 = f.key("xfr-default."), f.key("xfr-internal.")
	def = f.transfer(def.ID, "192.0.2.0/24", k1)
	view = f.view(def.ID, "internal", "192.168.10.0/24")
	view = f.transfer(view.ID, "192.0.2.0/24", k2)
	return f, def, view, k1, k2
}

func recordSet(t *testing.T, s *zone.Service, id uuid.UUID) map[string]uuid.UUID {
	t.Helper()
	recs, _, err := s.ListRecords(context.Background(), id, "", "", "", 1000)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]uuid.UUID{}
	for _, r := range recs {
		out[r.Name+" "+r.Type+" "+r.Data] = r.ID
	}
	return out
}

func prefixes(ss ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(ss))
	for i, s := range ss {
		out[i] = netip.MustParsePrefix(s)
	}
	return out
}

func TestViewLifecycleCloneAndIndependence(t *testing.T) {
	ctx := context.Background()
	f := newFx(t)
	def := createZone(t, f.s, "example.com.")
	_, err := f.s.CreateRecord(ctx, actor, def.ID, zone.RecordInput{Name: "www.example.com.", Type: "A", TTL: 300, Data: "203.0.113.50"})
	f.must(err)

	versions, _ := published(t, f.s)
	v, err := f.s.CreateView(ctx, actor, def.ID, zone.CreateViewInput{Name: "internal",
		CIDRs: []string{"192.168.10.5/24", "10.20.0.0/16", "fd20::/48", "10.20.0.0/16"}, CloneFromDefault: true})
	f.must(err)
	if v.State != zone.ZoneStateStaged || v.ViewOf == nil || *v.ViewOf != def.ID || v.ViewName != "internal" || v.Name != def.Name || v.Kind != "primary" {
		t.Fatalf("new view = %+v", v)
	}
	if got := v.MatchCIDRs; !slices.Equal(got, prefixes("10.20.0.0/16", "192.168.10.0/24", "fd20::/48")) {
		t.Fatalf("view CIDRs (masked, de-duplicated, sorted) = %v", got)
	}
	if after, actions := published(t, f.s); after != versions+1 || actions[len(actions)-1] != "createZoneView" {
		t.Fatalf("create view: versions %d->%d, actions %v; want one version and createZoneView", versions, after, actions)
	}
	if d := f.get(def.ID); d.ViewCount != 1 || d.ConfigRevision <= def.ConfigRevision {
		t.Fatalf("default after view create: view_count=%d config_revision %d->%d", d.ViewCount, def.ConfigRevision, d.ConfigRevision)
	}

	// The clone has the same records under new IDs.
	dr, vr := recordSet(t, f.s, def.ID), recordSet(t, f.s, v.ID)
	if len(dr) != 2 || len(vr) != len(dr) {
		t.Fatalf("records default=%v clone=%v", dr, vr)
	}
	for k, id := range vr {
		if dr[k] == uuid.Nil || dr[k] == id {
			t.Fatalf("record %q: clone id %s must be new (default %s)", k, id, dr[k])
		}
	}

	// Editing either side never changes the other.
	defSerial := f.get(def.ID).Serial
	rec := vr["www.example.com. A 203.0.113.50"]
	cur, _, err := f.s.ListRecords(ctx, v.ID, "www.example.com.", "A", "", 10)
	f.must(err)
	_, err = f.s.UpdateRecord(ctx, actor, v.ID, rec, cur[0].Revision, zone.RecordInput{Name: "www.example.com.", Type: "A", TTL: 300, Data: "192.168.10.50"})
	f.must(err)
	if got := recordSet(t, f.s, def.ID); got["www.example.com. A 203.0.113.50"] == uuid.Nil || len(got) != 2 || f.get(def.ID).Serial != defSerial {
		t.Fatalf("editing the clone changed the default: %v serial %d->%d", got, defSerial, f.get(def.ID).Serial)
	}
	_, err = f.s.CreateRecord(ctx, actor, def.ID, zone.RecordInput{Name: "mail.example.com.", Type: "A", TTL: 300, Data: "203.0.113.60"})
	f.must(err)
	if got := recordSet(t, f.s, v.ID); len(got) != 2 || got["www.example.com. A 192.168.10.50"] == uuid.Nil {
		t.Fatalf("editing the default changed the clone: %v", got)
	}

	// Only the default is a logical zone in listings; views come with the family.
	zs, err := f.s.ListZones(ctx)
	f.must(err)
	if len(zs) != 1 || zs[0].ID != def.ID || zs[0].ViewCount != 1 {
		t.Fatalf("ListZones = %d zones, first %+v; want the default alone with one view", len(zs), zs)
	}

	// Rename and re-prefix: a matcher edit bumps the configuration revision, never the serial.
	before := f.get(v.ID)
	name, cidrs := "lan", []string{"192.168.20.0/24"}
	versions, _ = published(t, f.s)
	v2, err := f.s.UpdateView(ctx, actor, v.ID, zone.UpdateViewInput{Revision: before.Revision, Name: &name, CIDRs: &cidrs})
	f.must(err)
	if v2.ViewName != "lan" || !slices.Equal(v2.MatchCIDRs, prefixes("192.168.20.0/24")) || v2.ConfigRevision <= before.ConfigRevision || v2.Serial != before.Serial {
		t.Fatalf("UpdateView: %+v (before config_revision=%d serial=%d)", v2, before.ConfigRevision, before.Serial)
	}
	if after, actions := published(t, f.s); after != versions+1 || actions[len(actions)-1] != "updateZoneView" {
		t.Fatalf("update view: versions %d->%d actions %v", versions, after, actions)
	}
	if _, err := f.s.UpdateView(ctx, actor, v.ID, zone.UpdateViewInput{Revision: before.Revision, Name: &name}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("stale revision: %v, want conflict", err)
	}
	if _, err := f.s.UpdateView(ctx, actor, def.ID, zone.UpdateViewInput{Revision: f.get(def.ID).Revision, Name: &name}); !errors.Is(err, zone.ErrNotAView) {
		t.Fatalf("UpdateView on the default: %v, want not_a_view", err)
	}

	// Without a clone a primary view needs its own nameservers and starts with only those.
	if _, err := f.s.CreateView(ctx, actor, def.ID, zone.CreateViewInput{Name: "empty", CIDRs: []string{"172.16.0.0/12"}}); !errors.Is(err, zone.ErrNameserversNeeded) {
		t.Fatalf("view without clone or nameservers: %v", err)
	}
	e := f.view(def.ID, "empty", "172.16.0.0/12")
	if got := recordSet(t, f.s, e.ID); len(got) != 1 {
		t.Fatalf("fresh view records = %v, want only the NS", got)
	}

	f.must(f.s.DeleteView(ctx, actor, e.ID, f.get(e.ID).Revision))
	if _, err := f.s.GetZone(ctx, e.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("deleted view: %v", err)
	}
	if err := f.s.DeleteView(ctx, actor, def.ID, f.get(def.ID).Revision); !errors.Is(err, zone.ErrNotAView) {
		t.Fatalf("DeleteView on the default: %v", err)
	}
	fam, err := f.s.GetFamily(ctx, v.ID)
	f.must(err)
	if fam.Default.ID != def.ID || len(fam.Views) != 1 || fam.Views[0].ID != v.ID {
		t.Fatalf("GetFamily from a view id: %+v", fam)
	}
}

func TestSecondaryViewCannotBeCloned(t *testing.T) {
	ctx := context.Background()
	f := newFx(t)
	def := createZone(t, f.s, "example.com.")
	k := f.key("up.")
	_, err := f.s.CreateView(ctx, actor, def.ID, zone.CreateViewInput{Name: "s", CIDRs: []string{"10.0.0.0/8"}, Kind: "secondary", CloneFromDefault: true,
		Primaries: []zone.Endpoint{{Address: "192.0.2.9:53", TSIGKeyID: &k}}})
	if err == nil {
		t.Fatal("a secondary view must not be cloned")
	}
	// A secondary default has no records to clone.
	sec, err := f.s.CreateZone(ctx, actor, zone.CreateZoneInput{Name: "sec.example.", Kind: "secondary", Primaries: []zone.Endpoint{{Address: "192.0.2.9:53", TSIGKeyID: &k}}})
	f.must(err)
	_, err = f.s.CreateView(ctx, actor, sec.ID, zone.CreateViewInput{Name: "v", CIDRs: []string{"10.0.0.0/8"}, CloneFromDefault: true})
	if !errors.Is(err, zone.ErrNothingToClone) {
		t.Fatalf("clone of a secondary default: %v", err)
	}
}

func TestStagedViewIsNotActiveAndActivationRequirements(t *testing.T) {
	ctx := context.Background()
	f, def, view, _, _ := splitReady(t)
	client := netip.MustParseAddr("192.168.10.9")

	fam, err := f.s.GetFamily(ctx, def.ID)
	f.must(err)
	sel, _, err := fam.Select(client)
	f.must(err)
	if fam.Split() || sel.ID != def.ID || len(fam.ActiveViews()) != 0 {
		t.Fatalf("a staged view must not select: split=%v selected=%s", fam.Split(), sel.ID)
	}

	// A primary view without a built image is not ready.
	var seq, serial, size int64
	var sha string
	f.must(f.s.Store.Pool.QueryRow(ctx, "SELECT seq, serial, blob_sha256, raw_size FROM zone_images WHERE zone_id = $1", view.ID).Scan(&seq, &serial, &sha, &size))
	_, err = f.s.Store.Pool.Exec(ctx, "DELETE FROM zone_images WHERE zone_id = $1", view.ID)
	f.must(err)
	if _, err := f.activate(view.ID); !errors.Is(err, zone.ErrViewNotReady) {
		t.Fatalf("activation without an image: %v, want view_not_ready", err)
	}
	_, err = f.s.Store.Pool.Exec(ctx, "INSERT INTO zone_images (zone_id, seq, serial, blob_sha256, raw_size) VALUES ($1, $2, $3, $4, $5)", view.ID, seq, serial, sha, size)
	f.must(err)

	// The capability gate refuses with the blockers listed and leaves the view staged.
	f.gate.blockers = []zone.Blocker{{Kind: "engine", ID: "e1", Name: "old", Reason: "no split_dns.v1"}, {Kind: "engine", ID: "e2", Name: "gone", Reason: "capability unknown"}}
	_, err = f.activate(view.ID)
	var inc *zone.IncompatibleError
	if !errors.Is(err, zone.ErrSplitDNSIncompatible) || !errors.As(err, &inc) || len(inc.Blockers) != 2 || !errors.Is(err, store.ErrConflict) {
		t.Fatalf("activation with blockers: %v", err)
	}
	if f.get(view.ID).State != zone.ZoneStateStaged {
		t.Fatal("a refused activation must leave the view staged")
	}
	if len(f.gate.groups) == 0 || f.gate.groups[0] != nil {
		t.Fatalf("gate saw groups %v, want the family's group (nil)", f.gate.groups)
	}
	// Without a gate nothing is activated: an unknown fleet is not compatible.
	f.gate.blockers = nil
	f.s.SplitDNSGate = nil
	if _, err := f.activate(view.ID); !errors.Is(err, zone.ErrSplitDNSIncompatible) {
		t.Fatalf("activation without a gate: %v", err)
	}
	f.s.SplitDNSGate = f.gate.check

	// The DNSSEC trust check refuses: the view stays staged and the error is a 409 dnssec_trust.
	trust := f.s.ActivationTrust
	f.s.ActivationTrust = func(_ context.Context, _ pgx.Tx, id uuid.UUID) error {
		if id != view.ID {
			t.Fatalf("trust check saw %s, want the activated view %s", id, view.ID)
		}
		return &zone.ConflictError{Code: zone.ErrDNSSECTrust.Code, Message: "bogus cell"}
	}
	if _, err := f.activate(view.ID); !errors.Is(err, zone.ErrDNSSECTrust) || !errors.Is(err, zone.ErrConflict) {
		t.Fatalf("activation refused by DNSSEC trust: %v", err)
	}
	if f.get(view.ID).State != zone.ZoneStateStaged {
		t.Fatal("a trust refusal must leave the view staged")
	}
	// Without a trust check nothing is activated either.
	f.s.ActivationTrust = nil
	if _, err := f.activate(view.ID); !errors.Is(err, zone.ErrDNSSECTrust) {
		t.Fatalf("activation without a trust check: %v", err)
	}
	f.s.ActivationTrust = trust

	versions, _ := published(t, f.s)
	cfgBefore := f.get(view.ID).ConfigRevision
	v, err := f.activate(view.ID)
	f.must(err)
	if v.State != zone.ZoneStateActive || v.ConfigRevision <= cfgBefore {
		t.Fatalf("activated view: state=%s config_revision %d->%d", v.State, cfgBefore, v.ConfigRevision)
	}
	if after, actions := published(t, f.s); after != versions+1 || actions[len(actions)-1] != "activateZoneView" {
		t.Fatalf("activation: versions %d->%d actions %v", versions, after, actions)
	}
	fam, err = f.s.GetFamily(ctx, def.ID)
	f.must(err)
	if sel, p, _ := fam.Select(client); !fam.Split() || sel.ID != view.ID || p != netip.MustParsePrefix("192.168.10.0/24") {
		t.Fatalf("active view must select 192.168.10.9: %v %v", sel.ViewName, p)
	}
	if sel, _, _ := fam.Select(netip.MustParseAddr("::ffff:192.168.10.9")); sel.ID != view.ID {
		t.Fatal("an IPv4-mapped client must select as IPv4")
	}
	if sel, _, _ := fam.Select(netip.MustParseAddr("8.8.8.8")); sel.ID != def.ID {
		t.Fatal("an unmatched client must get the default")
	}
	if _, err := f.activate(view.ID); !errors.Is(err, zone.ErrViewState) {
		t.Fatalf("second activation: %v", err)
	}
	if _, err := f.activate(def.ID); !errors.Is(err, zone.ErrNotAView) {
		t.Fatalf("activating the default: %v", err)
	}
}

func TestSecondaryViewActivationNeedsLoadedAndUpstreamKey(t *testing.T) {
	ctx := context.Background()
	f := newFx(t)
	def := createZone(t, f.s, "example.com.")
	k0, ks, kup := f.key("xfr-default."), f.key("xfr-sec."), f.key("upstream.")
	f.transfer(def.ID, "192.0.2.0/24", k0)

	// An upstream without a key cannot select its upstream view once the family is split.
	nokey, err := f.s.CreateView(ctx, actor, def.ID, zone.CreateViewInput{Name: "nokey", CIDRs: []string{"10.1.0.0/16"}, Kind: "secondary",
		Primaries: []zone.Endpoint{{Address: "192.0.2.9:53"}}})
	f.must(err)
	f.transfer(nokey.ID, "192.0.2.0/24", ks)
	_, err = f.s.Store.Pool.Exec(ctx, "UPDATE zones SET loaded = true WHERE id = $1", nokey.ID)
	f.must(err)
	if _, err := f.activate(nokey.ID); !errors.Is(err, zone.ErrUpstreamKeyNeeded) {
		t.Fatalf("secondary without upstream key: %v, want split_upstream_key_required", err)
	}

	sec, err := f.s.CreateView(ctx, actor, def.ID, zone.CreateViewInput{Name: "sec", CIDRs: []string{"10.2.0.0/16"}, Kind: "secondary",
		Primaries: []zone.Endpoint{{Address: "192.0.2.9:53", TSIGKeyID: &kup}}})
	f.must(err)
	k3 := f.key("xfr-sec2.")
	f.transfer(sec.ID, "192.0.2.0/24", k3)
	if sec.Kind != "secondary" || sec.State != zone.ZoneStateStaged || sec.Loaded {
		t.Fatalf("new secondary view: %+v", sec)
	}
	if !f.refreshRequested(sec.ID) {
		t.Fatal("a new secondary view must request its first refresh")
	}
	if _, err := f.activate(sec.ID); !errors.Is(err, zone.ErrViewNotReady) {
		t.Fatalf("activation before the first transfer: %v, want view_not_ready", err)
	}
	_, err = f.s.Store.Pool.Exec(ctx, "UPDATE zones SET loaded = true WHERE id = $1", sec.ID)
	f.must(err)
	if v, err := f.activate(sec.ID); err != nil || v.State != zone.ZoneStateActive {
		t.Fatalf("activation after the first transfer: %v %+v", err, v)
	}
}

func (f *fx) refreshRequested(id uuid.UUID) bool {
	f.t.Helper()
	var due bool
	f.must(f.s.Store.Pool.QueryRow(context.Background(), "SELECT next_refresh_at IS NOT NULL FROM zones WHERE id = $1", id).Scan(&due))
	return due
}

func TestSplitFamilyRequiresExplicitTransferSettings(t *testing.T) {
	ctx := context.Background()
	f := newFx(t)
	def := createZone(t, f.s, "example.com.")
	k := f.key("xfr-view.")
	view := f.view(def.ID, "internal", "192.168.10.0/24")
	view = f.transfer(view.ID, "192.0.2.0/24", k)
	// The default has no explicit peers or key: the family cannot be split.
	_, err := f.activate(view.ID)
	if !errors.Is(err, zone.ErrSplitSettings) || !strings.Contains(err.Error(), "default") {
		t.Fatalf("default without transfer settings: %v", err)
	}
	k0 := f.key("xfr-default.")
	if _, err := f.s.UpdateZone(ctx, actor, def.ID, zone.UpdateZoneInput{Revision: f.get(def.ID).Revision,
		Transfer: &zone.TransferInput{AllowCIDRs: []string{"192.0.2.0/24"}}}); err != nil {
		t.Fatalf("not yet split, a partial default is fine: %v", err)
	}
	if _, err := f.activate(view.ID); !errors.Is(err, zone.ErrSplitSettings) {
		t.Fatalf("default with peers but no key: %v", err)
	}
	f.transfer(def.ID, "192.0.2.0/24", k0)
	if _, err := f.activate(view.ID); err != nil {
		t.Fatal(err)
	}
	// Once split, the settings cannot be removed again.
	_, err = f.s.UpdateZone(ctx, actor, def.ID, zone.UpdateZoneInput{Revision: f.get(def.ID).Revision, Transfer: &zone.TransferInput{TSIGKeyID: &k0}})
	if !errors.Is(err, zone.ErrSplitSettings) {
		t.Fatalf("clearing transfer peers of a split default: %v", err)
	}
	if got := f.get(def.ID); len(got.TransferAllowCIDRs) != 1 {
		t.Fatalf("the refused update must not apply: %v", got.TransferAllowCIDRs)
	}
}

func TestTransferBindingRules(t *testing.T) {
	ctx := context.Background()
	f, def, view, k1, k2 := splitReady(t)

	// A key binds to at most one view of a family.
	if _, err := f.s.BindTransferKey(ctx, actor, view.ID, f.get(view.ID).Revision, k2); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.BindTransferKey(ctx, actor, view.ID, f.get(view.ID).Revision, k2); err != nil {
		t.Fatalf("re-binding the same key to the same view: %v", err)
	}
	if _, err := f.s.BindTransferKey(ctx, actor, def.ID, f.get(def.ID).Revision, k2); !errors.Is(err, zone.ErrKeyBoundElsewhere) {
		t.Fatalf("one key bound to two views: %v", err)
	}
	// The transfer key of another view cannot be bound to this one (its transfers would be hijacked).
	if _, err := f.s.BindTransferKey(ctx, actor, view.ID, f.get(view.ID).Revision, k1); !errors.Is(err, zone.ErrKeyBoundElsewhere) {
		t.Fatalf("binding the default's transfer key to the view: %v", err)
	}
	bs, err := f.s.ListTransferBindings(ctx, def.ID)
	f.must(err)
	if len(bs) != 1 || bs[0].ViewID != view.ID || bs[0].KeyID != k2 || bs[0].FamilyID != def.ID {
		t.Fatalf("bindings = %+v", bs)
	}

	// A bound key cannot be an UPDATE key of another view, in either order.
	k3, k4 := f.key("upd-a."), f.key("upd-b.")
	if _, err := f.s.UpdateZone(ctx, actor, def.ID, zone.UpdateZoneInput{Revision: f.get(def.ID).Revision, UpdateTSIGKeyIDs: &[]uuid.UUID{k2}}); !errors.Is(err, zone.ErrUpdateKeyBound) {
		t.Fatalf("UPDATE key that is bound to another view: %v", err)
	}
	if _, err := f.s.UpdateZone(ctx, actor, view.ID, zone.UpdateZoneInput{Revision: f.get(view.ID).Revision, UpdateTSIGKeyIDs: &[]uuid.UUID{k2}}); err != nil {
		t.Fatalf("a view may use its own bound key for UPDATE: %v", err)
	}
	if _, err := f.s.UpdateZone(ctx, actor, def.ID, zone.UpdateZoneInput{Revision: f.get(def.ID).Revision, UpdateTSIGKeyIDs: &[]uuid.UUID{k3}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.BindTransferKey(ctx, actor, view.ID, f.get(view.ID).Revision, k3); !errors.Is(err, zone.ErrUpdateKeyBound) {
		t.Fatalf("binding a key that is an UPDATE key of the default: %v", err)
	}
	_ = k4

	// Bindings are removed explicitly and unbinding twice is a no-op.
	if _, err := f.s.UnbindTransferKey(ctx, actor, view.ID, f.get(view.ID).Revision, k2); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.UnbindTransferKey(ctx, actor, view.ID, f.get(view.ID).Revision, k2); err != nil {
		t.Fatal(err)
	}
	if bs, _ := f.s.ListTransferBindings(ctx, def.ID); len(bs) != 0 {
		t.Fatalf("bindings after unbind = %+v", bs)
	}
}

func TestBindingRevisionAndMirrors(t *testing.T) {
	ctx := context.Background()
	f, def, view, _, k2 := splitReady(t)
	base := f.get(view.ID).BindingRevision
	if _, err := f.s.CreateRecord(ctx, actor, view.ID, zone.RecordInput{Name: "a.example.com.", Type: "A", TTL: 60, Data: "192.0.2.1"}); err != nil {
		t.Fatal(err)
	}
	if got := f.get(view.ID).BindingRevision; got != base {
		t.Fatalf("a record edit moved the binding revision %d->%d", base, got)
	}
	if _, err := f.s.BindTransferKey(ctx, actor, view.ID, f.get(view.ID).Revision, k2); err != nil {
		t.Fatal(err)
	}
	afterBind := f.get(view.ID).BindingRevision
	if afterBind <= base {
		t.Fatalf("binding a transfer key did not move the binding revision: %d", afterBind)
	}
	kn := f.key("notify-key.")
	notify := []zone.Endpoint{{Address: "192.0.2.77:53", TSIGKeyID: &kn}}
	if _, err := f.s.UpdateZone(ctx, actor, view.ID, zone.UpdateZoneInput{Revision: f.get(view.ID).Revision, Notify: &notify}); err != nil {
		t.Fatal(err)
	}
	if got := f.get(view.ID).BindingRevision; got <= afterBind {
		t.Fatalf("changing NOTIFY targets did not move the binding revision: %d", got)
	}
	var n int
	f.must(f.s.Store.Pool.QueryRow(ctx, "SELECT count(*) FROM zone_view_notify_bindings WHERE view_id = $1 AND family_id = $2 AND address = '192.0.2.77:53' AND tsig_key_id = $3",
		view.ID, def.ID, kn).Scan(&n))
	if n != 1 {
		t.Fatalf("NOTIFY mirror rows = %d, want 1", n)
	}
}

func TestNotifyAndUpstreamAmbiguity(t *testing.T) {
	ctx := context.Background()
	f, def, view, _, _ := splitReady(t)
	ka, kb := f.key("n-a."), f.key("n-b.")
	set := func(id uuid.UUID, eps ...zone.Endpoint) error {
		_, err := f.s.UpdateZone(ctx, actor, id, zone.UpdateZoneInput{Revision: f.get(id).Revision, Notify: &eps})
		return err
	}
	if err := set(def.ID, zone.Endpoint{Address: "192.0.2.50:53", TSIGKeyID: &ka}); err != nil {
		t.Fatal(err)
	}
	// Same ip:port with a different key is distinguishable; with the same key it is not.
	if err := set(view.ID, zone.Endpoint{Address: "192.0.2.50:53", TSIGKeyID: &kb}); err != nil {
		t.Fatalf("same address, different key: %v", err)
	}
	if err := set(view.ID, zone.Endpoint{Address: "192.0.2.50:53", TSIGKeyID: &ka}); !errors.Is(err, zone.ErrNotifyAmbiguous) {
		t.Fatalf("same address and key in two views: %v", err)
	}
	// Two unsigned NOTIFYs to one address cannot be told apart either.
	if err := set(def.ID, zone.Endpoint{Address: "192.0.2.51:53"}); err != nil {
		t.Fatal(err)
	}
	if err := set(view.ID, zone.Endpoint{Address: "192.0.2.51:53"}); !errors.Is(err, zone.ErrNotifyAmbiguous) {
		t.Fatalf("unsigned NOTIFY to the same address from two views: %v", err)
	}
	// The same view may list an endpoint twice.
	if err := set(view.ID, zone.Endpoint{Address: "192.0.2.52:53"}, zone.Endpoint{Address: "192.0.2.52:53"}); err != nil {
		t.Fatalf("duplicate within one view: %v", err)
	}

	// Upstreams: (address, key, source address) selects the upstream view.
	ku := f.key("up-a.")
	mk := func(name, cidr string, eps ...zone.Endpoint) error {
		_, err := f.s.CreateView(ctx, actor, def.ID, zone.CreateViewInput{Name: name, CIDRs: []string{cidr}, Kind: "secondary", Primaries: eps})
		return err
	}
	if err := mk("s1", "10.1.0.0/16", zone.Endpoint{Address: "192.0.2.9:53", TSIGKeyID: &ku}); err != nil {
		t.Fatal(err)
	}
	if err := mk("s2", "10.2.0.0/16", zone.Endpoint{Address: "192.0.2.9:53", TSIGKeyID: &ku}); !errors.Is(err, zone.ErrUpstreamAmbiguous) {
		t.Fatalf("same upstream and key in two views: %v", err)
	}
	if err := mk("s2", "10.2.0.0/16", zone.Endpoint{Address: "192.0.2.9:53", TSIGKeyID: &ku, LocalAddress: "192.0.2.200"}); !errors.Is(err, zone.ErrNATAckRequired) {
		t.Fatalf("source address without the NAT acknowledgement: %v", err)
	}
	if err := mk("s2", "10.2.0.0/16", zone.Endpoint{Address: "192.0.2.9:53", TSIGKeyID: &ku, LocalAddress: "192.0.2.200", LocalAddressNATAck: true}); err != nil {
		t.Fatalf("a distinct source address makes the tuple unique: %v", err)
	}
	if err := mk("s3", "10.3.0.0/16", zone.Endpoint{Address: "192.0.2.9:53", TSIGKeyID: &ku, LocalAddress: "192.0.2.200", LocalAddressNATAck: true}); !errors.Is(err, zone.ErrUpstreamAmbiguous) {
		t.Fatalf("same tuple including the source address: %v", err)
	}
	if err := mk("s4", "10.4.0.0/16", zone.Endpoint{Address: "192.0.2.9:53", LocalAddress: "not-an-ip", LocalAddressNATAck: true}); err == nil {
		t.Fatal("an invalid source address must be refused")
	}
	// A different family may reuse the same upstream.
	other := createZone(t, f.s, "other.org.")
	if _, err := f.s.CreateView(ctx, actor, other.ID, zone.CreateViewInput{Name: "s1", CIDRs: []string{"10.1.0.0/16"}, Kind: "secondary",
		Primaries: []zone.Endpoint{{Address: "192.0.2.9:53", TSIGKeyID: &ku}}}); err != nil {
		t.Fatalf("another family may reuse the upstream: %v", err)
	}
}

func TestViewInputValidationAndPrefixRules(t *testing.T) {
	ctx := context.Background()
	f := newFx(t)
	def := createZone(t, f.s, "example.com.")
	a := f.view(def.ID, "a", "10.0.0.0/8")
	mk := func(name string, cidrs ...string) error {
		_, err := f.s.CreateView(ctx, actor, def.ID, zone.CreateViewInput{Name: name, CIDRs: cidrs, Nameservers: []string{"ns1.example.com."}})
		return err
	}
	for _, c := range []struct {
		name  string
		err   error
		cidrs []string
		want  error
	}{
		{"b", nil, []string{"10.99.99.0/8"}, zone.ErrDuplicatePrefix}, // equal after masking
		{"b", nil, []string{"::ffff:10.0.0.0/104"}, zone.ErrMappedCIDR},
		{"b", nil, []string{"::ffff:0:0/96"}, zone.ErrMappedCIDR},
		{"b", nil, nil, zone.ErrViewNeedsCIDR},
		{"b", nil, []string{"nonsense"}, nil},
		{"Default", nil, []string{"11.0.0.0/8"}, zone.ErrInvalidViewName},
		{"default", nil, []string{"11.0.0.0/8"}, zone.ErrInvalidViewName},
		{"UPPER", nil, []string{"11.0.0.0/8"}, zone.ErrInvalidViewName},
		{"has_underscore", nil, []string{"11.0.0.0/8"}, zone.ErrInvalidViewName},
		{strings.Repeat("a", 64), nil, []string{"11.0.0.0/8"}, zone.ErrInvalidViewName},
		{"a", nil, []string{"11.0.0.0/8"}, zone.ErrViewNameTaken},
	} {
		err := mk(c.name, c.cidrs...)
		if err == nil || (c.want != nil && !errors.Is(err, c.want)) {
			t.Errorf("CreateView(%q, %v) = %v, want %v", c.name, c.cidrs, err, c.want)
		}
	}
	// Overlap with unequal prefixes is allowed (longest prefix wins at query time).
	if err := mk("b", "10.1.0.0/16", "::/0"); err != nil {
		t.Fatalf("overlapping unequal prefixes: %v", err)
	}
	b, _ := f.s.GetFamilyByName(ctx, "example.com.")
	var bv zone.Zone
	for _, v := range b.Views {
		if v.ViewName == "b" {
			bv = v
		}
	}
	// Taking another view's prefix on update is refused too, and 129 prefixes are too many.
	steal := []string{"10.0.0.0/8"}
	if _, err := f.s.UpdateView(ctx, actor, bv.ID, zone.UpdateViewInput{Revision: bv.Revision, CIDRs: &steal}); !errors.Is(err, zone.ErrDuplicatePrefix) {
		t.Fatalf("stealing a prefix: %v", err)
	}
	var many []string
	for i := 0; i < 129; i++ {
		many = append(many, fmt.Sprintf("172.%d.%d.0/24", 16+i/200, i%200))
	}
	if _, err := f.s.UpdateView(ctx, actor, bv.ID, zone.UpdateViewInput{Revision: bv.Revision, CIDRs: &many}); !errors.Is(err, zone.ErrTooManyCIDRs) {
		t.Fatalf("129 prefixes: %v", err)
	}
	bad := "Bad"
	if _, err := f.s.UpdateView(ctx, actor, a.ID, zone.UpdateViewInput{Revision: a.Revision, Name: &bad}); !errors.Is(err, zone.ErrInvalidViewName) {
		t.Fatalf("renaming to an invalid label: %v", err)
	}
	// A view cannot be created on a view.
	if _, err := f.s.CreateView(ctx, actor, a.ID, zone.CreateViewInput{Name: "x", CIDRs: []string{"12.0.0.0/8"}, Nameservers: []string{"ns1.example.com."}}); !errors.Is(err, zone.ErrNotAFamily) {
		t.Fatalf("view of a view: %v", err)
	}
}

func TestViewCountLimit(t *testing.T) {
	ctx := context.Background()
	f := newFx(t)
	def := createZone(t, f.s, "example.com.")
	for i := 1; i <= zone.MaxNamedViews; i++ {
		f.view(def.ID, fmt.Sprintf("v%d", i), fmt.Sprintf("10.%d.0.0/16", i))
	}
	_, err := f.s.CreateView(ctx, actor, def.ID, zone.CreateViewInput{Name: "one-too-many", CIDRs: []string{"11.0.0.0/8"}, Nameservers: []string{"ns1.example.com."}})
	if !errors.Is(err, zone.ErrTooManyViews) || !errors.Is(err, store.ErrConflict) {
		t.Fatalf("32nd named view: %v", err)
	}
}

func TestFamilyGettersAndLegacyGetter(t *testing.T) {
	ctx := context.Background()
	f := newFx(t)
	plain := createZone(t, f.s, "plain.example.")
	def := createZone(t, f.s, "example.com.")

	z, err := f.s.GetZoneByName(ctx, "PLAIN.example.")
	f.must(err)
	if z.ID != plain.ID {
		t.Fatalf("legacy getter on a single-view zone: %s", z.ID)
	}
	v := f.view(def.ID, "internal", "192.168.10.0/24")
	if _, err := f.s.GetZoneByName(ctx, "example.com."); !errors.Is(err, zone.ErrSplitFamily) {
		t.Fatalf("legacy getter on a family with views: %v, want ErrSplitFamily", err)
	}
	if _, err := f.s.GetZoneByName(ctx, "missing.example."); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("legacy getter, unknown name: %v", err)
	}
	fam, err := f.s.GetFamilyByName(ctx, "Example.COM.")
	f.must(err)
	if fam.Default.ID != def.ID || len(fam.Views) != 1 || fam.Views[0].ID != v.ID || fam.Default.ViewOf != nil {
		t.Fatalf("GetFamilyByName = %+v", fam)
	}
	one, err := f.s.GetFamilyByName(ctx, "plain.example.")
	f.must(err)
	if one.Default.ID != plain.ID || len(one.Views) != 0 {
		t.Fatalf("single-view family = %+v", one)
	}
	if _, err := f.s.GetFamilyByName(ctx, "missing.example."); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("GetFamilyByName unknown: %v", err)
	}
	if _, err := f.s.GetFamilyByName(ctx, "example.com."); err != nil {
		t.Fatal(err)
	}
	// Both names list once, with the right view counts.
	zs, err := f.s.ListZones(ctx)
	f.must(err)
	if len(zs) != 2 || zs[0].Name != "example.com." || zs[0].ViewCount != 1 || zs[1].ViewCount != 0 {
		t.Fatalf("ListZones = %+v", zs)
	}
}

func TestEngineGroupChangesWholeFamilyAndDeleteCascade(t *testing.T) {
	ctx := context.Background()
	f, def, view, _, _ := splitReady(t)
	g := f.group("lab")
	if _, err := f.activate(view.ID); err != nil {
		t.Fatal(err)
	}
	f.gate.groups = nil

	// A split family needs the gate to pass for the new group; a refusal changes nothing.
	f.gate.blockers = []zone.Blocker{{Kind: "engine", ID: "e1", Name: "old", Reason: "no split_dns.v1"}}
	if _, err := f.s.SetEngineGroup(ctx, actor, def.ID, f.get(def.ID).Revision, &g); !errors.Is(err, zone.ErrSplitDNSIncompatible) {
		t.Fatalf("SetEngineGroup with blockers: %v", err)
	}
	if f.get(def.ID).EngineGroupID != nil || f.get(view.ID).EngineGroupID != nil {
		t.Fatal("a refused move must not change any view")
	}
	f.gate.blockers = nil
	f.gate.groups = nil
	versions, _ := published(t, f.s)
	fam, err := f.s.SetEngineGroup(ctx, actor, def.ID, f.get(def.ID).Revision, &g)
	f.must(err)
	if len(f.gate.groups) != 1 || f.gate.groups[0] == nil || *f.gate.groups[0] != g {
		t.Fatalf("the gate must check the target group: %v", f.gate.groups)
	}
	if fam.Default.EngineGroupID == nil || *fam.Default.EngineGroupID != g || fam.Views[0].EngineGroupID == nil || *fam.Views[0].EngineGroupID != g {
		t.Fatalf("engine group after the move: default=%v view=%v", fam.Default.EngineGroupID, fam.Views[0].EngineGroupID)
	}
	if after, actions := published(t, f.s); after != versions+1 || actions[len(actions)-1] != "setZoneFamilyEngineGroup" {
		t.Fatalf("one version for the whole family: %d->%d %v", versions, after, actions)
	}
	missing := uuid.New()
	if _, err := f.s.SetEngineGroup(ctx, actor, def.ID, f.get(def.ID).Revision, &missing); !errors.Is(err, zone.ErrUnknownEngineGroup) {
		t.Fatalf("unknown group: %v", err)
	}
	if _, err := f.s.SetEngineGroup(ctx, actor, def.ID, 1, nil); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("stale revision: %v", err)
	}
	if _, err := f.s.SetEngineGroup(ctx, actor, view.ID, f.get(view.ID).Revision, nil); !errors.Is(err, zone.ErrNotAFamily) {
		t.Fatalf("moving a single view: %v, want not_a_family", err)
	}

	// A default with named views is not deleted without the cascade.
	err = f.s.DeleteZone(ctx, actor, def.ID, f.get(def.ID).Revision)
	if !errors.Is(err, zone.ErrFamilyHasViews) || !errors.Is(err, store.ErrConflict) {
		t.Fatalf("DeleteZone with views: %v, want 409 family_has_views", err)
	}
	if _, err := f.s.GetZone(ctx, view.ID); err != nil {
		t.Fatalf("the refused delete removed the view: %v", err)
	}
	if err := f.s.DeleteZoneCascade(ctx, actor, def.ID, 1, true); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("cascade with a stale revision: %v", err)
	}
	f.must(f.s.DeleteZoneCascade(ctx, actor, def.ID, f.get(def.ID).Revision, true))
	var n int
	f.must(f.s.Store.Pool.QueryRow(ctx, "SELECT count(*) FROM zones").Scan(&n))
	if n != 0 {
		t.Fatalf("%d zones left after the cascade", n)
	}
	if _, actions := published(t, f.s); actions[len(actions)-1] != "deleteZoneFamily" {
		t.Fatalf("audit actions %v", actions)
	}
}

func TestDeleteZoneOfAViewActsAsDeleteView(t *testing.T) {
	ctx := context.Background()
	f := newFx(t)
	def := createZone(t, f.s, "example.com.")
	v := f.view(def.ID, "internal", "192.168.10.0/24")
	f.must(f.s.DeleteZone(ctx, actor, v.ID, f.get(v.ID).Revision))
	if d := f.get(def.ID); d.ViewCount != 0 {
		t.Fatalf("view count after delete = %d", d.ViewCount)
	}
}

func TestImportNeverTouchesMatchersOrBindings(t *testing.T) {
	ctx := context.Background()
	f, def, view, _, k2 := splitReady(t)
	if _, err := f.s.BindTransferKey(ctx, actor, view.ID, f.get(view.ID).Revision, k2); err != nil {
		t.Fatal(err)
	}
	kn := f.key("n.")
	if _, err := f.s.UpdateZone(ctx, actor, view.ID, zone.UpdateZoneInput{Revision: f.get(view.ID).Revision,
		Notify: &[]zone.Endpoint{{Address: "192.0.2.77:53", TSIGKeyID: &kn}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.activate(view.ID); err != nil {
		t.Fatal(err)
	}
	snapshotOf := func() string {
		var s string
		f.must(f.s.Store.Pool.QueryRow(ctx, `SELECT
			(SELECT coalesce(string_agg(view_id::text || cidr::text, ',' ORDER BY cidr), '') FROM zone_view_cidrs)
			|| '|' || (SELECT coalesce(string_agg(view_id::text || tsig_key_id::text, ',' ORDER BY tsig_key_id), '') FROM zone_view_transfer_bindings)
			|| '|' || (SELECT coalesce(string_agg(view_id::text || address || coalesce(tsig_key_id::text, ''), ',' ORDER BY address), '') FROM zone_view_notify_bindings)
			|| '|' || (SELECT string_agg(id::text || state || config_revision::text || binding_revision::text || coalesce(view_name, ''), ',' ORDER BY id) FROM zones)`).Scan(&s))
		return s
	}
	before := snapshotOf()
	defRecords := recordSet(t, f.s, def.ID)
	content := `$ORIGIN example.com.
$TTL 300
@ IN SOA ns1.example.com. hostmaster.example.com. 50 3600 600 1209600 300
@ IN NS ns1.example.com.
www IN A 192.168.10.77
`
	res, err := f.s.Import(ctx, actor, view.ID, f.get(view.ID).Revision, content)
	f.must(err)
	if res.RecordsImported != 2 {
		t.Fatalf("imported %d records", res.RecordsImported)
	}
	if got := snapshotOf(); got != before {
		t.Fatalf("import changed matchers, state, bindings or configuration revisions:\nbefore %s\nafter  %s", before, got)
	}
	if got := recordSet(t, f.s, view.ID); got["www.example.com. A 192.168.10.77"] == uuid.Nil {
		t.Fatalf("view records after import = %v", got)
	}
	if got := recordSet(t, f.s, def.ID); !maps(got, defRecords) {
		t.Fatalf("import into a view changed the default: %v", got)
	}
}

func maps(a, b map[string]uuid.UUID) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// viewRow inserts a zone row of a family inside tx and returns its id.
func viewRow(t *testing.T, tx pgx.Tx, name string, viewOf *uuid.UUID, viewName string, group, catalog *uuid.UUID, cidrs ...string) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	var vn *string
	if viewName != "" {
		vn = &viewName
	}
	var id uuid.UUID
	if err := tx.QueryRow(ctx, `INSERT INTO zones (name, kind, soa_mname, soa_rname, view_of, view_name, engine_group_id, catalog_zone_id, state)
		VALUES ($1, 'primary', 'ns.', 'h.', $2, $3, $4, $5, 'staged') RETURNING id`, name, viewOf, vn, group, catalog).Scan(&id); err != nil {
		t.Fatalf("insert view row: %v", err)
	}
	for _, c := range cidrs {
		fam := id
		if viewOf != nil {
			fam = *viewOf
		}
		if _, err := tx.Exec(ctx, "INSERT INTO zone_view_cidrs (family_id, view_id, cidr) VALUES ($1, $2, $3)", fam, id, c); err != nil {
			t.Fatalf("insert cidr: %v", err)
		}
	}
	return id
}

// TestDatabaseConstraintsMapToTypedErrors drives every constraint of the split-horizon schema with
// raw SQL, so the database invariants hold independently of the service, and checks that each
// violation maps to its typed API error.
func TestDatabaseConstraintsMapToTypedErrors(t *testing.T) {
	ctx := context.Background()
	f := newFx(t)
	def := createZone(t, f.s, "example.com.")
	v1 := f.view(def.ID, "one", "10.0.0.0/8")
	v2 := f.view(def.ID, "two", "172.16.0.0/12")
	g := f.group("lab")
	k := f.key("k1.")
	var catalogID uuid.UUID
	cat := createZone(t, f.s, "catalog.example.")
	f.must(f.s.Store.Pool.QueryRow(ctx, "INSERT INTO catalog_zones (zone_id, role) VALUES ($1, 'producer') RETURNING id", cat.ID).Scan(&catalogID))
	other := createZone(t, f.s, "other.org.")

	// run executes fn in a transaction and returns the error of fn or of the commit.
	run := func(fn func(tx pgx.Tx) error) error {
		tx, err := f.s.Store.Pool.Begin(ctx)
		f.must(err)
		defer tx.Rollback(ctx) //nolint:errcheck // rolled back unless committed
		if err := fn(tx); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	exec := func(sql string, args ...any) func(pgx.Tx) error {
		return func(tx pgx.Tx) error { _, err := tx.Exec(ctx, sql, args...); return err }
	}
	var wide []string
	for i := 0; i < 129; i++ {
		wide = append(wide, fmt.Sprintf("10.%d.%d.0/24", 100+i/200, i%200))
	}
	cases := []struct {
		name string
		fn   func(pgx.Tx) error
		want error
	}{
		{"nesting", func(tx pgx.Tx) error {
			viewRow(t, tx, "example.com.", &v1.ID, "nested", nil, nil, "9.0.0.0/8")
			return nil
		}, zone.ErrViewNesting},
		{"same name", func(tx pgx.Tx) error {
			viewRow(t, tx, "different.org.", &def.ID, "wrongname", nil, nil, "9.0.0.0/8")
			return nil
		}, zone.ErrViewNameMismatch},
		{"same engine group", func(tx pgx.Tx) error {
			viewRow(t, tx, "example.com.", &def.ID, "grp", &g, nil, "9.0.0.0/8")
			return nil
		}, zone.ErrViewEngineGroup},
		{"no catalog", func(tx pgx.Tx) error {
			viewRow(t, tx, "example.com.", &def.ID, "cat", nil, &catalogID, "9.0.0.0/8")
			return nil
		}, zone.ErrViewCatalog},
		{"need cidr", func(tx pgx.Tx) error { viewRow(t, tx, "example.com.", &def.ID, "bare", nil, nil); return nil }, zone.ErrViewNeedsCIDR},
		{"max cidrs", func(tx pgx.Tx) error { viewRow(t, tx, "example.com.", &def.ID, "wide", nil, nil, wide...); return nil }, zone.ErrTooManyCIDRs},
		{"max views", func(tx pgx.Tx) error {
			for i := 0; i < 32; i++ {
				viewRow(t, tx, "other.org.", &other.ID, fmt.Sprintf("m%d", i), nil, nil, fmt.Sprintf("11.%d.0.0/16", i))
			}
			return nil
		}, zone.ErrTooManyViews},
		{"label upper", exec("UPDATE zones SET view_name = 'Upper' WHERE id = $1", v1.ID), zone.ErrInvalidViewName},
		{"label default", exec("UPDATE zones SET view_name = 'default' WHERE id = $1", v1.ID), zone.ErrInvalidViewName},
		{"view name unique", exec("UPDATE zones SET view_name = 'two' WHERE id = $1", v1.ID), zone.ErrViewNameTaken},
		{"equal prefix", exec("INSERT INTO zone_view_cidrs (family_id, view_id, cidr) VALUES ($1, $2, '10.0.0.0/8')", def.ID, v2.ID), zone.ErrDuplicatePrefix},
		{"mapped prefix", exec("INSERT INTO zone_view_cidrs (family_id, view_id, cidr) VALUES ($1, $2, '::ffff:10.0.0.0/104')", def.ID, v2.ID), nil},
		{"transfer key bound twice", func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "INSERT INTO zone_view_transfer_bindings (family_id, view_id, tsig_key_id) VALUES ($1, $2, $3)", def.ID, v1.ID, k); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, "INSERT INTO zone_view_transfer_bindings (family_id, view_id, tsig_key_id) VALUES ($1, $2, $3)", def.ID, v2.ID, k)
			return err
		}, zone.ErrKeyBoundElsewhere},
		{"binding names a view of another family", exec("INSERT INTO zone_view_transfer_bindings (family_id, view_id, tsig_key_id) VALUES ($1, $2, $3)", def.ID, other.ID, k), zone.ErrNotAView},
		{"notify ambiguous", func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `UPDATE zones SET notify_targets = '[{"address":"192.0.2.5:53","tsig_key_id":null}]' WHERE id = $1`, v1.ID); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE zones SET notify_targets = '[{"address":"192.0.2.5:53","tsig_key_id":null}]' WHERE id = $1`, v2.ID)
			return err
		}, zone.ErrNotifyAmbiguous},
		{"upstream ambiguous", func(tx pgx.Tx) error {
			set := `UPDATE zones SET primaries = '[{"address":"192.0.2.6:53","tsig_key_id":"` + k.String() + `","local_address":"192.0.2.1","local_address_nat_ack":true}]' WHERE id = $1`
			if _, err := tx.Exec(ctx, set, v1.ID); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, set, v2.ID)
			return err
		}, zone.ErrUpstreamAmbiguous},
		{"delete default with views", exec("DELETE FROM zones WHERE id = $1", def.ID), zone.ErrFamilyHasViews},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := run(c.fn)
			if err == nil {
				t.Fatal("the database accepted the change")
			}
			mapped := zone.MapViewErrorForTest(err)
			if c.want == nil {
				return // only the database refusal matters
			}
			if !errors.Is(mapped, c.want) {
				t.Fatalf("error %v mapped to %v, want %v", err, mapped, c.want)
			}
		})
	}
	// The same-prefix error of the unique tuple does not fire for equal prefixes in different families.
	if err := run(func(tx pgx.Tx) error {
		viewRow(t, tx, "other.org.", &other.ID, "ok", nil, nil, "10.0.0.0/8")
		return nil
	}); err != nil {
		t.Fatalf("the same prefix in another family: %v", err)
	}
}

func TestMappedCIDRAndConflictClasses(t *testing.T) {
	// 400-class errors are validation errors, 409-class errors match store.ErrConflict, so the API
	// can map them without knowing every code.
	var ve *zone.ValidationError
	var ce *zone.ConflictError
	for _, e := range []error{zone.ErrViewNesting, zone.ErrViewNeedsCIDR, zone.ErrTooManyCIDRs, zone.ErrInvalidViewName, zone.ErrMappedCIDR} {
		if !errors.As(e, &ve) || errors.Is(e, store.ErrConflict) {
			t.Errorf("%v must be a 400-class validation error", e)
		}
	}
	for _, e := range []error{zone.ErrTooManyViews, zone.ErrViewNameTaken, zone.ErrDuplicatePrefix, zone.ErrFamilyHasViews, zone.ErrSplitDNSIncompatible, zone.ErrNotifyAmbiguous, zone.ErrUpstreamAmbiguous} {
		if !errors.As(e, &ce) || !errors.Is(e, store.ErrConflict) {
			t.Errorf("%v must be a 409-class conflict", e)
		}
	}
}
