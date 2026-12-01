package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/piwi3910/nexora/e2e/harness"
	"github.com/piwi3910/nexora/mgmt/internal/store"
	"github.com/piwi3910/nexora/mgmt/migrations"
)

// An install keeps its behaviour across the three-state category migration: enabled becomes
// everyone; disabled becomes groups when a policy group selects the category, else off.
func TestFilterCategoryModeMigrationKeepsBehaviour(t *testing.T) {
	pg := harness.New(t).StartPostgres()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	st, err := store.Open(ctx, pg.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	db := stdlib.OpenDBFromPool(st.Pool)
	defer func() { _ = db.Close() }()
	provider, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.UpTo(ctx, 1306); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`insert into filter_categories(key, enabled) values ('on-cat', true), ('selected-cat', false), ('plain-cat', false), ('on-selected-cat', true)`,
		`insert into policy_groups(name, category_keys) values ('kids', array['selected-cat', 'on-selected-cat'])`,
	} {
		if _, err := st.Pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"on-cat": "everyone", "selected-cat": "groups", "plain-cat": "off", "on-selected-cat": "everyone"}
	got := map[string]string{}
	rows, err := st.Pool.Query(ctx, `select key, mode from filter_categories where key = any($1)`, []string{"on-cat", "selected-cat", "plain-cat", "on-selected-cat"})
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var k, m string
		if err := rows.Scan(&k, &m); err != nil {
			t.Fatal(err)
		}
		got[k] = m
	}
	for k, m := range want {
		if got[k] != m {
			t.Errorf("category %s: mode %q, want %q (all: %v)", k, got[k], m, got)
		}
	}
}
