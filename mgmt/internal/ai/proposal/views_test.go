package proposal_test

import (
	"context"
	"slices"
	"testing"

	"github.com/piwi3910/nexora/mgmt/internal/ai/proposal"
	"github.com/piwi3910/nexora/mgmt/internal/store/storetest"
)

// The RPZ validation checks rules against hosted zone families, each name once even when the
// family has named views.
func TestHostedZonesAreListedOncePerFamily(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t)
	if _, err := st.Pool.Exec(ctx, `insert into zones(name, kind, soa_mname, soa_rname) values ('corp.example.', 'primary', 'ns1.corp.example.', 'hostmaster.corp.example.')`); err != nil {
		t.Fatal(err)
	}
	for _, view := range []struct{ name, cidr string }{{"internal", "10.0.0.0/8"}, {"vpn", "172.16.0.0/12"}} {
		if _, err := st.Pool.Exec(ctx, `WITH d AS (SELECT id FROM zones WHERE name = 'corp.example.' AND view_of IS NULL),
			v AS (INSERT INTO zones (name, kind, soa_mname, soa_rname, view_of, view_name, state)
				SELECT 'corp.example.', 'primary', 'ns1.corp.example.', 'hostmaster.corp.example.', id, $1, 'staged' FROM d RETURNING id)
			INSERT INTO zone_view_cidrs (family_id, view_id, cidr) SELECT (SELECT id FROM d), id, $2::cidr FROM v`, view.name, view.cidr); err != nil {
			t.Fatal(err)
		}
	}
	v := &proposal.Validator{Store: st}
	zones, err := v.HostedZonesForTest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(zones, []string{"corp.example"}) {
		t.Fatalf("hosted zones = %v, want corp.example once", zones)
	}
}
