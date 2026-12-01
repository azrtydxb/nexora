package store_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/piwi3910/nexora/e2e/harness"
	"github.com/piwi3910/nexora/mgmt/internal/store"
	"github.com/piwi3910/nexora/mgmt/migrations"
)

func zvProvider(t *testing.T, st *store.Store) *goose.Provider {
	t.Helper()
	db := stdlib.OpenDBFromPool(st.Pool)
	t.Cleanup(func() { _ = db.Close() })
	p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func zvOpen(t *testing.T) (context.Context, *store.Store) {
	t.Helper()
	pg := harness.New(t).StartPostgres()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	t.Cleanup(cancel)
	st, err := store.Open(ctx, pg.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	return ctx, st
}

const zvInsertZone = `insert into zones (name, kind, soa_mname, soa_rname) values ($1, 'primary', 'ns.', 'h.') returning id`

// Existing zones become defaults: same ID, no view columns set, still unique by name.
func TestZoneViewsMigrationKeepsExistingZone(t *testing.T) {
	ctx, st := zvOpen(t)
	p := zvProvider(t, st)
	if _, err := p.UpTo(ctx, 1399); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := st.Pool.QueryRow(ctx, zvInsertZone, "old.example.").Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := p.UpTo(ctx, 1400); err != nil {
		t.Fatal(err)
	}
	var viewOf, viewName *string
	var state string
	var rev int64
	var name string
	if err := st.Pool.QueryRow(ctx, `select name, view_of::text, view_name, state, config_revision from zones where id = $1`, id).
		Scan(&name, &viewOf, &viewName, &state, &rev); err != nil {
		t.Fatal(err)
	}
	if name != "old.example." || viewOf != nil || viewName != nil || state != "active" || rev != 1 {
		t.Fatalf("migrated zone = %q %v %v %q %d, want an active default", name, viewOf, viewName, state, rev)
	}
	// Default behaviour is unchanged: a second default of the same name is still refused.
	if _, err := st.Pool.Exec(ctx, zvInsertZone, "old.example."); !zvIsCode(err, "23505") {
		t.Fatalf("duplicate default: %v, want unique violation", err)
	}
}

func zvIsCode(err error, code string) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == code
}

func zvIsConstraint(err error, name string) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.ConstraintName == name
}

type zvEnv struct {
	ctx context.Context
	db  *pgxpool.Pool
	seq int
}

func (e *zvEnv) tx(t *testing.T, fn func(tx pgx.Tx)) error {
	t.Helper()
	tx, err := e.db.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(e.ctx) }()
	fn(tx)
	return tx.Commit(e.ctx)
}

