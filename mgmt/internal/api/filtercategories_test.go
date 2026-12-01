package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"google.golang.org/protobuf/proto"

	controlv1 "github.com/piwi3910/nexora/gen/go/nexora/control/v1"
	"github.com/piwi3910/nexora/mgmt/internal/api"
	"github.com/piwi3910/nexora/mgmt/internal/catalog"
	"github.com/piwi3910/nexora/mgmt/internal/snapshot"
	"github.com/piwi3910/nexora/mgmt/internal/store"
	"github.com/piwi3910/nexora/mgmt/internal/store/storetest"
)

type categoryOut struct {
	Key      string `json:"key"`
	Mode     string `json:"mode"`
	Enabled  bool   `json:"enabled"`
	Revision int64  `json:"revision"`
	Sources  []struct {
		Key           string `json:"key"`
		URL           string `json:"url"`
		License       string `json:"license"`
		Attribution   string `json:"attribution"`
		CommercialUse bool   `json:"commercial_use"`
		Notice        string `json:"notice"`
		Enabled       bool   `json:"enabled"`
		ListID        string `json:"list_id"`
	} `json:"sources"`
}

func categoryClients(t *testing.T) (*client, *client, *apiEnv) {
	t.Helper()
	cat, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	op, viewer, e := roleClientsWith(t, func(d *api.Deps) { d.Catalog = cat })
	if _, err := catalog.Sync(context.Background(), e.st, snapshot.BuildConfig{}, cat, catalog.Raw()); err != nil {
		t.Fatal(err)
	}
	return op, viewer, e
}

func findCategory(t *testing.T, c *client, key string) categoryOut {
	t.Helper()
	var all []categoryOut
	if code := c.do(http.MethodGet, "/filter-categories", nil, &all); code != http.StatusOK {
		t.Fatalf("list categories -> %d", code)
	}
	for _, x := range all {
		if x.Key == key {
			return x
		}
	}
	t.Fatalf("category %s missing", key)
	return categoryOut{}
}

