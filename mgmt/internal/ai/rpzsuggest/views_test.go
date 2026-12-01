package rpzsuggest_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/piwi3910/nexora/mgmt/internal/ai/rpzsuggest"
	"github.com/piwi3910/nexora/mgmt/internal/store/storetest"
)

// A zone family with named views shares one name: it is one hosted zone for look-alike checks,
// listed once, and the look-alike input appears once.
func TestHostedZonesAreListedOncePerFamily(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t)
	now := time.Now()
	b := seedTraffic(t, st, now) // inserts corp.example.
	if _, err := st.Pool.Exec(ctx, `WITH d AS (SELECT id FROM zones WHERE name = 'corp.example.'),
		v AS (INSERT INTO zones (name, kind, soa_mname, soa_rname, view_of, view_name, state)
			SELECT 'corp.example.', 'primary', 'ns1.corp.example.', 'hostmaster.corp.example.', id, 'internal', 'staged' FROM d RETURNING id)
		INSERT INTO zone_view_cidrs (family_id, view_id, cidr) SELECT (SELECT id FROM d), id, '10.0.0.0/8' FROM v`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `insert into zones(name, kind, soa_mname, soa_rname) values ('other.example.', 'primary', 'ns.', 'h.')`); err != nil {
		t.Fatal(err)
	}
	names, err := rpzsuggest.ZoneRegistrables(ctx, st)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"corp.example", "other.example"}) {
		t.Fatalf("hosted zones = %v, want each family once", names)
	}
	inputs, err := rpzsuggest.Collect(ctx, st, b, now)
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, in := range inputs {
		if in.Name == "crop.example" {
			seen++
		}
	}
	if seen != 1 {
		t.Fatalf("look-alike of a zone with views appears %d times: %+v", seen, inputs)
	}
}
