package dnssec_test

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/miekg/dns"

	"github.com/piwi3910/nexora/mgmt/internal/dnssec"
	"github.com/piwi3910/nexora/mgmt/internal/secrets"
	"github.com/piwi3910/nexora/mgmt/internal/store"
	"github.com/piwi3910/nexora/mgmt/internal/store/storetest"
	"github.com/piwi3910/nexora/mgmt/internal/zone"
)

// env is a split-DNS DNSSEC fixture: zone and DNSSEC services over one database.
type env struct {
	t    *testing.T
	box  *secrets.Box
	zs   *zone.Service
	svc  *dnssec.Service
	keys int
}

func newEnv(t *testing.T) *env {
	t.Helper()
	box := kekBox(t)
	zs := &zone.Service{Store: storetest.New(t), Signer: &dnssec.Store{Box: box}, Now: time.Now}
	zs.SplitDNSGate = func(context.Context, pgx.Tx, *uuid.UUID) ([]zone.Blocker, error) { return nil, nil }
	zs.ActivationTrust = dnssec.CheckActivationTrust
	return &env{t: t, box: box, zs: zs, svc: &dnssec.Service{Store: zs.Store, Box: box, Zones: zs}}
}

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) tsig() *uuid.UUID {
	e.t.Helper()
	e.keys++
	var id uuid.UUID
	e.must(e.zs.Store.Pool.QueryRow(context.Background(),
		`INSERT INTO tsig_keys (name, algorithm, secret_envelope) VALUES ($1, 'hmac-sha256', $2) RETURNING id`,
		fmt.Sprintf("xfr-%d.", e.keys), []byte("NXE1-test-envelope")).Scan(&id))
	return &id
}

func (e *env) transfer(id uuid.UUID) {
	e.t.Helper()
	z, err := e.zs.GetZone(context.Background(), id)
	e.must(err)
	_, err = e.zs.UpdateZone(context.Background(), actor, id, zone.UpdateZoneInput{Revision: z.Revision,
		Transfer: &zone.TransferInput{AllowCIDRs: []string{"192.0.2.0/24"}, TSIGKeyID: e.tsig()}})
	e.must(err)
}

// family creates the default zone name with the transfer settings a split family needs.
func (e *env) family(name string) *zone.Zone {
	e.t.Helper()
	z, err := e.zs.CreateZone(context.Background(), actor, zone.CreateZoneInput{Name: name, Kind: "primary", DefaultTTL: 300,
		SOA: zone.SOA{MName: "ns1." + name, RName: "h." + name}, Nameservers: []string{"ns1." + name}})
	e.must(err)
	e.transfer(z.ID)
	return z
}

// view creates a named view of def; active views are activated.
func (e *env) view(def *zone.Zone, name string, active bool, cidrs ...string) *zone.Zone {
	e.t.Helper()
	ctx := context.Background()
	v, err := e.zs.CreateView(ctx, actor, def.ID, zone.CreateViewInput{Name: name, CIDRs: cidrs, Nameservers: []string{"ns1." + def.Name}})
	e.must(err)
	e.transfer(v.ID)
	if active {
		cur, err := e.zs.GetZone(ctx, v.ID)
		e.must(err)
		_, err = e.zs.ActivateView(ctx, actor, v.ID, cur.Revision)
		e.must(err)
	}
	return v
}

// ack acknowledges the external parent of def's family, so signing a split family view by view
// (which is transiently mixed) is allowed.
func (e *env) ack(def *zone.Zone) {
	e.t.Helper()
	cur, err := e.zs.GetZone(context.Background(), def.ID)
	e.must(err)
	e.must(e.svc.AcknowledgeExternalParent(context.Background(), actor, def.ID, cur.Revision))
}

func settings(alg uint8) dnssec.Settings {
	return dnssec.Settings{Algorithm: alg, NSECMode: "nsec3", KeyBackend: secrets.BackendKEK, PropagationDelay: time.Minute, ParentDSTTL: time.Hour, ZSKLifetimeDays: 90}
}

// sign enables DNSSEC on zone id and returns the error.
func (e *env) sign(id uuid.UUID, alg uint8) error {
	e.t.Helper()
	z, err := e.zs.GetZone(context.Background(), id)
	e.must(err)
	_, err = e.svc.Update(context.Background(), actor, id, z.Revision, true, settings(alg))
	return err
}