func TestFilterCategoriesAPI(t *testing.T) {
	op, viewer, e := categoryClients(t)
	gambling := findCategory(t, viewer, "gambling")
	if gambling.Enabled || len(gambling.Sources) != 4 || gambling.Sources[0].License == "" || gambling.Sources[0].ListID == "" {
		t.Fatalf("viewer sees the catalog: %+v", gambling)
	}
	if code := viewer.do(http.MethodPut, "/filter-categories/gambling", map[string]any{"enabled": true, "revision": gambling.Revision}, nil); code != http.StatusForbidden {
		t.Fatalf("viewer update -> %d", code)
	}
	var updated categoryOut
	if code := op.do(http.MethodPut, "/filter-categories/gambling", map[string]any{"enabled": true, "revision": gambling.Revision,
		"sources": []map[string]any{{"key": "blp-gambling", "enabled": false}}}, &updated); code != http.StatusOK || !updated.Enabled || updated.Revision != gambling.Revision+1 {
		t.Fatalf("enable gambling -> %d %+v", code, updated)
	}
	for _, s := range updated.Sources {
		if (s.Key == "blp-gambling") == s.Enabled {
			t.Fatalf("source toggles: %+v", updated.Sources)
		}
	}
	if code := op.do(http.MethodPut, "/filter-categories/gambling", map[string]any{"enabled": false, "revision": gambling.Revision}, nil); code != http.StatusConflict {
		t.Fatalf("stale revision -> %d", code)
	}

	ads := findCategory(t, op, "ads-tracking")
	var e422 apiErr
	if code := op.do(http.MethodPut, "/filter-categories/ads-tracking", map[string]any{"enabled": true, "revision": ads.Revision}, &e422); code != http.StatusUnprocessableEntity || e422.Code != "license_acknowledgement_required" {
		t.Fatalf("OISD without acknowledgement -> %d %+v", code, e422)
	}
	if findCategory(t, op, "ads-tracking").Enabled {
		t.Fatal("a rejected update enabled the category")
	}
	if code := op.do(http.MethodPut, "/filter-categories/ads-tracking", map[string]any{"enabled": true, "revision": ads.Revision, "acknowledge_license": true}, nil); code != http.StatusOK {
		t.Fatalf("OISD with acknowledgement -> %d", code)
	}
	var diff []byte
	if err := e.st.Pool.QueryRow(context.Background(), `select diff from audit_log where action = 'updateFilterCategory' and target_id = 'ads-tracking' order by id desc limit 1`).Scan(&diff); err != nil {
		t.Fatal(err)
	}
	var d struct {
		After struct {
			Acknowledged []string `json:"acknowledged_licenses"`
		} `json:"after"`
	}
	if json.Unmarshal(diff, &d) != nil || len(d.After.Acknowledged) != 1 || d.After.Acknowledged[0] != "oisd-big" {
		t.Fatalf("audit diff %s", diff)
	}

	// The catalog is read-only.
	ads = findCategory(t, op, "ads-tracking")
	if code := op.do(http.MethodPut, "/filter-categories/ads-tracking", map[string]any{"enabled": true, "revision": ads.Revision,
		"sources": []map[string]any{{"key": "my-own-source", "enabled": true}}}, &e422); code != http.StatusUnprocessableEntity || e422.Code != "unknown_source" {
		t.Fatalf("custom source -> %d %+v", code, e422)
	}
	for _, m := range []string{http.MethodPost, http.MethodDelete} {
		if code := op.do(m, "/filter-categories", map[string]any{"key": "mine"}, nil); code != http.StatusMethodNotAllowed && code != http.StatusNotFound {
			t.Fatalf("%s /filter-categories -> %d", m, code)
		}
	}
	if code := op.do(http.MethodPost, "/filter-categories/gambling/sources", map[string]any{"key": "mine", "url": "https://x.test/l.txt"}, nil); code != http.StatusNotFound && code != http.StatusMethodNotAllowed {
		t.Fatalf("POST sources -> %d", code)
	}
	managed := gambling.Sources[0].ListID
	if code := op.do(http.MethodPut, "/filter-lists/"+managed, map[string]any{"name": "x", "kind": "block", "url": "https://evil.test/l.txt", "refresh_interval_seconds": 3600, "enabled": true, "revision": 1}, &e422); code != http.StatusUnprocessableEntity || e422.Code != "catalog_managed" {
		t.Fatalf("edit a catalog list -> %d %+v", code, e422)
	}
	if code := op.do(http.MethodDelete, "/filter-lists/"+managed+"?revision=1", nil, &e422); code != http.StatusUnprocessableEntity || e422.Code != "catalog_managed" {
		t.Fatalf("delete a catalog list -> %d %+v", code, e422)
	}
	if code := op.do(http.MethodPost, "/filter-lists", map[string]any{"name": "catalog:gambling:mine", "kind": "block", "url": "https://x.test/l.txt", "refresh_interval_seconds": 3600, "enabled": true}, nil); code != http.StatusBadRequest {
		t.Fatalf("reserved list name -> %d", code)
	}
	if src := findCategory(t, op, "gambling").Sources; len(src) != 4 || src[0].URL != gambling.Sources[0].URL {
		t.Fatalf("sources changed: %+v", src)
	}

	// Policy groups: category keys and no catalog lists by id. The license guard is in
	// TestFilterCategoryModesAndLicense; a category that is off needs none when a group selects it.
	if code := op.do(http.MethodPost, "/policy-groups", map[string]any{"name": "kids", "cidrs": []string{"10.50.0.0/16"}, "category_keys": []string{"adult"}}, &e422); code != http.StatusCreated {
		t.Fatalf("group selecting a category that is off -> %d %+v", code, e422)
	}
	if code := op.do(http.MethodPost, "/policy-groups", map[string]any{"name": "k2", "cidrs": []string{"10.51.0.0/16"}, "category_keys": []string{"no-such"}}, &e422); code != http.StatusUnprocessableEntity || e422.Code != "unknown_category" {
		t.Fatalf("unknown category -> %d %+v", code, e422)
	}
	if code := op.do(http.MethodPost, "/policy-groups", map[string]any{"name": "k3", "cidrs": []string{"10.52.0.0/16"}, "filter_list_ids": []string{managed}}, &e422); code != http.StatusUnprocessableEntity {
		t.Fatalf("catalog list by id -> %d", code)
	}
}

func TestEngineGroupFilterIndexMaxBytes(t *testing.T) {
	op, _, _ := categoryClients(t)
	var g struct {
		ID       string `json:"id"`
		Revision int64  `json:"revision"`
		Max      int64  `json:"filter_index_max_bytes"`
	}
	if code := op.do(http.MethodPost, "/engine-groups", map[string]any{"name": "edge", "filter_index_max_bytes": 1 << 20}, nil); code != http.StatusBadRequest {
		t.Fatalf("1 MiB cap -> %d", code)
	}
	if code := op.do(http.MethodPost, "/engine-groups", map[string]any{"name": "edge", "filter_index_max_bytes": 64 << 20}, &g); code != http.StatusCreated || g.Max != 64<<20 {
		t.Fatalf("64 MiB cap -> %d %+v", code, g)
	}
}

func TestEngineStatsFilterIndex(t *testing.T) {
	_, viewer, e := categoryClients(t)
	id := storetest.InsertEngine(t, e.st, "fi-1", store.DefaultEngineGroupID)
	var out struct {
		FilterIndex *struct {
			At       string  `json:"at"`
			Entries  int64   `json:"entries"`
			MaxBytes int64   `json:"max_bytes"`
			Blocked  float64 `json:"decision_ns_blocked"`
			CPU      string  `json:"cpu"`
		} `json:"filter_index"`
	}
	if code := viewer.do(http.MethodGet, "/engines/"+id.String()+"/stats", nil, &out); code != http.StatusOK || out.FilterIndex != nil {
		t.Fatalf("no samples -> %d %+v", code, out.FilterIndex)
	}
	raw, _ := proto.Marshal(&controlv1.Stats{FilterIndex: &controlv1.FilterIndexStats{Entries: 5, MaxBytes: 64 << 20, DecisionNsBlocked: 250, Cpu: "cortex-a76"}})
	if _, err := e.st.Pool.Exec(context.Background(), "insert into engine_stats (engine_id, at, stats) values ($1, now(), $2)", id, raw); err != nil {
		t.Fatal(err)
	}
	if code := viewer.do(http.MethodGet, "/engines/"+id.String()+"/stats", nil, &out); code != http.StatusOK || out.FilterIndex == nil ||
		out.FilterIndex.Entries != 5 || out.FilterIndex.MaxBytes != 64<<20 || out.FilterIndex.Blocked != 250 || out.FilterIndex.CPU != "cortex-a76" || out.FilterIndex.At == "" {
		t.Fatalf("newest sample -> %d %+v", code, out.FilterIndex)
	}
}

