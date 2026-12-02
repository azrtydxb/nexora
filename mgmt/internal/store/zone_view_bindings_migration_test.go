package store_test

import (
	"testing"
)

// Migration 01402 mirrors the endpoints of existing zones into the binding tables, moves the
// binding revision with endpoint and kind changes, and reverses cleanly.
func TestZoneViewBindingsMigration(t *testing.T) {
	ctx, st := zvOpen(t)
	p := zvProvider(t, st)
	if _, err := p.UpTo(ctx, 1400); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := st.Pool.QueryRow(ctx, `insert into zones (name, kind, soa_mname, soa_rname, notify_targets, primaries)
		values ('old.example.', 'secondary', 'ns.', 'h.',
		'[{"address":"192.0.2.1:53","tsig_key_id":null},{"address":"192.0.2.1:53","tsig_key_id":null}]',
		'[{"address":"192.0.2.9:53","tsig_key_id":null}]') returning id`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := p.UpTo(ctx, 1402); err != nil {
		t.Fatal(err)
	}
	count := func(table string) (n int) {
		t.Helper()
		if err := st.Pool.QueryRow(ctx, "select count(*) from "+table+" where view_id = $1 and family_id = $1", id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count("zone_view_notify_bindings"); n != 1 {
		t.Fatalf("notify mirror rows = %d, want 1 (duplicates collapse)", n)
	}
	if n := count("zone_view_upstream_bindings"); n != 1 {
		t.Fatalf("upstream mirror rows = %d, want 1", n)
	}
	rev := func() (n int64) {
		t.Helper()
		if err := st.Pool.QueryRow(ctx, "select binding_revision from zones where id = $1", id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if rev() != 1 {
		t.Fatalf("binding_revision after migration = %d, want 1", rev())
	}
	if _, err := st.Pool.Exec(ctx, "update zones set serial = serial + 1 where id = $1", id); err != nil {
		t.Fatal(err)
	}
	if rev() != 1 {
		t.Fatal("a serial change must not move the binding revision")
	}
	if _, err := st.Pool.Exec(ctx, `update zones set primaries = '[{"address":"192.0.2.10:53","tsig_key_id":null,"local_address":"192.0.2.2","local_address_nat_ack":true}]' where id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if rev() != 2 {
		t.Fatalf("binding_revision after an upstream change = %d, want 2", rev())
	}
	var local string
	var ack bool
	if err := st.Pool.QueryRow(ctx, "select local_address, nat_ack from zone_view_upstream_bindings where view_id = $1", id).Scan(&local, &ack); err != nil || local != "192.0.2.2" || !ack {
		t.Fatalf("upstream mirror = %q %v %v", local, ack, err)
	}
	if _, err := st.Pool.Exec(ctx, "update zones set kind = 'primary', primaries = '[]' where id = $1", id); err != nil {
		t.Fatal(err)
	}
	if rev() != 3 {
		t.Fatalf("binding_revision after a kind change = %d, want 3", rev())
	}

	// Down removes the binding schema and Up restores it.
	if err := st.MigrateDownTo(ctx, 1400); err != nil {
		t.Fatalf("down: %v", err)
	}
	var gone bool
	if err := st.Pool.QueryRow(ctx, "select to_regclass('zone_view_transfer_bindings') is null").Scan(&gone); err != nil || !gone {
		t.Fatalf("binding tables after down: gone=%v err=%v", gone, err)
	}
	if _, err := p.UpTo(ctx, 1402); err != nil {
		t.Fatalf("up again: %v", err)
	}
}