func (e *env) unsign(id uuid.UUID) error {
	e.t.Helper()
	z, err := e.zs.GetZone(context.Background(), id)
	e.must(err)
	_, err = e.svc.Update(context.Background(), actor, id, z.Revision, false, settings(13))
	return err
}

func (e *env) mustSign(ids ...uuid.UUID) {
	e.t.Helper()
	for _, id := range ids {
		e.must(e.sign(id, 13))
	}
}

// kskID returns the ID of the newest active KSK of zone id.
func (e *env) kskIDs(id uuid.UUID) []uuid.UUID {
	e.t.Helper()
	rows, err := e.zs.Store.Pool.Query(context.Background(),
		`SELECT id FROM dnssec_keys WHERE zone_id = $1 AND role = 'ksk' AND state = 'active' ORDER BY activated_at, id`, id)
	e.must(err)
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	e.must(err)
	return ids
}

// cds returns the CDS RRset digests of the served set of zone id as "tag/alg/digest".
func (e *env) cds(id uuid.UUID) []string {
	e.t.Helper()
	var out []string
	for _, rr := range servedVerified(e.t, e.zs, id, time.Now()) {
		if c, ok := rr.(*dns.CDS); ok {
			out = append(out, fmt.Sprintf("%d/%d/%s", c.KeyTag, c.Algorithm, strings.ToLower(c.Digest)))
		}
	}
	slices.Sort(out)
	return out
}

func (e *env) cdnskeyCount(id uuid.UUID) int {
	e.t.Helper()
	n := 0
	for _, rr := range servedVerified(e.t, e.zs, id, time.Now()) {
		if _, ok := rr.(*dns.CDNSKEY); ok {
			n++
		}
	}
	return n
}

// dsOf returns "tag/alg/digest" of the SHA-256 DS of KSK keyID.
func (e *env) dsOf(zoneID uuid.UUID, keyID uuid.UUID) string {
	e.t.Helper()
	var pub string
	var alg int16
	e.must(e.zs.Store.Pool.QueryRow(context.Background(), "SELECT public_key, algorithm FROM dnssec_keys WHERE id = $1", keyID).Scan(&pub, &alg))
	z, err := e.zs.GetZone(context.Background(), zoneID)
	e.must(err)
	k := &dns.DNSKEY{Hdr: dns.RR_Header{Name: z.Name, Rrtype: dns.TypeDNSKEY, Class: dns.ClassINET}, Flags: 257, Protocol: 3, Algorithm: uint8(alg), PublicKey: pub}
	ds := k.ToDS(dns.SHA256)
	return fmt.Sprintf("%d/%d/%s", ds.KeyTag, ds.Algorithm, strings.ToLower(ds.Digest))
}

func (e *env) confirm(zoneID, keyID uuid.UUID) {
	e.t.Helper()
	_, err := e.svc.ConfirmDS(context.Background(), actor, zoneID, keyID)
	e.must(err)
}

// publishDS adds a DS record for KSK keyID of child zone childID (owner childName) to the parent
// view parentID.
func (e *env) publishDS(parentID, childID uuid.UUID) {
	e.t.Helper()
	const childName = "dyn.test."
	// A DS needs the delegation; a repeat of the NS record is a harmless duplicate.
	_, _ = e.zs.CreateRecord(context.Background(), actor, parentID, zone.RecordInput{Name: childName, Type: "NS", TTL: 300, Data: "ns1." + childName})
	for _, keyID := range e.kskIDs(childID) {
		var pub string
		var alg int16
		e.must(e.zs.Store.Pool.QueryRow(context.Background(), "SELECT public_key, algorithm FROM dnssec_keys WHERE id = $1", keyID).Scan(&pub, &alg))
		k := &dns.DNSKEY{Hdr: dns.RR_Header{Name: childName, Rrtype: dns.TypeDNSKEY, Class: dns.ClassINET}, Flags: 257, Protocol: 3, Algorithm: uint8(alg), PublicKey: pub}
		ds := k.ToDS(dns.SHA256)
		_, err := e.zs.CreateRecord(context.Background(), actor, parentID, zone.RecordInput{Name: childName, Type: "DS", TTL: 300,
			Data: fmt.Sprintf("%d %d %d %s", ds.KeyTag, ds.Algorithm, ds.DigestType, ds.Digest)})
		e.must(err)
	}
}