func (e *zvEnv) must(t *testing.T, tx pgx.Tx, sql string, args ...any) {
	t.Helper()
	if _, err := tx.Exec(e.ctx, sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func (e *zvEnv) defaultZone(t *testing.T, name string) string {
	t.Helper()
	var id string
	if err := e.db.QueryRow(e.ctx, zvInsertZone, name).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

const zvInsertView = `insert into zones (name, kind, soa_mname, soa_rname, view_of, view_name, engine_group_id, catalog_zone_id)
	select name, kind, soa_mname, soa_rname, id, $2, engine_group_id, null from zones where id = $1 returning id`

// view inserts a named view of def plus its CIDRs inside tx.
func (e *zvEnv) view(t *testing.T, tx pgx.Tx, def, label string, cidrs ...string) string {
	t.Helper()
	var id string
	if err := tx.QueryRow(e.ctx, zvInsertView, def, label).Scan(&id); err != nil {
		t.Fatalf("insert view %s: %v", label, err)
	}
	for _, c := range cidrs {
		e.must(t, tx, `insert into zone_view_cidrs (family_id, cidr, view_id) values ($1, $2, $3)`, def, c, id)
	}
	return id
}

func (e *zvEnv) newName() string {
	e.seq++
	return fmt.Sprintf("z%d.example.", e.seq)
}

// wantReject runs fn in a transaction and requires the commit (or a statement) to fail on the
// named constraint.
func (e *zvEnv) wantReject(t *testing.T, constraint string, fn func(tx pgx.Tx) error) {
	t.Helper()
	tx, err := e.db.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(e.ctx) }()
	err = fn(tx)
	if err == nil {
		err = tx.Commit(e.ctx)
	}
	if err == nil {
		t.Fatalf("accepted, want a %s violation", constraint)
	}
	if !zvIsConstraint(err, constraint) {
		t.Fatalf("error %v, want constraint %s", err, constraint)
	}
}

func TestZoneViewsConstraints(t *testing.T) {
	ctx, st := zvOpen(t)
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	e := &zvEnv{ctx: ctx, db: st.Pool}

	t.Run("duplicate default names rejected, named view of the same name accepted", func(t *testing.T) {
		name := e.newName()
		def := e.defaultZone(t, name)
		if _, err := e.db.Exec(ctx, zvInsertZone, name); !zvIsConstraint(err, "zones_default_name") {
			t.Fatalf("duplicate default: %v, want zones_default_name", err)
		}
		if err := e.tx(t, func(tx pgx.Tx) { e.view(t, tx, def, "lan", "10.0.0.0/8") }); err != nil {
			t.Fatalf("named view with the default's name: %v", err)
		}
		// The same label twice in one family is refused.
		e.wantReject(t, "zones_view_unique", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `insert into zones (name, kind, soa_mname, soa_rname, view_of, view_name)
				select name, kind, soa_mname, soa_rname, id, 'lan' from zones where id = $1`, def)
			return err
		})
	})

	t.Run("view name and parent must pair up", func(t *testing.T) {
		def := e.defaultZone(t, e.newName())
		e.wantReject(t, "zones_view_pair", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `update zones set view_name = 'x' where id = $1`, def)
			return err
		})
	})

	t.Run("nesting rejected", func(t *testing.T) {
		def := e.defaultZone(t, e.newName())
		// A view of a view, created in a later transaction than its parent view.
		var v string
		if err := e.tx(t, func(tx pgx.Tx) { v = e.view(t, tx, def, "a", "10.1.0.0/16") }); err != nil {
			t.Fatal(err)
		}
		e.wantReject(t, "zone_views_no_nesting", func(tx pgx.Tx) error {
			var id string
			if err := tx.QueryRow(ctx, zvInsertView, v, "b").Scan(&id); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `insert into zone_view_cidrs (family_id, cidr, view_id) values ($1, '10.2.0.0/16', $2)`, v, id)
			return err
		})
		// A default that already has views cannot become a view.
		other := e.defaultZone(t, e.newName())
		e.wantReject(t, "zone_views_no_nesting", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `update zones set view_of = $2, view_name = 'nested' where id = $1`, def, other)
			return err
		})
	})

	t.Run("engine group mismatch rejected", func(t *testing.T) {
		def := e.defaultZone(t, e.newName())
		var gid string
		if err := e.db.QueryRow(ctx, `insert into engine_groups (name) values ($1) returning id`, "zv-"+def[:8]).Scan(&gid); err != nil {
			t.Fatal(err)
		}
		e.wantReject(t, "zone_views_same_engine_group", func(tx pgx.Tx) error {
			v := e.view(t, tx, def, "a", "10.3.0.0/16")
			_, err := tx.Exec(ctx, `update zones set engine_group_id = $2 where id = $1`, v, gid)
			return err
		})
		// Moving the default alone also breaks the family.
		if err := e.tx(t, func(tx pgx.Tx) { e.view(t, tx, def, "b", "10.4.0.0/16") }); err != nil {
			t.Fatal(err)
		}
		e.wantReject(t, "zone_views_same_engine_group", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `update zones set engine_group_id = $2 where id = $1`, def, gid)
			return err
		})
		// Moving the whole family in one transaction is fine.
		if err := e.tx(t, func(tx pgx.Tx) {
			e.must(t, tx, `update zones set engine_group_id = $2 where id = $1 or view_of = $1`, def, gid)
		}); err != nil {
			t.Fatalf("moving the family together: %v", err)
		}
	})

	t.Run("name must match the default", func(t *testing.T) {
		def := e.defaultZone(t, e.newName())
		e.wantReject(t, "zone_views_same_name", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `insert into zones (name, kind, soa_mname, soa_rname, view_of, view_name)
				values ('other.example.', 'primary', 'ns.', 'h.', $1, 'a')`, def)
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `insert into zone_view_cidrs (family_id, cidr, view_id)
				select view_of, '10.5.0.0/16', id from zones where name = 'other.example.'`)
			return err
		})
	})

	t.Run("catalog_zone_id on a named view rejected", func(t *testing.T) {
		def := e.defaultZone(t, e.newName())
		cat := e.defaultZone(t, e.newName())
		var catID string
		if err := e.db.QueryRow(ctx, `insert into catalog_zones (zone_id, role) values ($1, 'producer') returning id`, cat).Scan(&catID); err != nil {
			t.Fatal(err)
		}
		e.wantReject(t, "zone_views_no_catalog", func(tx pgx.Tx) error {
			v := e.view(t, tx, def, "a", "10.6.0.0/16")
			_, err := tx.Exec(ctx, `update zones set catalog_zone_id = $2 where id = $1`, v, catID)
			return err
		})
	})

	t.Run("32nd named view rejected, 31 accepted", func(t *testing.T) {
		def := e.defaultZone(t, e.newName())
		if err := e.tx(t, func(tx pgx.Tx) {
			for i := 0; i < 31; i++ {
				e.view(t, tx, def, fmt.Sprintf("v%d", i), fmt.Sprintf("10.%d.0.0/24", i))
			}
		}); err != nil {
			t.Fatalf("31 named views: %v", err)
		}
		e.wantReject(t, "zone_views_max_views", func(tx pgx.Tx) error {
			e.view(t, tx, def, "v31", "10.99.0.0/24")
			return nil
		})
	})

	t.Run("129th CIDR rejected, 128 accepted", func(t *testing.T) {
		def := e.defaultZone(t, e.newName())
		var v string
		if err := e.tx(t, func(tx pgx.Tx) {
			cidrs := make([]string, 128)
			for i := range cidrs {
				cidrs[i] = fmt.Sprintf("10.%d.%d.0/24", i/250, i%250)
			}
			v = e.view(t, tx, def, "big", cidrs...)
		}); err != nil {
			t.Fatalf("128 CIDRs: %v", err)
		}
		e.wantReject(t, "zone_views_max_cidrs", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `insert into zone_view_cidrs (family_id, cidr, view_id) values ($1, '192.168.0.0/24', $2)`, def, v)
			return err
		})
	})

	t.Run("equal prefix rejected within a family, allowed across families", func(t *testing.T) {
		a := e.defaultZone(t, e.newName())
		b := e.defaultZone(t, e.newName())
		if err := e.tx(t, func(tx pgx.Tx) {
			e.view(t, tx, a, "one", "172.16.0.0/12", "2001:db8::/32")
			// Overlapping but unequal prefixes are permitted.
			e.view(t, tx, a, "two", "172.16.1.0/24")
		}); err != nil {
			t.Fatal(err)
		}
		e.wantReject(t, "zone_view_cidrs_pkey", func(tx pgx.Tx) error {
			v := e.view(t, tx, a, "three", "10.7.0.0/16")
			_, err := tx.Exec(ctx, `insert into zone_view_cidrs (family_id, cidr, view_id) values ($1, '172.16.0.0/12', $2)`, a, v)
			return err
		})
		if err := e.tx(t, func(tx pgx.Tx) { e.view(t, tx, b, "one", "172.16.0.0/12", "2001:db8::/32") }); err != nil {
			t.Fatalf("same prefix in another family: %v", err)
		}
	})

	t.Run("concurrent equal prefixes: exactly one wins", func(t *testing.T) {
		a := e.defaultZone(t, e.newName())
		errs := make(chan error, 2)
		start := make(chan struct{})
		for _, label := range []string{"p", "q"} {
			go func() {
				tx, err := e.db.Begin(ctx)
				if err != nil {
					errs <- err
					return
				}
				defer func() { _ = tx.Rollback(ctx) }()
				var id string
				if err := tx.QueryRow(ctx, zvInsertView, a, label).Scan(&id); err != nil {
					errs <- err
					return
				}
				<-start
				if _, err := tx.Exec(ctx, `insert into zone_view_cidrs (family_id, cidr, view_id) values ($1, '10.50.0.0/16', $2)`, a, id); err != nil {
					errs <- err
					return
				}
				errs <- tx.Commit(ctx)
			}()
		}
		time.Sleep(200 * time.Millisecond)
		close(start)
		var ok, bad int
		for i := 0; i < 2; i++ {
			if err := <-errs; err == nil {
				ok++
			} else if zvIsCode(err, "23505") {
				bad++
			} else {
				t.Fatalf("unexpected error: %v", err)
			}
		}
		if ok != 1 || bad != 1 {
			t.Fatalf("ok=%d rejected=%d, want 1 and 1", ok, bad)
		}
	})

	t.Run("mapped IPv6 CIDR rejected", func(t *testing.T) {
		def := e.defaultZone(t, e.newName())
		for _, c := range []string{"::ffff:0:0/96", "::ffff:10.0.0.0/104", "::ffff:10.1.2.3/128"} {
			e.wantReject(t, "zone_view_cidrs_cidr_check", func(tx pgx.Tx) error {
				e.view(t, tx, def, "m", "10.8.0.0/16")
				_, err := tx.Exec(ctx, `insert into zone_view_cidrs (family_id, cidr, view_id)
					select view_of, $2, id from zones where view_of = $1`, def, c)
				return err
			})
		}
		// Plain IPv6 and a wider-than-/96 prefix such as ::/0 stay valid.
		if err := e.tx(t, func(tx pgx.Tx) { e.view(t, tx, def, "v6", "fd00::/8", "::/0") }); err != nil {
			t.Fatalf("plain IPv6: %v", err)
		}
	})

	t.Run("reserved and malformed labels rejected", func(t *testing.T) {
		def := e.defaultZone(t, e.newName())
		for _, label := range []string{"default", "", "Upper", "has_underscore", "sp ace", strings.Repeat("a", 64)} {
			e.wantReject(t, "zones_view_label", func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `insert into zones (name, kind, soa_mname, soa_rname, view_of, view_name)
					select name, kind, soa_mname, soa_rname, id, $2 from zones where id = $1`, def, label)
				return err
			})
		}
		if err := e.tx(t, func(tx pgx.Tx) { e.view(t, tx, def, strings.Repeat("a", 63), "10.9.0.0/16") }); err != nil {
			t.Fatalf("63-character label: %v", err)
		}
	})

	t.Run("named view without a CIDR rejected at commit", func(t *testing.T) {
		def := e.defaultZone(t, e.newName())
		e.wantReject(t, "zone_views_need_cidr", func(tx pgx.Tx) error {
			e.view(t, tx, def, "empty")
			return nil
		})
		// Removing the last CIDR of an existing view is refused as well.
		var v string
		if err := e.tx(t, func(tx pgx.Tx) { v = e.view(t, tx, def, "one", "10.10.0.0/16") }); err != nil {
			t.Fatal(err)
		}
		e.wantReject(t, "zone_views_need_cidr", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `delete from zone_view_cidrs where view_id = $1`, v)
			return err
		})
	})

	t.Run("a default with views cannot be deleted; deleting a view removes its CIDRs", func(t *testing.T) {
		def := e.defaultZone(t, e.newName())
		var v string
		if err := e.tx(t, func(tx pgx.Tx) { v = e.view(t, tx, def, "one", "10.11.0.0/16") }); err != nil {
			t.Fatal(err)
		}
		if _, err := e.db.Exec(ctx, `delete from zones where id = $1`, def); !zvIsCode(err, "23503") {
			t.Fatalf("deleting a default with views: %v, want foreign key violation", err)
		}
		if _, err := e.db.Exec(ctx, `delete from zones where id = $1`, v); err != nil {
			t.Fatalf("deleting a view: %v", err)
		}
		var n int
		if err := e.db.QueryRow(ctx, `select count(*) from zone_view_cidrs where family_id = $1`, def).Scan(&n); err != nil || n != 0 {
			t.Fatalf("cidrs left after view delete: %d %v", n, err)
		}
	})

	t.Run("default cannot be staged", func(t *testing.T) {
		if _, err := e.db.Exec(ctx, `insert into zones (name, kind, soa_mname, soa_rname, state) values ('s.example.', 'primary', 'ns.', 'h.', 'staged')`); !zvIsConstraint(err, "zones_default_active") {
			t.Fatalf("staged default: %v", err)
		}
	})
}

