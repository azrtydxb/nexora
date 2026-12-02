package control

import (
	"context"
	"testing"

	"github.com/google/uuid"

	controlv1 "github.com/piwi3910/nexora/gen/go/nexora/control/v1"
	"github.com/piwi3910/nexora/mgmt/internal/fleet"
	"github.com/piwi3910/nexora/mgmt/internal/store/storetest"
)

const defaultGroup = "00000000-0000-0000-0000-000000000001"

func queued(s *subscriber) *controlv1.ConfigSnapshot {
	select {
	case m := <-s.out:
		return m.GetSnapshot()
	default:
		return nil
	}
}

func TestOfferTargetWithholdsSnapshotRequiringMissingCapability(t *testing.T) {
	h := NewHub(nil, "i")
	snap := &controlv1.ConfigSnapshot{Version: 5, RequiredCapabilities: []string{CapSplitDNSV1}}
	target := fleet.Target{Version: 5, Snapshot: snap}
	ctx := context.Background()

	old := newSubscriber(uuid.NewString(), 0) // Hello without capabilities
	h.offerTarget(ctx, old, target, keySets{})
	if got := queued(old); got != nil {
		t.Fatalf("snapshot requiring %s was offered to an engine without it", CapSplitDNSV1)
	}
	if h.CapabilityWithheldTotal() != 1 {
		t.Fatalf("withheld = %d, want 1", h.CapabilityWithheldTotal())
	}
	h.offerTarget(ctx, old, target, keySets{}) // a repeat is counted, never queued
	if queued(old) != nil || h.CapabilityWithheldTotal() != 2 {
		t.Fatalf("repeat offer: queued or withheld = %d", h.CapabilityWithheldTotal())
	}
	// The version was not consumed: after the engine upgrades and reconnects it is still offered.
	if old.version != 0 {
		t.Fatalf("withheld offer advanced the subscriber version to %d", old.version)
	}

	other := newSubscriber(uuid.NewString(), 0)
	other.capabilities = []string{"something.else"}
	h.offerTarget(ctx, other, target, keySets{})
	if queued(other) != nil {
		t.Fatal("snapshot offered to an engine with only unrelated capabilities")
	}

	capable := newSubscriber(uuid.NewString(), 0)
	capable.capabilities = []string{CapSplitDNSV1}
	h.offerTarget(ctx, capable, target, keySets{})
	if got := queued(capable); got == nil || got.Version != 5 {
		t.Fatalf("capable engine got %v, want version 5", got)
	}
}

func TestOfferTargetWithoutRequirementsStillReachesOldEngines(t *testing.T) {
	h := NewHub(nil, "i")
	old := newSubscriber(uuid.NewString(), 0)
	h.offerTarget(context.Background(), old, fleet.Target{Version: 3, Snapshot: &controlv1.ConfigSnapshot{Version: 3}}, keySets{})
	if got := queued(old); got == nil || got.Version != 3 {
		t.Fatalf("old engine got %v, want version 3", got)
	}
}

func blockerIDs(bs []Blocker) map[string]string {
	m := map[string]string{}
	for _, b := range bs {
		m[b.ID] = b.Kind
	}
	return m
}

