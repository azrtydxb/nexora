package dynupdate_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/miekg/dns"

	controlv1 "github.com/piwi3910/nexora/gen/go/nexora/control/v1"
	"github.com/piwi3910/nexora/mgmt/internal/dynupdate"
	"github.com/piwi3910/nexora/mgmt/internal/store/storetest"
	"github.com/piwi3910/nexora/mgmt/internal/tsigkey"
	"github.com/piwi3910/nexora/mgmt/internal/zone"
)

const (
	internalClient = "10.1.0.5:4000" // selects the internal view
	otherClient    = "198.51.100.7:4000"
)

// splitFx is a split family dyn.test. with a default and an active "internal" view (10.1.0.0/16).
// Each view has its own UPDATE key; every request is TSIG-signed and verified.
type splitFx struct {
	t        *testing.T
	a        *dynupdate.Applier
	zs       *zone.Service
	def, in  *zone.Zone
	dKey, iK *tsigkey.Created
}

func newSplitFx(t *testing.T) *splitFx {
	t.Helper()
	ctx := context.Background()
	st := storetest.New(t)
	keys := &tsigkey.Service{Store: st, Box: kekBox(t)}
	zs := &zone.Service{Store: st, Now: time.Now}
	zs.SplitDNSGate = func(context.Context, pgx.Tx, *uuid.UUID) ([]zone.Blocker, error) { return nil, nil }
	zs.ActivationTrust = func(context.Context, pgx.Tx, uuid.UUID) error { return nil }
	f := &splitFx{t: t, zs: zs, a: &dynupdate.Applier{Zones: zs, TSIG: keys, Now: time.Now, TSIGCheck: true}}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var err error
	f.dKey, err = keys.Create(ctx, actor, "dkey.", "hmac-sha256", "")
	must(err)
	f.iK, err = keys.Create(ctx, actor, "ikey.", "hmac-sha256", "")
	must(err)
	xfr := f.xfr
	f.def, err = zs.CreateZone(ctx, actor, zone.CreateZoneInput{Name: "dyn.test.", Kind: "primary", DefaultTTL: 300,
		SOA: zone.SOA{MName: "ns1.dyn.test.", RName: "h.dyn.test."}, Nameservers: []string{"ns1.dyn.test."}})
	must(err)
	f.def = f.configure(f.def.ID, xfr("xfr-default."), f.dKey.ID)
	view, err := zs.CreateView(ctx, actor, f.def.ID, zone.CreateViewInput{Name: "internal", CIDRs: []string{"10.1.0.0/16"}, Nameservers: []string{"ns1.dyn.test."}})
	must(err)
	view = f.configure(view.ID, xfr("xfr-internal."), f.iK.ID)
	f.in, err = zs.ActivateView(ctx, actor, view.ID, view.Revision)
	must(err)
	f.def = f.get(f.def.ID)
	return f
}

