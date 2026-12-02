package tsigkey_test

import (
	"context"
	"errors"
	"testing"

	"github.com/piwi3910/nexora/mgmt/internal/store/storetest"
	"github.com/piwi3910/nexora/mgmt/internal/tsigkey"
)

// A key that a split-horizon binding table names is in use, even when no zone column does.
func TestDeleteKeyInUseByViewBindings(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t)
	s := &tsigkey.Service{Store: st, Box: kekBox(t)}
	keys := map[string]tsigkey.Key{}
	for _, n := range []string{"bound.", "notified.", "pulled.", "free."} {
		k, err := s.Create(ctx, admin, n, "hmac-sha256", "")
		if err != nil {
			t.Fatal(err)
		}
		keys[n] = k.Key
	}
	var zoneID string
	if err := st.Pool.QueryRow(ctx, `INSERT INTO zones (name, kind, soa_mname, soa_rname) VALUES ('v.test.', 'primary', 'ns.v.test.', 'h.v.test.') RETURNING id`).Scan(&zoneID); err != nil {
		t.Fatal(err)
	}
	// Bindings only (the zone's own columns do not reference the keys).
	for _, q := range []struct{ sql, key string }{
		{`INSERT INTO zone_view_transfer_bindings (family_id, view_id, tsig_key_id) VALUES ($1, $1, $2)`, "bound."},
		{`INSERT INTO zone_view_notify_bindings (family_id, view_id, address, tsig_key_id) VALUES ($1, $1, '192.0.2.1:53', $2)`, "notified."},
		{`INSERT INTO zone_view_upstream_bindings (family_id, view_id, address, tsig_key_id) VALUES ($1, $1, '192.0.2.2:53', $2)`, "pulled."},
	} {
		if _, err := st.Pool.Exec(ctx, q.sql, zoneID, keys[q.key].ID); err != nil {
			t.Fatalf("%s: %v", q.key, err)
		}
	}
	for name, k := range keys {
		err := s.Delete(ctx, admin, k.ID, k.Revision)
		switch {
		case name == "free.":
			if err != nil {
				t.Fatalf("delete unused key: %v", err)
			}
		case !errors.Is(err, tsigkey.ErrInUse):
			t.Fatalf("%s: got %v, want ErrInUse", name, err)
		}
	}
}