func TestSplitDNSCompatible(t *testing.T) {
	st := storetest.New(t)
	ctx := context.Background()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := st.Pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	grp := uuid.MustParse(defaultGroup)
	var other uuid.UUID
	if err := st.Pool.QueryRow(ctx, `insert into engine_groups (name) values ('other') returning id`).Scan(&other); err != nil {
		t.Fatal(err)
	}

	capable := storetest.InsertEngine(t, st, "capable", grp)
	exec(`update engines set capabilities = $2 where id = $1`, capable, []string{CapSplitDNSV1})
	lacking := storetest.InsertEngine(t, st, "lacking", grp)
	revoked := storetest.InsertEngine(t, st, "revoked", grp)
	exec(`update engines set revoked_at = now() where id = $1`, revoked)
	deleted := storetest.InsertEngine(t, st, "deleted", grp)
	exec(`update engines set deleted_at = now() where id = $1`, deleted)
	elsewhere := storetest.InsertEngine(t, st, "elsewhere", other)

	exec(`insert into instances (id, capabilities) values ('live-ok', $1), ('live-old', '{}')`, []string{CapSplitDNSV1})
	exec(`insert into instances (id, heartbeat_at) values ('stale-old', now() - interval '1 hour')`)

	got, err := SplitDNSCompatible(ctx, st.Pool, &grp)
	if err != nil {
		t.Fatal(err)
	}
	ids := blockerIDs(got)
	want := map[string]string{lacking.String(): BlockerEngine, "live-old": BlockerInstance}
	if len(ids) != len(want) {
		t.Fatalf("blockers = %v, want %v", ids, want)
	}
	for id, kind := range want {
		if ids[id] != kind {
			t.Fatalf("blockers = %v, want %v", ids, want)
		}
	}
	for _, b := range got {
		if len(b.Missing) != 1 || b.Missing[0] != CapSplitDNSV1 {
			t.Fatalf("blocker %+v lacks Missing", b)
		}
		if b.Kind == BlockerEngine && b.Name != "lacking" {
			t.Fatalf("engine blocker name = %q", b.Name)
		}
	}

	// Every group when nil: the engine in the other group counts too.
	all, err := SplitDNSCompatible(ctx, st.Pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ids := blockerIDs(all); len(ids) != 3 || ids[elsewhere.String()] != BlockerEngine {
		t.Fatalf("all-group blockers = %v", ids)
	}

	// Scoped to the other group, the first group's engines are not blockers.
	scoped, err := SplitDNSCompatible(ctx, st.Pool, &other)
	if err != nil {
		t.Fatal(err)
	}
	if ids := blockerIDs(scoped); ids[lacking.String()] != "" || ids[elsewhere.String()] != BlockerEngine {
		t.Fatalf("scoped blockers = %v", ids)
	}

	// Once everything live advertises the capability, nothing blocks.
	exec(`update engines set capabilities = $1 where id in ($2, $3)`, []string{CapSplitDNSV1}, lacking, elsewhere)
	exec(`update instances set capabilities = $1 where id = 'live-old'`, []string{CapSplitDNSV1})
	none, err := SplitDNSCompatible(ctx, st.Pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(none) != 0 {
		t.Fatalf("blockers = %+v, want none", none)
	}
}

func TestHeartbeatAdvertisesManagementCapabilities(t *testing.T) {
	st := storetest.New(t)
	ctx := context.Background()
	if err := upsertInstance(ctx, st, "mgmt-1"); err != nil {
		t.Fatal(err)
	}
	var caps []string
	if err := st.Pool.QueryRow(ctx, `select capabilities from instances where id = 'mgmt-1'`).Scan(&caps); err != nil {
		t.Fatal(err)
	}
	if len(caps) != 1 || caps[0] != CapSplitDNSV1 {
		t.Fatalf("capabilities = %v", caps)
	}
	// A heartbeat refreshes the capabilities of a row an older binary created.
	if _, err := st.Pool.Exec(ctx, `update instances set capabilities = '{}' where id = 'mgmt-1'`); err != nil {
		t.Fatal(err)
	}
	if err := upsertInstance(ctx, st, "mgmt-1"); err != nil {
		t.Fatal(err)
	}
	if err := st.Pool.QueryRow(ctx, `select capabilities from instances where id = 'mgmt-1'`).Scan(&caps); err != nil || len(caps) != 1 {
		t.Fatalf("capabilities after heartbeat = %v (%v)", caps, err)
	}
}

func TestNormalizeCapabilities(t *testing.T) {
	got := normalizeCapabilities([]string{"b", "", "a", "b"})
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("got %v", got)
	}
	if normalizeCapabilities(nil) == nil {
		t.Fatal("nil must normalize to an empty, non-nil slice (column is NOT NULL)")
	}
}
