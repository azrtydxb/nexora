package catzone_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/piwi3910/nexora/mgmt/internal/catzone"
	"github.com/piwi3910/nexora/mgmt/internal/zone"
)

// Catalog consumers create default zones only; named views are never catalog members or catalog
// zones (split-DNS decision Q10).
func TestCatalogsNeverHostViews(t *testing.T) {
	ctx := context.Background()
	env := newCatEnv(t)
	cons := env.createCatalog(t, catzone.CreateInput{Name: "cat.remote.", Role: "consumer",
		Primaries: []zone.Endpoint{{Address: "127.0.0.1:5399", TSIGKeyID: env.tsigKey(t)}}})
	env.loadCatalog(t, cons, 1, `version 0 IN TXT "2"
la.zones 0 IN PTR a.remote.`)
	must(t, env.svc.Reconcile(ctx, cons.ZoneID))
	a := env.zoneByName(t, "a.remote.")
	if a == nil || a.ViewOf != nil {
		t.Fatalf("the consumer must create a default zone: %+v", a)
	}
	var viewMembers int
	must(t, env.st.Pool.QueryRow(ctx, "SELECT count(*) FROM zones WHERE catalog_zone_id IS NOT NULL AND view_of IS NOT NULL").Scan(&viewMembers))
	if viewMembers != 0 {
		t.Fatalf("%d catalog members are named views", viewMembers)
	}

	mk := func(name string) error {
		_, err := env.zones.CreateView(ctx, testActor, a.ID, zone.CreateViewInput{Name: name, CIDRs: []string{"10.0.0.0/8"}, Nameservers: []string{"ns.remote."}})
		return err
	}
	if err := mk("internal"); !errors.Is(err, zone.ErrViewCatalog) {
		t.Fatalf("a view on a consumer-created member: %v, want view_catalog", err)
	}
	if _, err := env.zones.CreateView(ctx, testActor, cons.ZoneID, zone.CreateViewInput{Name: "internal", CIDRs: []string{"10.0.0.0/8"}, Nameservers: []string{"ns.remote."}}); !errors.Is(err, zone.ErrViewCatalog) {
		t.Fatalf("a view on the consumer catalog zone: %v, want view_catalog", err)
	}

	prod := env.createCatalog(t, catzone.CreateInput{Name: "catalog.test.", Role: "producer", Transfer: zone.TransferInput{AllowCIDRs: []string{"127.0.0.1/32"}}})
	member := env.createMember(t, "m.test.", prod.ID)
	for _, c := range []struct {
		what string
		id   uuid.UUID
	}{{"producer member", member}, {"producer catalog zone", prod.ZoneID}} {
		if _, err := env.zones.CreateView(ctx, testActor, c.id, zone.CreateViewInput{Name: "internal", CIDRs: []string{"10.0.0.0/8"}, Nameservers: []string{"ns.test."}}); !errors.Is(err, zone.ErrViewCatalog) {
			t.Fatalf("a view on a %s: %v, want view_catalog", c.what, err)
		}
	}

	// A zone that has views cannot join a catalog.
	env.operatorZone(t, "ops.test.")
	ops := env.zoneByName(t, "ops.test.")
	if _, err := env.zones.CreateView(ctx, testActor, ops.ID, zone.CreateViewInput{Name: "internal", CIDRs: []string{"10.0.0.0/8"}, Nameservers: []string{"ns.ops.test."}}); err != nil {
		t.Fatal(err)
	}
	ops = env.zoneByName(t, "ops.test.")
	joined := &prod.ID
	if _, err := env.zones.UpdateZone(ctx, testActor, ops.ID, zone.UpdateZoneInput{Revision: ops.Revision, CatalogZoneID: &joined}); !errors.Is(err, zone.ErrViewCatalog) {
		t.Fatalf("joining a catalog with views: %v, want view_catalog", err)
	}
}

// A catalog that drops a member which meanwhile grew views keeps the zone and records a clash
// instead of failing the whole reconciliation.
func TestConsumerKeepsMemberWithViews(t *testing.T) {
	ctx := context.Background()
	env := newCatEnv(t)
	cons := env.createCatalog(t, catzone.CreateInput{Name: "cat.remote.", Role: "consumer",
		Primaries: []zone.Endpoint{{Address: "127.0.0.1:5399", TSIGKeyID: env.tsigKey(t)}}})
	env.loadCatalog(t, cons, 1, `version 0 IN TXT "2"
la.zones 0 IN PTR a.remote.`)
	must(t, env.svc.Reconcile(ctx, cons.ZoneID))
	a := env.zoneByName(t, "a.remote.")
	// Only raw SQL can give a catalog member a view (the service refuses).
	_, err := env.st.Pool.Exec(ctx, `WITH v AS (
		INSERT INTO zones (name, kind, soa_mname, soa_rname, view_of, view_name, state, engine_group_id)
		SELECT name, 'primary', 'ns.', 'h.', id, 'internal', 'staged', engine_group_id FROM zones WHERE id = $1 RETURNING id)
		INSERT INTO zone_view_cidrs (family_id, view_id, cidr) SELECT $1, id, '10.0.0.0/8' FROM v`, a.ID)
	must(t, err)
	env.loadCatalog(t, cons, 2, `version 0 IN TXT "2"`)
	if err := env.svc.Reconcile(ctx, cons.ZoneID); err != nil {
		t.Fatalf("reconcile with a member that has views: %v", err)
	}
	if env.zoneByName(t, "a.remote.") == nil {
		t.Fatal("a member with views must not be deleted by the catalog")
	}
	if v := env.get(t, cons.ID); !hasMember(v, "a.remote.", "clash") {
		t.Fatalf("no clash recorded: %+v", v.Members)
	}
}