// Down refuses while named views exist and otherwise restores the old schema.
func TestZoneViewsDownRefusesWithViews(t *testing.T) {
	ctx, st := zvOpen(t)
	p := zvProvider(t, st)
	if _, err := p.UpTo(ctx, 1400); err != nil {
		t.Fatal(err)
	}
	e := &zvEnv{ctx: ctx, db: st.Pool}
	def := e.defaultZone(t, "down.example.")
	var v string
	if err := e.tx(t, func(tx pgx.Tx) { v = e.view(t, tx, def, "lan", "10.0.0.0/8") }); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Down(ctx); err == nil || !strings.Contains(err.Error(), "named zone views exist") {
		t.Fatalf("Down with views: %v, want a refusal", err)
	}
	var cols int
	if err := st.Pool.QueryRow(ctx, `select count(*) from information_schema.columns where table_name = 'zones' and column_name = 'view_of'`).Scan(&cols); err != nil || cols != 1 {
		t.Fatalf("failed Down must leave the schema in place: cols=%d err=%v", cols, err)
	}
	if _, err := st.Pool.Exec(ctx, `delete from zones where id = $1`, v); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Down(ctx); err != nil {
		t.Fatalf("Down without views: %v", err)
	}
	// Old schema: global name uniqueness is back and the new objects are gone.
	if _, err := st.Pool.Exec(ctx, zvInsertZone, "down.example."); !zvIsConstraint(err, "zones_name_key") {
		t.Fatalf("duplicate after Down: %v, want zones_name_key", err)
	}
	var left int
	if err := st.Pool.QueryRow(ctx, `select (select count(*) from information_schema.columns where table_name = 'zones' and column_name in ('view_of','view_name','state','config_revision'))
		+ (select count(*) from pg_class where relname = 'zone_view_cidrs')
		+ (select count(*) from pg_proc where proname like 'zone_views_%')`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("objects left after Down: %d %v", left, err)
	}
	if _, err := p.UpTo(ctx, 1400); err != nil {
		t.Fatalf("Up again after Down: %v", err)
	}
}