// A category has three modes; a source needs the licence acknowledgement when it comes into effect,
// from the category side (switching a category on) or from the group side (a group selecting it).
func TestFilterCategoryModesAndLicense(t *testing.T) {
	op, _, _ := categoryClients(t)
	var e apiErr
	put := func(key string, body map[string]any, out any) int {
		t.Helper()
		body["revision"] = findCategory(t, op, key).Revision
		return op.do(http.MethodPut, "/filter-categories/"+key, body, out)
	}
	mustPut := func(key string, body map[string]any, want string) {
		t.Helper()
		var got categoryOut
		if code := put(key, body, &got); code != http.StatusOK || got.Mode != want || got.Enabled != (want == "everyone") {
			t.Fatalf("PUT %s %v -> %d mode=%q enabled=%v, want mode %s", key, body, code, got.Mode, got.Enabled, want)
		}
	}
	needsAck := func(code int, e apiErr) bool {
		return code == http.StatusUnprocessableEntity && e.Code == "license_acknowledgement_required"
	}
	group := func(name, cidr, category string, ack bool) (int, apiErr) {
		var e apiErr
		code := op.do(http.MethodPost, "/policy-groups", map[string]any{"name": name, "cidrs": []string{cidr}, "category_keys": []string{category}, "acknowledge_license": ack}, &e)
		return code, e
	}

	if c := findCategory(t, op, "adult"); c.Mode != "off" || c.Enabled {
		t.Fatalf("a new install starts off: %+v", c)
	}
	// Groups only with no group selecting it: nothing comes into effect, no acknowledgement.
	mustPut("adult", map[string]any{"mode": "groups"}, "groups")
	// Group side: the first group to select it brings the OISD-backed sources into effect.
	if code, e := group("g1", "10.60.0.0/16", "adult", false); !needsAck(code, e) {
		t.Fatalf("first group selecting a groups-only category without acknowledgement -> %d %+v", code, e)
	}
	if code, e := group("g1", "10.60.0.0/16", "adult", true); code != http.StatusCreated {
		t.Fatalf("first group with acknowledgement -> %d %+v", code, e)
	}
	// Already in effect through g1: a second group and the move to everyone need none.
	if code, e := group("g2", "10.61.0.0/16", "adult", false); code != http.StatusCreated {
		t.Fatalf("second group (already in effect) -> %d %+v", code, e)
	}
	mustPut("adult", map[string]any{"mode": "everyone"}, "everyone")
	mustPut("adult", map[string]any{"mode": "groups"}, "groups")
	mustPut("adult", map[string]any{"mode": "off"}, "off")
	// Category side: groups select it, so switching it on brings the sources into effect.
	if code := put("adult", map[string]any{"mode": "groups"}, &e); !needsAck(code, e) {
		t.Fatalf("off -> groups with selecting groups, no acknowledgement -> %d %+v", code, e)
	}
	if code := put("adult", map[string]any{"mode": "everyone"}, &e); !needsAck(code, e) {
		t.Fatalf("off -> everyone, no acknowledgement -> %d %+v", code, e)
	}
	mustPut("adult", map[string]any{"mode": "groups", "acknowledge_license": true}, "groups")

	// Compatibility flag: enabled maps to everyone or off, and mode wins when both are sent.
	mustPut("adult", map[string]any{"enabled": false}, "off")
	mustPut("adult", map[string]any{"enabled": true, "acknowledge_license": true}, "everyone")
	mustPut("adult", map[string]any{"enabled": false, "mode": "groups"}, "groups")
	if code := put("adult", map[string]any{"acknowledge_license": true}, &e); code != http.StatusBadRequest {
		t.Fatalf("neither mode nor enabled -> %d", code)
	}
	if code := put("adult", map[string]any{"mode": "sometimes"}, &e); code != http.StatusBadRequest {
		t.Fatalf("unknown mode -> %d", code)
	}

	// A group selecting a category that is off needs no acknowledgement; switching it on does.
	if code, e := group("g3", "10.62.0.0/16", "ads-tracking", false); code != http.StatusCreated {
		t.Fatalf("group selecting an off category -> %d %+v", code, e)
	}
	if code := put("ads-tracking", map[string]any{"mode": "groups"}, &e); !needsAck(code, e) {
		t.Fatalf("off -> groups for the selected OISD category without acknowledgement -> %d %+v", code, e)
	}
}
