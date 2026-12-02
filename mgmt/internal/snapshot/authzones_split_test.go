package snapshot_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	controlv1 "github.com/piwi3910/nexora/gen/go/nexora/control/v1"
	"github.com/piwi3910/nexora/mgmt/internal/auth"
	"github.com/piwi3910/nexora/mgmt/internal/snapshot"
	"github.com/piwi3910/nexora/mgmt/internal/store"
	"github.com/piwi3910/nexora/mgmt/internal/store/storetest"
	"github.com/piwi3910/nexora/mgmt/internal/zone"
)

var splitActor = auth.Actor{Type: "user", ID: "t", Name: "t"}

type splitFx struct {
	t  *testing.T
	st *store.Store
	s  *zone.Service
}

func newSplitFx(t *testing.T) *splitFx {
	t.Helper()
	st := storetest.New(t)
	s := &zone.Service{Store: st, Now: time.Now}
	s.SplitDNSGate = func(context.Context, pgx.Tx, *uuid.UUID) ([]zone.Blocker, error) { return nil, nil }
	s.ActivationTrust = func(context.Context, pgx.Tx, uuid.UUID) error { return nil }
	if _, err := snapshot.EnsureInitial(context.Background(), st, s.Build); err != nil {
		t.Fatal(err)
	}
	return &splitFx{t: t, st: st, s: s}
}

func (f *splitFx) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *splitFx) zone(name string) *zone.Zone {
	f.t.Helper()
	z, err := f.s.CreateZone(context.Background(), splitActor, zone.CreateZoneInput{Name: name, Kind: "primary", DefaultTTL: 300,
		SOA: zone.SOA{MName: "ns1." + name, RName: "h." + name}, Nameservers: []string{"ns1." + name}})
	f.must(err)
	return z
}

func (f *splitFx) view(familyID uuid.UUID, name string, activate bool, cidrs ...string) *zone.Zone {
	f.t.Helper()
	ctx := context.Background()
	v, err := f.s.CreateView(ctx, splitActor, familyID, zone.CreateViewInput{Name: name, CIDRs: cidrs, Nameservers: []string{"ns1.example.test."}})
	f.must(err)
	if activate {
		f.transfer(familyID)
		v = f.transfer(v.ID)
		v, err = f.s.ActivateView(ctx, splitActor, v.ID, v.Revision)
		f.must(err)
	}
	return v
}

// transfer gives a zone explicit transfer peers and its own TSIG key, which a split family needs.
func (f *splitFx) transfer(id uuid.UUID) *zone.Zone {
	f.t.Helper()
	ctx := context.Background()
	cur, err := f.s.GetZone(ctx, id)
	f.must(err)
	if len(cur.TransferAllowCIDRs) > 0 {
		return cur
	}
	var key uuid.UUID
	f.must(f.st.Pool.QueryRow(ctx, `INSERT INTO tsig_keys (name, algorithm, secret_envelope) VALUES ($1, 'hmac-sha256', 'NXE1'::bytea) RETURNING id`,
		"k-"+id.String()+".").Scan(&key))
	z, err := f.s.UpdateZone(ctx, splitActor, id, zone.UpdateZoneInput{Revision: cur.Revision,
		Transfer: &zone.TransferInput{AllowCIDRs: []string{"192.0.2.0/24"}, TSIGKeyID: &key}})
	f.must(err)
	return z
}

// build runs the snapshot builder for a group in a rolled-back transaction.
func (f *splitFx) build(group uuid.UUID, budget int64) (*controlv1.ConfigSnapshot, error) {
	f.t.Helper()
	ctx := context.Background()
	tx, err := f.st.Pool.Begin(ctx)
	f.must(err)
	defer tx.Rollback(ctx)
	return snapshot.BuildForGroup(ctx, tx, 99, snapshot.BuildConfig{AuthMemoryBudget: budget}, group)
}

func (f *splitFx) exec(sql string, args ...any) {
	f.t.Helper()
	_, err := f.st.Pool.Exec(context.Background(), sql, args...)
	f.must(err)
}