// xfr inserts a transfer key (never used to sign) and returns its ID.
func (f *splitFx) xfr(name string) uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	if err := f.zs.Store.Pool.QueryRow(context.Background(), `INSERT INTO tsig_keys (name, algorithm, secret_envelope) VALUES ($1, 'hmac-sha256', $2) RETURNING id`,
		name, []byte("NXE1-test-envelope")).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *splitFx) configure(id, xfrKey, updateKey uuid.UUID) *zone.Zone {
	f.t.Helper()
	z, err := f.zs.UpdateZone(context.Background(), actor, id, zone.UpdateZoneInput{
		Revision:         f.get(id).Revision,
		Transfer:         &zone.TransferInput{AllowCIDRs: []string{"192.0.2.0/24"}, TSIGKeyID: &xfrKey},
		UpdateTSIGKeyIDs: &[]uuid.UUID{updateKey},
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return z
}

func (f *splitFx) get(id uuid.UUID) *zone.Zone {
	f.t.Helper()
	z, err := f.zs.GetZone(context.Background(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	return z
}

func (f *splitFx) has(z *zone.Zone, owner string) int { return count(f.t, f.zs, z, owner, "A") }

// send forwards an UPDATE adding owner (plus any prerequisites) as the engine would: zoneID and
// revision from its snapshot, client the observed source, signed with key.
func (f *splitFx) send(zoneID string, revision int64, client string, key string, secret string, owner string, prereq ...dns.RR) *controlv1.UpdateResult {
	f.t.Helper()
	m := new(dns.Msg)
	m.SetUpdate("dyn.test.")
	if len(prereq) > 0 {
		m.Used(prereq)
	}
	m.Insert([]dns.RR{rr(f.t, owner+" 300 IN A 192.0.2.50")})
	m.SetTsig(key, dns.HmacSHA256, 300, time.Now().Unix())
	wire, _, err := dns.TsigGenerate(m, secret, "", false)
	if err != nil {
		f.t.Fatal(err)
	}
	return f.a.Apply(context.Background(), "engine-1", &controlv1.UpdateRequest{
		RequestId: owner, Zone: "dyn.test.", Client: client, Message: wire, TsigKey: key,
		ZoneId: zoneID, ConfigRevision: rev(revision),
	})
}

func (f *splitFx) sendInternal(owner string) *controlv1.UpdateResult {
	f.t.Helper()
	v := f.get(f.in.ID)
	return f.send(v.ID.String(), v.ConfigRevision, internalClient, "ikey.", f.iK.Secret, owner)
}

func wantRcode(t *testing.T, res *controlv1.UpdateResult, want int) {
	t.Helper()
	if res.Rcode != uint32(want) { //nolint:gosec // small DNS rcode constant
		t.Fatalf("rcode %s (%s), want %s", dns.RcodeToString[int(res.Rcode)], res.Detail, dns.RcodeToString[want])
	}
}

func TestSplitUpdateChangesOnlyTheTargetView(t *testing.T) {
	f := newSplitFx(t)
	defBefore := f.get(f.def.ID)
	inBefore := f.get(f.in.ID)
	wantRcode(t, f.sendInternal("b.dyn.test."), dns.RcodeSuccess)
	if f.has(f.in, "b.dyn.test.") != 1 || f.has(f.def, "b.dyn.test.") != 0 {
		t.Fatal("the update must change the internal view only")
	}
	defAfter, inAfter := f.get(f.def.ID), f.get(f.in.ID)
	if inAfter.Serial != zone.SerialNext(inBefore.Serial) {
		t.Fatalf("view serial %d -> %d, want one increment", inBefore.Serial, inAfter.Serial)
	}
	if defAfter.Serial != defBefore.Serial || defAfter.CurrentSeq != defBefore.CurrentSeq || defAfter.Revision != defBefore.Revision {
		t.Fatalf("default row moved: serial %d->%d seq %d->%d", defBefore.Serial, defAfter.Serial, defBefore.CurrentSeq, defAfter.CurrentSeq)
	}
	// And the default view, addressed with its own key, changes only the default.
	res := f.send(f.def.ID.String(), defAfter.ConfigRevision, otherClient, "dkey.", f.dKey.Secret, "a.dyn.test.")
	wantRcode(t, res, dns.RcodeSuccess)
	if f.has(f.def, "a.dyn.test.") != 1 || f.has(f.in, "a.dyn.test.") != 0 {
		t.Fatal("the update must change the default view only")
	}
}

func TestSplitUpdateStaleConfigRevisionRefused(t *testing.T) {
	f := newSplitFx(t)
	v := f.get(f.in.ID)
	res := f.send(v.ID.String(), v.ConfigRevision-1, internalClient, "ikey.", f.iK.Secret, "stale.dyn.test.")
	wantRcode(t, res, dns.RcodeRefused)
	if f.has(f.in, "stale.dyn.test.") != 0 || f.has(f.def, "stale.dyn.test.") != 0 {
		t.Fatal("a stale revision must not change any view")
	}
}

func TestSplitUpdateMatcherChangeRefused(t *testing.T) {
	f := newSplitFx(t)
	// The engine routed internalClient to the internal view; management's matcher has since moved
	// that prefix away, so the client now selects the default.
	if _, err := f.zs.UpdateView(context.Background(), actor, f.in.ID, zone.UpdateViewInput{
		Revision: f.get(f.in.ID).Revision, CIDRs: &[]string{"10.9.0.0/16"}}); err != nil {
		t.Fatal(err)
	}
	v := f.get(f.in.ID) // even the freshly bumped revision must not help
	res := f.send(v.ID.String(), v.ConfigRevision, internalClient, "ikey.", f.iK.Secret, "moved.dyn.test.")
	wantRcode(t, res, dns.RcodeRefused)
	if f.has(f.in, "moved.dyn.test.") != 0 || f.has(f.def, "moved.dyn.test.") != 0 {
		t.Fatal("a stale matcher must not update the old view or the view that now serves the client")
	}
}

func TestSplitUpdateKeyNotAllowedOnViewRefused(t *testing.T) {
	f := newSplitFx(t)
	v := f.get(f.in.ID)
	// The default's key is a valid TSIG but not an UPDATE key of the internal view.
	res := f.send(v.ID.String(), v.ConfigRevision, internalClient, "dkey.", f.dKey.Secret, "key.dyn.test.")
	wantRcode(t, res, dns.RcodeRefused)
	if f.has(f.in, "key.dyn.test.") != 0 || f.has(f.def, "key.dyn.test.") != 0 {
		t.Fatal("a key of another view must not update this one")
	}
}

func TestSplitUpdateSourcePolicyRefused(t *testing.T) {
	f := newSplitFx(t)
	allow := []string{"10.1.9.0/24"}
	if _, err := f.zs.UpdateZone(context.Background(), actor, f.in.ID, zone.UpdateZoneInput{Revision: f.get(f.in.ID).Revision, UpdateAllowCIDRs: &allow}); err != nil {
		t.Fatal(err)
	}
	wantRcode(t, f.sendInternal("src.dyn.test."), dns.RcodeRefused) // 10.1.0.5 is outside 10.1.9.0/24
	if f.has(f.in, "src.dyn.test.") != 0 {
		t.Fatal("a client outside the view's update sources must be refused")
	}
}

func TestSplitUpdateStagedViewRefused(t *testing.T) {
	f := newSplitFx(t)
	staged, err := f.zs.CreateView(context.Background(), actor, f.def.ID, zone.CreateViewInput{Name: "dmz", CIDRs: []string{"10.2.0.0/16"}, Nameservers: []string{"ns1.dyn.test."}})
	if err != nil {
		t.Fatal(err)
	}
	staged = f.configure(staged.ID, f.xfr("xfr-dmz."), f.iK.ID) // the key is valid: only the state refuses
	res := f.send(staged.ID.String(), staged.ConfigRevision, "10.2.0.9:1", "ikey.", f.iK.Secret, "staged.dyn.test.")
	wantRcode(t, res, dns.RcodeRefused)
	if f.has(staged, "staged.dyn.test.") != 0 || f.has(f.def, "staged.dyn.test.") != 0 {
		t.Fatal("a staged view takes no updates")
	}
}

func TestSplitUpdateSecondaryViewRefused(t *testing.T) {
	f := newSplitFx(t)
	ctx := context.Background()
	var upKey uuid.UUID
	if err := f.zs.Store.Pool.QueryRow(ctx, `INSERT INTO tsig_keys (name, algorithm, secret_envelope) VALUES ('up.', 'hmac-sha256', $1) RETURNING id`,
		[]byte("NXE1-test-envelope")).Scan(&upKey); err != nil {
		t.Fatal(err)
	}
	sec, err := f.zs.CreateView(ctx, actor, f.def.ID, zone.CreateViewInput{Name: "ext", CIDRs: []string{"10.3.0.0/16"}, Kind: "secondary",
		Primaries: []zone.Endpoint{{Address: "192.0.2.99:53", TSIGKeyID: &upKey}}})
	if err != nil {
		t.Fatal(err)
	}
	// Even when the secondary is the selected view, the primary sibling's permission is not borrowed.
	if _, err := f.zs.Store.Pool.Exec(ctx, "UPDATE zones SET loaded = true WHERE id = $1", sec.ID); err != nil {
		t.Fatal(err)
	}
	sec = f.configure(sec.ID, f.xfr("xfr-ext."), f.iK.ID)
	if sec, err = f.zs.ActivateView(ctx, actor, sec.ID, sec.Revision); err != nil {
		t.Fatal(err)
	}
	res := f.send(sec.ID.String(), sec.ConfigRevision, "10.3.0.9:1", "ikey.", f.iK.Secret, "sec.dyn.test.")
	wantRcode(t, res, dns.RcodeRefused)
	if f.has(f.in, "sec.dyn.test.") != 0 || f.has(f.def, "sec.dyn.test.") != 0 {
		t.Fatal("a secondary view's UPDATE must not be rerouted to a primary sibling")
	}
}

func TestSplitUpdateEmptyZoneIDRefused(t *testing.T) {
	f := newSplitFx(t)
	res := f.send("", 0, otherClient, "dkey.", f.dKey.Secret, "legacy.dyn.test.")
	wantRcode(t, res, dns.RcodeRefused)
	if f.has(f.def, "legacy.dyn.test.") != 0 || f.has(f.in, "legacy.dyn.test.") != 0 {
		t.Fatal("a name-addressed UPDATE must not pick a view of a split family")
	}
}

func TestSplitUpdateDefaultOnlyWithZoneID(t *testing.T) {
	a, zs, z := setup(t)
	m := new(dns.Msg)
	m.SetUpdate("dyn.test.")
	m.Insert([]dns.RR{rr(t, "new.dyn.test. 300 IN A 192.0.2.60")})
	wire, _ := m.Pack()
	req := func(rev0 int64) *controlv1.UpdateResult {
		return a.Apply(context.Background(), "e", &controlv1.UpdateRequest{Zone: "dyn.test.", Client: "127.0.0.1:5000", Message: wire,
			ZoneId: z.ID.String(), ConfigRevision: rev(rev0)})
	}
	cur, _ := zs.GetZone(context.Background(), z.ID)
	wantRcode(t, req(cur.ConfigRevision), dns.RcodeSuccess)
	if count(t, zs, z, "new.dyn.test.", "A") != 1 {
		t.Fatal("default-only update by zone id must apply")
	}
	wantRcode(t, req(cur.ConfigRevision+5), dns.RcodeRefused)
}

func TestSplitUpdatePrerequisitesEvaluatedAgainstTheView(t *testing.T) {
	f := newSplitFx(t)
	ctx := context.Background()
	// vonly exists in the internal view; old exists in the default only.
	if _, err := f.zs.CreateRecord(ctx, actor, f.in.ID, zone.RecordInput{Name: "vonly.dyn.test.", Type: "A", TTL: 300, Data: "192.0.2.7"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.zs.CreateRecord(ctx, actor, f.def.ID, zone.RecordInput{Name: "donly.dyn.test.", Type: "A", TTL: 300, Data: "192.0.2.8"}); err != nil {
		t.Fatal(err)
	}
	v := f.get(f.in.ID)
	send := func(owner string, prereq dns.RR) *controlv1.UpdateResult {
		return f.send(v.ID.String(), v.ConfigRevision, internalClient, "ikey.", f.iK.Secret, owner, prereq)
	}
	wantRcode(t, send("p1.dyn.test.", rr(t, "vonly.dyn.test. 0 IN A 192.0.2.7")), dns.RcodeSuccess)
	res := send("p2.dyn.test.", rr(t, "donly.dyn.test. 0 IN A 192.0.2.8"))
	wantRcode(t, res, dns.RcodeNXRrset)
	if f.has(f.in, "p1.dyn.test.") != 1 || f.has(f.in, "p2.dyn.test.") != 0 || f.has(f.def, "p1.dyn.test.") != 0 {
		t.Fatal("prerequisites must read, and the update write, the view only")
	}
}

// rev converts a database revision (positive) to the proto field.
func rev(r int64) uint64 { return uint64(max(r, 0)) } //nolint:gosec // clamped non-negative