func TestPerViewKeysAreIsolated(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	def := e.family("iso.test.")
	v := e.view(def, "internal", true, "10.0.0.0/8")
	e.ack(def)
	e.mustSign(def.ID, v.ID)

	keysOf := func(id uuid.UUID) map[string]bool {
		rows, err := e.zs.Store.Pool.Query(ctx, "SELECT encode(key_ref, 'hex') FROM dnssec_keys WHERE zone_id = $1", id)
		e.must(err)
		refs, err := pgx.CollectRows(rows, pgx.RowTo[string])
		e.must(err)
		m := map[string]bool{}
		for _, r := range refs {
			m[r] = true
		}
		return m
	}
	a, b := keysOf(def.ID), keysOf(v.ID)
	if len(a) != 2 || len(b) != 2 {
		t.Fatalf("keys: default %d, view %d", len(a), len(b))
	}
	for r := range a {
		if b[r] {
			t.Fatal("a key is shared between views")
		}
	}

	sigsBefore := signatureRows(t, e.zs.Store, v.ID)
	viewBefore, err := e.zs.GetZone(ctx, v.ID)
	e.must(err)

	// Edits and a ZSK rollover of the default never touch the view's signing state.
	_, err = e.zs.CreateRecord(ctx, actor, def.ID, zone.RecordInput{Name: "www.iso.test.", Type: "A", TTL: 300, Data: "192.0.2.1"})
	e.must(err)
	_, err = e.svc.StartRollover(ctx, actor, def.ID, "zsk")
	e.must(err)
	viewAfter, err := e.zs.GetZone(ctx, v.ID)
	e.must(err)
	if viewAfter.Serial != viewBefore.Serial || viewAfter.CurrentSeq != viewBefore.CurrentSeq {
		t.Fatalf("editing the default changed the view: serial %d->%d", viewBefore.Serial, viewAfter.Serial)
	}
	if got := signatureRows(t, e.zs.Store, v.ID); len(got) != len(sigsBefore) {
		t.Fatalf("view signatures changed: %d -> %d", len(sigsBefore), len(got))
	} else {
		for k, s := range sigsBefore {
			if got[k] != s {
				t.Fatalf("signature %v of the view changed", k)
			}
		}
	}
	if !maps(keysOf(v.ID), b) {
		t.Fatal("the view's keys changed")
	}
	if len(keysOf(def.ID)) != 3 {
		t.Fatalf("default keys after ZSK rollover: %d", len(keysOf(def.ID)))
	}

	// ConfirmDS acts on the key of one view; the other keeps its DS pending.
	e.confirm(def.ID, e.kskIDs(def.ID)[0])
	var ds string
	e.must(e.zs.Store.Pool.QueryRow(ctx, "SELECT ds_state FROM dnssec_keys WHERE zone_id = $1 AND role = 'ksk'", v.ID).Scan(&ds))
	if ds != "pending" {
		t.Fatalf("the view's DS state after confirming the default's: %s", ds)
	}
	if _, err := e.svc.ConfirmDS(ctx, actor, v.ID, e.kskIDs(def.ID)[0]); !errors.Is(err, dnssec.ErrNotPendingKSK) {
		t.Fatalf("confirming a key of another view: %v", err)
	}

	// The DNSKEY sets hold only the view's own keys.
	dv, err := e.svc.Get(ctx, v.ID)
	e.must(err)
	dd, err := e.svc.Get(ctx, def.ID)
	e.must(err)
	for _, k := range dd.DNSKEYs {
		if slices.Contains(dv.DNSKEYs, k) {
			t.Fatal("a DNSKEY is published by both views")
		}
	}
}