func zoneKeys(snap *controlv1.ConfigSnapshot) []string {
	var out []string
	for _, az := range snap.AuthZones {
		out = append(out, az.Name+"|"+az.ViewName)
	}
	return out
}

func TestDefaultOnlySnapshotUnchanged(t *testing.T) {
	f := newSplitFx(t)
	f.zone("plain.test.")
	// A staged view does not make a family split: the family is published exactly as before.
	def := f.zone("staged.test.")
	f.view(def.ID, "later", false, "192.168.1.0/24")

	snap, err := f.build(store.DefaultEngineGroupID, 1) // a 1-byte budget must not matter without a split family
	if err != nil {
		t.Fatal(err)
	}
	if got, want := zoneKeys(snap), []string{"plain.test.|", "staged.test.|"}; !slices.Equal(got, want) {
		t.Fatalf("zones %v, want %v", got, want)
	}
	for _, az := range snap.AuthZones {
		if az.ZoneId != "" || az.FamilyId != "" || az.ViewName != "" || len(az.MatchCidrs) != 0 || az.ConfigRevision != 0 ||
			len(az.TransferBindKeys) != 0 || az.State != controlv1.AuthViewState_AUTH_VIEW_STATE_UNSPECIFIED {
			t.Fatalf("%s carries split fields on a default-only install: %+v", az.Name, az)
		}
		if az.Image == nil || az.Image.Sha256 == "" || az.Image.Size == 0 {
			t.Fatalf("%s lost its image: %+v", az.Name, az.Image)
		}
	}
	if len(snap.RequiredCapabilities) != 0 {
		t.Fatalf("required capabilities %v without a split family", snap.RequiredCapabilities)
	}
	// A default-only zone without a usable image is still not listed (today's behaviour).
	f.exec(`DELETE FROM zone_images WHERE zone_id = (SELECT id FROM zones WHERE name = 'plain.test.')`)
	snap, err = f.build(store.DefaultEngineGroupID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := zoneKeys(snap), []string{"staged.test.|"}; !slices.Equal(got, want) {
		t.Fatalf("zones %v, want %v", got, want)
	}
}

func TestSplitFamilyEmitsEveryViewInOrder(t *testing.T) {
	f := newSplitFx(t)
	aaa := f.zone("aaa.test.") // default-only family sorts first and stays plain
	def := f.zone("split.test.")
	internal := f.view(def.ID, "internal", true, "192.168.10.0/24", "10.0.0.0/8", "2001:db8::/32")
	guest := f.view(def.ID, "guest", true, "172.16.0.0/12")
	f.view(def.ID, "lab", false, "198.51.100.0/24") // staged: not published
	var keyID uuid.UUID
	f.must(f.st.Pool.QueryRow(context.Background(),
		`INSERT INTO tsig_keys (name, algorithm, secret_envelope) VALUES ('guest-xfr.', 'hmac-sha256', 'NXE1'::bytea) RETURNING id`).Scan(&keyID))
	var err error
	guest, err = f.s.BindTransferKey(context.Background(), splitActor, guest.ID, guest.Revision, keyID)
	f.must(err)

	snap, err := f.build(store.DefaultEngineGroupID, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"aaa.test.|", "split.test.|", "split.test.|guest", "split.test.|internal"}
	if got := zoneKeys(snap); !slices.Equal(got, want) {
		t.Fatalf("zones %v, want %v (staged view must not appear)", got, want)
	}
	plain, d, g, i := snap.AuthZones[0], snap.AuthZones[1], snap.AuthZones[2], snap.AuthZones[3]
	// A plain zone beside a split family carries its zone id (the engine keys such a snapshot by
	// id throughout and rejects one without), but no other split field.
	if plain.ZoneId != aaa.ID.String() || plain.FamilyId != "" || plain.ViewName != "" || len(plain.MatchCidrs) != 0 {
		t.Fatalf("plain zone beside a split family: %+v", plain)
	}
	for _, c := range []struct {
		az             *controlv1.AuthZone
		id, view       string
		cidrs, bindKey []string
		rev            uint64
	}{
		{d, def.ID.String(), "", nil, nil, 0},
		{g, guest.ID.String(), "guest", []string{"172.16.0.0/12"}, []string{"guest-xfr."}, 0},
		{i, internal.ID.String(), "internal", []string{"10.0.0.0/8", "192.168.10.0/24", "2001:db8::/32"}, nil, 0},
	} {
		az := c.az
		if az.ZoneId != c.id || az.FamilyId != def.ID.String() || az.ViewName != c.view ||
			!slices.Equal(az.MatchCidrs, c.cidrs) || !slices.Equal(az.TransferBindKeys, c.bindKey) ||
			az.State != controlv1.AuthViewState_AUTH_VIEW_STATE_ACTIVE || az.ConfigRevision == 0 ||
			az.Image == nil || az.Image.Sha256 == "" {
			t.Fatalf("view %q: %+v", c.view, az)
		}
	}
	if !slices.Equal(snap.RequiredCapabilities, []string{"split_dns.v1"}) {
		t.Fatalf("required capabilities %v", snap.RequiredCapabilities)
	}
}

func TestActiveViewWithoutImageIsUnavailableNotDropped(t *testing.T) {
	f := newSplitFx(t)
	def := f.zone("split.test.")
	internal := f.view(def.ID, "internal", true, "192.168.10.0/24")
	f.exec(`DELETE FROM zone_images WHERE zone_id = $1`, internal.ID)

	snap, err := f.build(store.DefaultEngineGroupID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := zoneKeys(snap), []string{"split.test.|", "split.test.|internal"}; !slices.Equal(got, want) {
		t.Fatalf("zones %v, want %v", got, want)
	}
	az := snap.AuthZones[1]
	if az.State != controlv1.AuthViewState_AUTH_VIEW_STATE_UNAVAILABLE || az.ZoneId != internal.ID.String() ||
		!slices.Equal(az.MatchCidrs, []string{"192.168.10.0/24"}) {
		t.Fatalf("view without image: %+v", az)
	}
	if snap.AuthZones[0].State != controlv1.AuthViewState_AUTH_VIEW_STATE_ACTIVE {
		t.Fatalf("default must stay active: %+v", snap.AuthZones[0])
	}
}

func TestRequiredCapabilitiesOnlyOnSplitGroup(t *testing.T) {
	f := newSplitFx(t)
	var groupA, groupB uuid.UUID
	f.must(f.st.Pool.QueryRow(context.Background(), `INSERT INTO engine_groups (name) VALUES ('a') RETURNING id`).Scan(&groupA))
	f.must(f.st.Pool.QueryRow(context.Background(), `INSERT INTO engine_groups (name) VALUES ('b') RETURNING id`).Scan(&groupB))
	def := f.zone("split.test.")
	f.exec(`UPDATE zones SET engine_group_id = $1 WHERE id = $2`, groupA, def.ID)
	f.view(def.ID, "internal", true, "192.168.10.0/24")
	other := f.zone("other.test.")
	f.exec(`UPDATE zones SET engine_group_id = $1 WHERE id = $2`, groupB, other.ID)

	for _, c := range []struct {
		group uuid.UUID
		caps  []string
		zones int
	}{
		{groupA, []string{"split_dns.v1"}, 2},
		{groupB, nil, 1},
		{store.DefaultEngineGroupID, nil, 0},
	} {
		snap, err := f.build(c.group, 0)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(snap.RequiredCapabilities, c.caps) || len(snap.AuthZones) != c.zones {
			t.Fatalf("group %s: caps %v zones %v", c.group, snap.RequiredCapabilities, zoneKeys(snap))
		}
	}
}

// usedBytes recomputes what the budget counts: image and journal raw sizes plus the matcher estimate.
func (f *splitFx) usedBytes(matcher int64) int64 {
	f.t.Helper()
	var n int64
	f.must(f.st.Pool.QueryRow(context.Background(), `SELECT
		(SELECT coalesce(sum(i.raw_size), 0) FROM zones z JOIN zone_images i ON i.zone_id = z.id AND i.seq = z.image_seq WHERE z.state = 'active')
		+ (SELECT coalesce(sum(raw_size), 0) FROM zone_journal)`).Scan(&n))
	return n + matcher
}

func TestBudgetCountsImagesJournalsAndMatchers(t *testing.T) {
	f := newSplitFx(t)
	def := f.zone("split.test.")
	f.view(def.ID, "internal", true, "192.168.10.0/24", "10.0.0.0/8", "2001:db8::/32")
	_, err := f.s.CreateRecord(context.Background(), splitActor, def.ID, zone.RecordInput{Name: "www.split.test.", Type: "A", TTL: 300, Data: "192.0.2.1"})
	f.must(err)
	// 2 IPv4 prefixes -> 5 boundaries x 5 bytes; 1 IPv6 prefix -> 3 boundaries x 17 bytes.
	used := f.usedBytes(5*5 + 3*17)

	if _, err := f.build(store.DefaultEngineGroupID, used); err != nil {
		t.Fatalf("exactly at the budget must publish: %v", err)
	}
	_, err = f.build(store.DefaultEngineGroupID, used-1)
	if !errors.Is(err, snapshot.ErrAuthMemoryBudget) {
		t.Fatalf("one byte over the budget must be refused, got %v", err)
	}
}

func TestOverBudgetPublicationRefusedAndPreviousSnapshotKept(t *testing.T) {
	f := newSplitFx(t)
	ctx := context.Background()
	def := f.zone("split.test.")
	f.view(def.ID, "internal", true, "192.168.10.0/24")
	before, _, err := snapshot.Latest(ctx, f.st.Pool)
	f.must(err)

	f.s.Build = snapshot.BuildConfig{AuthMemoryBudget: 1}
	_, err = f.s.CreateRecord(ctx, splitActor, def.ID, zone.RecordInput{Name: "www.split.test.", Type: "A", TTL: 300, Data: "192.0.2.1"})
	if !errors.Is(err, snapshot.ErrAuthMemoryBudget) {
		t.Fatalf("edit over budget: %v", err)
	}
	after, snap, err := snapshot.Latest(ctx, f.st.Pool)
	f.must(err)
	if after != before {
		t.Fatalf("a refused publication moved the version %d -> %d", before, after)
	}
	if len(snap.AuthZones) != 2 {
		t.Fatalf("previous snapshot lost zones: %v", zoneKeys(snap))
	}
	var n int
	f.must(f.st.Pool.QueryRow(ctx, `SELECT count(*) FROM zone_records WHERE zone_id = $1 AND owner = 'www.split.test.'`, def.ID).Scan(&n))
	if n != 0 {
		t.Fatal("the refused edit was committed")
	}
}

func TestActivationPublishesViewInOneSnapshot(t *testing.T) {
	f := newSplitFx(t)
	ctx := context.Background()
	def := f.zone("split.test.")
	v := f.view(def.ID, "internal", false, "192.168.10.0/24")
	staged, snap, err := snapshot.Latest(ctx, f.st.Pool)
	f.must(err)
	if len(snap.AuthZones) != 1 || len(snap.RequiredCapabilities) != 0 {
		t.Fatalf("staged view leaked into version %d: %v", staged, zoneKeys(snap))
	}
	f.transfer(def.ID)
	v = f.transfer(v.ID)
	staged, _, err = snapshot.Latest(ctx, f.st.Pool) // the transfer edits published too
	f.must(err)
	_, err = f.s.ActivateView(ctx, splitActor, v.ID, v.Revision)
	f.must(err)
	active, snap, err := snapshot.Latest(ctx, f.st.Pool)
	f.must(err)
	if active != staged+1 {
		t.Fatalf("activation took %d versions", active-staged)
	}
	if got, want := zoneKeys(snap), []string{"split.test.|", "split.test.|internal"}; !slices.Equal(got, want) ||
		snap.AuthZones[1].Image.GetSha256() == "" || !slices.Equal(snap.AuthZones[1].MatchCidrs, []string{"192.168.10.0/24"}) ||
		!slices.Equal(snap.RequiredCapabilities, []string{"split_dns.v1"}) {
		t.Fatalf("activation snapshot: %v caps %v", zoneKeys(snap), snap.RequiredCapabilities)
	}
}