func maps(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

func TestAlgorithmMustMatchAcrossTheFamily(t *testing.T) {
	e := newEnv(t)
	def := e.family("alg.test.")
	v := e.view(def, "internal", true, "10.0.0.0/8")
	w := e.view(def, "lab", false, "10.1.0.0/16")
	e.ack(def)
	e.must(e.sign(def.ID, 13))

	err := e.sign(v.ID, 8)
	var mm *dnssec.AlgorithmMismatchError
	if !errors.Is(err, dnssec.ErrAlgorithmMismatch) || !errors.As(err, &mm) {
		t.Fatalf("a different algorithm: %v", err)
	}
	if mm.Conflicts["default view"] != 13 || mm.Requested != 8 || !strings.Contains(err.Error(), "algorithm 13") {
		t.Fatalf("mismatch error: %+v / %v", mm, err)
	}
	var enabled bool
	e.must(e.zs.Store.Pool.QueryRow(context.Background(), "SELECT EXISTS (SELECT 1 FROM zone_dnssec WHERE zone_id = $1 AND enabled)", v.ID).Scan(&enabled))
	if enabled {
		t.Fatal("the refused view was left signed")
	}
	// Staged views are bound by the same rule; the same algorithm and unsigned views are fine.
	if err := e.sign(w.ID, 8); !errors.Is(err, dnssec.ErrAlgorithmMismatch) {
		t.Fatalf("staged view with a different algorithm: %v", err)
	}
	e.must(e.sign(v.ID, 13))
	// Once the default is unsigned, the freed algorithm is up to the remaining views.
	e.must(e.unsign(def.ID))
	e.must(e.unsign(v.ID))
	e.must(e.sign(w.ID, 8))
	if err := e.sign(v.ID, 13); !errors.Is(err, dnssec.ErrAlgorithmMismatch) {
		t.Fatalf("13 next to an RSA view: %v", err)
	}
}

func TestFamilyDSUnionAcrossRolloverStates(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	def := e.family("ds.test.")
	v := e.view(def, "internal", true, "10.0.0.0/8")
	e.ack(def)
	st := e.svc

	sum, err := st.FamilyDS(ctx, def.ID)
	e.must(err)
	if sum.Count != 0 || len(sum.Desired) != 0 || len(sum.Views) != 2 || sum.Algorithm != 0 {
		t.Fatalf("unsigned family: %+v", sum)
	}
	e.mustSign(def.ID, v.ID)
	dk, vk := e.kskIDs(def.ID)[0], e.kskIDs(v.ID)[0]
	sum, err = st.FamilyDS(ctx, v.ID) // any view of the family answers
	e.must(err)
	if sum.FamilyID != def.ID || sum.Count != 2 || len(sum.Desired) != 2 || sum.Algorithm != 13 || sum.Warn ||
		len(sum.Views[0].Pending) != 1 || len(sum.Views[1].Pending) != 1 || sum.Views[1].ViewName != "internal" {
		t.Fatalf("both pending: %+v", sum)
	}

	e.confirm(def.ID, dk)
	sum, _ = st.FamilyDS(ctx, def.ID)
	if sum.Count != 2 || len(sum.Views[0].Active) != 1 || len(sum.Views[0].Pending) != 0 || len(sum.Views[1].Pending) != 1 {
		t.Fatalf("default confirmed: %+v", sum)
	}

	// KSK rollover of the default: the old key retires, the new one is pending.
	_, err = st.StartRollover(ctx, actor, def.ID, "ksk")
	e.must(err)
	sum, _ = st.FamilyDS(ctx, def.ID)
	d := sum.Views[0]
	if len(d.Pending) != 1 || len(d.Retiring) != 1 || len(d.Active) != 0 || sum.Count != 2 || sum.CountWithRetiring != 3 {
		t.Fatalf("rollover started: %+v", sum)
	}
	if d.Retiring[0].KeyID != dk || d.Pending[0].Status != dnssec.DSPending || d.Retiring[0].Status != dnssec.DSRetiring {
		t.Fatalf("rollover entries: %+v", d)
	}
	// The desired union holds the new key's DS, not the retiring one.
	if slices.Contains(sum.Desired, d.Retiring[0].DS) || !slices.Contains(sum.Desired, d.Pending[0].DS) {
		t.Fatalf("desired union: %v", sum.Desired)
	}

	e.confirm(def.ID, e.kskIDs(def.ID)[1])
	e.confirm(v.ID, vk)
	sum, _ = st.FamilyDS(ctx, def.ID)
	if len(sum.Views[0].Active) != 1 || len(sum.Views[0].Retiring) != 1 || len(sum.Views[1].Active) != 1 || sum.Count != 2 {
		t.Fatalf("all confirmed: %+v", sum)
	}
}

func TestFamilyDSWarnsAboveTheThreshold(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	def := e.family("many.test.")
	e.mustSign(def.ID)
	for i := range dnssec.FamilyDSWarnThreshold {
		v := e.view(def, fmt.Sprintf("v%d", i), false, fmt.Sprintf("10.%d.0.0/16", i))
		e.mustSign(v.ID)
		sum, err := e.svc.FamilyDS(ctx, def.ID)
		e.must(err)
		want := i + 2
		if sum.Count != want || sum.Warn != (want > dnssec.FamilyDSWarnThreshold) || sum.Threshold != dnssec.FamilyDSWarnThreshold {
			t.Fatalf("%d signed views: count %d warn %v", want, sum.Count, sum.Warn)
		}
	}
}

func TestCDSIsTheUnionOfTheFamily(t *testing.T) {
	e := newEnv(t)
	def := e.family("cds.test.")
	v := e.view(def, "internal", true, "10.0.0.0/8")
	e.ack(def)
	e.mustSign(def.ID, v.ID)
	dk, vk := e.kskIDs(def.ID)[0], e.kskIDs(v.ID)[0]
	want := []string{e.dsOf(def.ID, dk), e.dsOf(v.ID, vk)}
	slices.Sort(want)

	for name, id := range map[string]uuid.UUID{"default": def.ID, "view": v.ID} {
		if got := e.cds(id); !slices.Equal(got, want) {
			t.Fatalf("%s CDS = %v, want the union %v", name, got, want)
		}
		if n := e.cdnskeyCount(id); n != 2 {
			t.Fatalf("%s CDNSKEY count %d", name, n)
		}
	}
	// The default confirms its DS; the view still has one pending, so everyone keeps publishing
	// the union (the parent agent replaces the whole set).
	e.confirm(def.ID, dk)
	for name, id := range map[string]uuid.UUID{"default": def.ID, "view": v.ID} {
		if got := e.cds(id); !slices.Equal(got, want) {
			t.Fatalf("%s CDS after the default's ConfirmDS = %v, want %v", name, got, want)
		}
	}
	// A KSK rollover of the view moves its entry to the new key in every view's CDS.
	_, err := e.svc.StartRollover(context.Background(), actor, v.ID, "ksk")
	e.must(err)
	nk := e.kskIDs(v.ID)[1]
	want = []string{e.dsOf(def.ID, dk), e.dsOf(v.ID, nk)}
	slices.Sort(want)
	for name, id := range map[string]uuid.UUID{"default": def.ID, "view": v.ID} {
		if got := e.cds(id); !slices.Equal(got, want) {
			t.Fatalf("%s CDS during the view's rollover = %v, want %v", name, got, want)
		}
	}
	// Everything confirmed: the parent is in sync and CDS is withdrawn everywhere.
	e.confirm(v.ID, nk)
	for name, id := range map[string]uuid.UUID{"default": def.ID, "view": v.ID} {
		if got := e.cds(id); len(got) != 0 {
			t.Fatalf("%s CDS after all confirmed = %v", name, got)
		}
	}
}

func TestCDSOfANonSplitZoneIsUnchanged(t *testing.T) {
	e := newEnv(t)
	def := e.family("solo.test.")
	e.mustSign(def.ID)
	got := e.cds(def.ID)
	if want := []string{e.dsOf(def.ID, e.kskIDs(def.ID)[0])}; !slices.Equal(got, want) {
		t.Fatalf("CDS = %v, want only the zone's own %v", got, want)
	}
	// Another signed zone elsewhere (not a view) contributes nothing.
	other := e.family("other.test.")
	e.mustSign(other.ID)
	if got2 := e.cds(def.ID); !slices.Equal(got, got2) {
		t.Fatalf("CDS changed after an unrelated zone was signed: %v -> %v", got, got2)
	}
	// A family whose only signed view is the default publishes the same single entry.
	e.view(def, "internal", false, "10.0.0.0/8")
	if got3 := e.cds(def.ID); !slices.Equal(got, got3) {
		t.Fatalf("CDS changed by an unsigned sibling view: %v -> %v", got, got3)
	}
}

// trustFixture builds a hosted split parent test. with a split child dyn.test.:
//
//	parent views:  default, pv 10.0.0.0/8 (signed), pv3 172.16.0.0/12 (unsigned)
//	child views:   default (signed), cv 10.1.0.0/16 (signed), cv2 10.1.2.0/24 (unsigned)
//
// The parent's default publishes DS for the child's default and cv; pv publishes DS for cv only.
type trustFixture struct {
	*env
	pdef, pv, pv3, cdef, cv, cv2 *zone.Zone
}

func newTrustFixture(t *testing.T) *trustFixture {
	t.Helper()
	e := newEnv(t)
	f := &trustFixture{env: e}
	f.pdef = e.family("test.")
	f.pv = e.view(f.pdef, "pv", true, "10.0.0.0/8")
	f.pv3 = e.view(f.pdef, "pv3", true, "172.16.0.0/12")
	e.ack(f.pdef) // the family's parent, ".", is not hosted; pv3 stays unsigned
	f.cdef = e.family("dyn.test.")
	f.cv = e.view(f.cdef, "cv", true, "10.1.0.0/16")
	f.cv2 = e.view(f.cdef, "cv2", true, "10.1.2.0/24")
	e.mustSign(f.cdef.ID, f.cv.ID)
	e.mustSign(f.pdef.ID, f.pv.ID)
	e.publishDS(f.pdef.ID, f.cdef.ID)
	e.publishDS(f.pdef.ID, f.cv.ID)
	e.publishDS(f.pv.ID, f.cv.ID)
	return f
}

func cellFor(t *testing.T, r *dnssec.TrustReport, parentView, childView uuid.UUID) dnssec.TrustCell {
	t.Helper()
	for _, c := range r.Cells {
		if c.ParentViewID == parentView && c.ChildViewID == childView {
			return c
		}
	}
	t.Fatalf("no cell %s/%s in %+v", parentView, childView, r.Cells)
	return dnssec.TrustCell{}
}

func TestTrustCellsOfAHostedSplitParent(t *testing.T) {
	ctx := context.Background()
	f := newTrustFixture(t)
	r, err := f.svc.FamilyTrust(ctx, f.cv.ID)
	f.must(err)
	if r.Parent.Kind != dnssec.ParentHosted || r.Parent.ZoneID != f.pdef.ID || r.Status != dnssec.TrustInconsistent {
		t.Fatalf("report: parent %+v status %s", r.Parent, r.Status)
	}
	// The pairs a client can select. Parent default never meets cv or cv2 (10.1/16 is inside pv's
	// 10/8), and pv3 (172.16/12) meets only the default child.
	want := []struct {
		parent, child *zone.Zone
		class         dnssec.CellClass
		cidrs         []string
	}{
		{f.pdef, f.cdef, dnssec.CellOK, nil},
		{f.pv, f.cdef, dnssec.CellMissingDS, nil},
		{f.pv, f.cv, dnssec.CellOK, nil},
		{f.pv, f.cv2, dnssec.CellBogus, []string{"10.1.2.0/24"}},
		{f.pv3, f.cdef, dnssec.CellInsecure, nil},
	}
	if len(r.Cells) != len(want) {
		t.Fatalf("%d cells, want %d: %+v", len(r.Cells), len(want), r.Cells)
	}
	for _, w := range want {
		c := cellFor(t, r, w.parent.ID, w.child.ID)
		if c.Class != w.class {
			t.Errorf("(%s, %s): class %s (%s), want %s", c.ParentView, c.ChildView, c.Class, c.Reason, w.class)
		}
		for _, p := range w.cidrs {
			if !slices.Contains(c.CIDRs, netip.MustParsePrefix(p)) {
				t.Errorf("(%s, %s): cidrs %v lack %s", c.ParentView, c.ChildView, c.CIDRs, p)
			}
		}
	}
	// Nested prefixes: pv with the default child is 10/8 minus 10.1/16, an exact cover.
	c := cellFor(t, r, f.pv.ID, f.cdef.ID)
	if c.CIDRCount != 8 || !slices.Contains(c.CIDRs, netip.MustParsePrefix("10.0.0.0/16")) || slices.Contains(c.CIDRs, netip.MustParsePrefix("10.1.0.0/16")) {
		t.Fatalf("(pv, default) cells: %d %v", c.CIDRCount, c.CIDRs)
	}
	c = cellFor(t, r, f.pv.ID, f.cv.ID) // 10.1/16 minus 10.1.2/24
	if c.CIDRCount != 8 || slices.Contains(c.CIDRs, netip.MustParsePrefix("10.1.2.0/24")) {
		t.Fatalf("(pv, cv) cells: %d %v", c.CIDRCount, c.CIDRs)
	}
	if len(r.Blocking) != 2 {
		t.Fatalf("blocking cells: %+v", r.Blocking)
	}
	// The parent's own report lists the same cells from the other side.
	pr, err := f.svc.FamilyTrust(ctx, f.pdef.ID)
	f.must(err)
	if len(pr.Cells) != len(r.Cells) || pr.Parent.Kind != dnssec.ParentExternal {
		t.Fatalf("parent report: %d cells, parent %+v", len(pr.Cells), pr.Parent)
	}
}

func TestTrustRefusesBogusCellsOnDNSSECChanges(t *testing.T) {
	ctx := context.Background()
	f := newTrustFixture(t)

	// Unsigning cv would leave 10.1.0.0/16 (minus 10.1.2.0/24) unsigned under pv's DS: bogus.
	err := f.unsign(f.cv.ID)
	var te *dnssec.TrustError
	if !errors.Is(err, dnssec.ErrTrustCells) || !errors.As(err, &te) {
		t.Fatalf("unsigning a child view below its DS: %v", err)
	}
	if len(te.Cells) == 0 || te.Cells[0].Class != dnssec.CellBogus || te.Cells[0].ChildViewID != f.cv.ID || len(te.Cells[0].CIDRs) == 0 {
		t.Fatalf("refusal cells: %+v", te.Cells)
	}
	if !strings.Contains(err.Error(), "10.1.0.0/") {
		t.Fatalf("message lacks the cells: %v", err)
	}
	if v, _ := f.svc.Get(ctx, f.cv.ID); !v.Enabled {
		t.Fatal("the refused change was applied")
	}

	// Signing the unsigned parent view pv3 would hand cv/default clients a parent without a DS
	// while another parent view has one: missing DS.
	err = f.sign(f.pv3.ID, 13)
	if !errors.Is(err, dnssec.ErrTrustCells) {
		t.Fatalf("signing a parent view without DS records: %v", err)
	}

	// An already bad state stays changeable: cv2 is bogus now; signing it keeps the key of its
	// cell (it becomes missing DS until the DS is published).
	f.must(f.sign(f.cv2.ID, 13))
	r, _ := f.svc.FamilyTrust(ctx, f.cv2.ID)
	if c := cellFor(t, r, f.pv.ID, f.cv2.ID); c.Class != dnssec.CellMissingDS {
		t.Fatalf("(pv, cv2) after signing: %s", c.Class)
	}
	f.publishDS(f.pv.ID, f.cv2.ID)
	r, _ = f.svc.FamilyTrust(ctx, f.cv2.ID)
	if c := cellFor(t, r, f.pv.ID, f.cv2.ID); c.Class != dnssec.CellOK {
		t.Fatalf("(pv, cv2) with DS: %s", c.Class)
	}
}

func TestActivationTrustCheck(t *testing.T) {
	ctx := context.Background()
	f := newTrustFixture(t)
	cv3 := f.view(f.cdef, "cv3", false, "10.5.0.0/16")
	check := func() error {
		return f.zs.Store.InTx(ctx, func(tx pgx.Tx) error { return dnssec.CheckActivationTrust(ctx, tx, cv3.ID) })
	}
	// Unsigned below pv's DS: bogus.
	var te *dnssec.TrustError
	err := check()
	if !errors.Is(err, dnssec.ErrTrustCells) || !errors.As(err, &te) || te.Cells[0].Class != dnssec.CellBogus ||
		!slices.Contains(te.Cells[0].CIDRs, netip.MustParsePrefix("10.5.0.0/16")) {
		t.Fatalf("activating an unsigned view below a DS: %v", err)
	}
	// Signing the staged view is allowed (no client selects it); activation then lacks its DS.
	f.must(f.sign(cv3.ID, 13))
	err = check()
	if !errors.Is(err, dnssec.ErrTrustCells) || !errors.As(err, &te) || te.Cells[0].Class != dnssec.CellMissingDS {
		t.Fatalf("activating a signed view without DS: %v", err)
	}
	f.publishDS(f.pv.ID, cv3.ID)
	if err := check(); err != nil {
		t.Fatalf("activation with the DS published: %v", err)
	}
	// The check works the same after the state flipped.
	cur, _ := f.zs.GetZone(ctx, cv3.ID)
	_, err = f.zs.ActivateView(ctx, actor, cv3.ID, cur.Revision)
	f.must(err)
	if err := check(); err != nil {
		t.Fatalf("check after activation: %v", err)
	}
}

func TestExternalParentNeedsAcknowledgementForMixedViews(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	def := e.family("ext.example.")
	v := e.view(def, "internal", true, "10.0.0.0/8")

	r, err := e.svc.FamilyTrust(ctx, def.ID)
	e.must(err)
	if r.Parent.Kind != dnssec.ParentExternal || r.Mixed || r.Status != dnssec.TrustNotApplicable {
		t.Fatalf("unsigned family: %+v", r)
	}
	// Signing only the default makes the family mixed below an unknown parent.
	err = e.sign(def.ID, 13)
	var te *dnssec.TrustError
	if !errors.Is(err, dnssec.ErrMixedUnacknowledged) || !errors.As(err, &te) {
		t.Fatalf("mixed without acknowledgement: %v", err)
	}
	if got, _ := e.svc.Get(ctx, def.ID); got.Enabled {
		t.Fatal("the refused change was applied")
	}
	_ = v
}

func TestExternalParentAcknowledgement(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	def := e.family("ack.example.")
	v := e.view(def, "internal", true, "10.0.0.0/8")
	late := e.view(def, "late", false, "10.9.0.0/16")

	if err := e.sign(def.ID, 13); !errors.Is(err, dnssec.ErrMixedUnacknowledged) {
		t.Fatalf("mixed without acknowledgement: %v", err)
	}
	cur, _ := e.zs.GetZone(ctx, def.ID)
	if err := e.svc.AcknowledgeExternalParent(ctx, actor, def.ID, cur.Revision-1); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("stale revision: %v", err)
	}
	e.must(e.svc.AcknowledgeExternalParent(ctx, actor, v.ID, cur.Revision)) // any view of the family
	r, err := e.svc.FamilyTrust(ctx, def.ID)
	e.must(err)
	if !r.Parent.Acknowledged || r.Parent.AcknowledgedBy != actor.Name || r.Status != dnssec.TrustAcknowledged || r.Parent.AckRevision != cur.Revision {
		t.Fatalf("after acknowledgement: %+v", r.Parent)
	}
	e.must(e.sign(def.ID, 13)) // now allowed
	if r, _ = e.svc.FamilyTrust(ctx, def.ID); !r.Mixed || r.Status != dnssec.TrustAcknowledged {
		t.Fatalf("mixed family: %+v", r)
	}
	var n int
	e.must(e.zs.Store.Pool.QueryRow(ctx, "SELECT count(*) FROM audit_log WHERE action = 'acknowledgeExternalParent' AND target_id = $1", def.ID.String()).Scan(&n))
	if n != 1 {
		t.Fatalf("audit rows: %d", n)
	}
	// Activating the staged view keeps the mix; an acknowledged family may.
	err = e.zs.Store.InTx(ctx, func(tx pgx.Tx) error { return dnssec.CheckActivationTrust(ctx, tx, late.ID) })
	if err != nil {
		t.Fatalf("activation check of an acknowledged family: %v", err)
	}
}

func TestMixedActivationIsRefusedWithoutAcknowledgement(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	def := e.family("stage.example.")
	late := e.view(def, "late", false, "10.9.0.0/16")
	e.must(e.sign(def.ID, 13)) // staged views do not count: the family serves only the default
	err := e.zs.Store.InTx(ctx, func(tx pgx.Tx) error { return dnssec.CheckActivationTrust(ctx, tx, late.ID) })
	if !errors.Is(err, dnssec.ErrMixedUnacknowledged) {
		t.Fatalf("activating an unsigned view next to a signed default: %v", err)
	}
	e.must(e.sign(late.ID, 13))
	if err := e.zs.Store.InTx(ctx, func(tx pgx.Tx) error { return dnssec.CheckActivationTrust(ctx, tx, late.ID) }); err != nil {
		t.Fatalf("activating a signed view: %v", err)
	}
}

func TestAcknowledgingAHostedParentIsRefused(t *testing.T) {
	ctx := context.Background()
	f := newTrustFixture(t)
	cur, _ := f.zs.GetZone(ctx, f.cdef.ID)
	if err := f.svc.AcknowledgeExternalParent(ctx, actor, f.cdef.ID, cur.Revision); !errors.Is(err, dnssec.ErrParentHosted) {
		t.Fatalf("hosted parent: %v", err)
	}
}
