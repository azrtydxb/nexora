package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	controlv1 "github.com/piwi3910/nexora/gen/go/nexora/control/v1"
)

type dnsConfigState struct {
	Digest  string         `json:"digest"`
	Version int64          `json:"version"`
	Config  map[string]any `json:"config"`
}

type dnsConfigResult struct {
	Digest  string `json:"digest"`
	Version int64  `json:"version"`
	Applied bool   `json:"applied"`
	Changes []struct {
		Section string `json:"section"`
		Action  string `json:"action"`
		Name    string `json:"name"`
	} `json:"changes"`
}

func (r dnsConfigResult) has(section, action, name string) bool {
	for _, c := range r.Changes {
		if c.Section == section && c.Action == action && c.Name == name {
			return true
		}
	}
	return false
}

func getDNSConfig(t *testing.T, c *client) dnsConfigState {
	t.Helper()
	var st dnsConfigState
	if code := c.do(http.MethodGet, "/dns-config", nil, &st); code != http.StatusOK || len(st.Digest) != 64 {
		t.Fatalf("get dns config -> %d %+v", code, st)
	}
	return st
}

func applyDNSConfig(t *testing.T, c *client, body map[string]any) dnsConfigResult {
	t.Helper()
	var raw json.RawMessage
	if code := c.do(http.MethodPut, "/dns-config", body, &raw); code != http.StatusOK {
		t.Fatalf("apply dns config -> %d %s", code, raw)
	}
	var r dnsConfigResult
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

// count returns the config versions and apply audit entries of e.
func dnsConfigCounts(t *testing.T, e *apiEnv) (versions, audits int) {
	t.Helper()
	if err := e.st.Pool.QueryRow(context.Background(), `select (select count(*) from config_versions),
		(select count(*) from audit_log where action = 'applyDnsConfig')`).Scan(&versions, &audits); err != nil {
		t.Fatal(err)
	}
	return versions, audits
}

const houseDNSConfig = `{
  "allowlist": ["good.example"],
  "upstreams": [
    {"name": "main", "protocol": "udp", "address": "9.9.9.9:53", "position": 0, "enabled": true, "timeout_ms": 1500, "engine_group": "default"},
    {"name": "backup", "protocol": "udp", "address": "1.1.1.1:53", "position": 1, "enabled": false, "timeout_ms": 1500}
  ],
  "forward_zones": [{"domain": "corp.example", "addresses": ["10.0.0.53:53"], "validate": false}],
  "filter_lists": [
    {"name": "house", "kind": "block", "url": "https://lists.example/house.txt", "enabled": true, "refresh_interval_seconds": 86400},
    {"name": "extra", "kind": "block", "url": "https://lists.example/extra.txt", "enabled": true, "refresh_interval_seconds": 86400}
  ],
  "filter_categories": [{"key": "gambling", "mode": "everyone", "sources": [{"key": "blp-gambling", "enabled": false}]}],
  "policy_groups": [
    {"name": "kids", "cidrs": ["192.168.50.0/24"], "filter_lists": ["house", "extra"],
     "safe_search": {"google": true, "bing": true, "duckduckgo": true, "youtube": "strict"}},
    {"name": "guests", "cidrs": ["192.168.60.0/24"]}
  ],
  "rewrites": [
    {"name": "nas.home.example", "type": "A", "value": "192.168.1.50", "ttl": 300},
    {"name": "tv.home.example", "type": "A", "value": "192.168.1.60", "policy_group": "kids"}
  ]
}`

func houseConfig(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(houseDNSConfig), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestDNSConfigApply(t *testing.T) {
	op, viewer, e := categoryClients(t)
	empty := getDNSConfig(t, viewer)
	if code := viewer.do(http.MethodPut, "/dns-config", map[string]any{"config": houseConfig(t)}, nil); code != http.StatusForbidden {
		t.Fatalf("viewer apply -> %d", code)
	}
	versions, _ := dnsConfigCounts(t, e)

	// A dry run reports the changes and stores nothing.
	dry := applyDNSConfig(t, op, map[string]any{"config": houseConfig(t), "dry_run": true})
	if dry.Applied || !dry.has("upstreams", "created", "main") || getDNSConfig(t, op).Digest != empty.Digest {
		t.Fatalf("dry run: %+v", dry)
	}
	if v, a := dnsConfigCounts(t, e); v != versions || a != 0 {
		t.Fatalf("dry run published: %d versions, %d audits", v, a)
	}

	// Everything is applied as one version with one audit entry.
	first := applyDNSConfig(t, op, map[string]any{"config": houseConfig(t), "if_digest": empty.Digest})
	for _, c := range [][3]string{
		{"allowlist", "updated", ""}, {"upstreams", "created", "backup"}, {"forward_zones", "created", "corp.example."},
		{"filter_lists", "created", "house"}, {"filter_categories", "updated", "gambling"}, {"policy_groups", "created", "kids"},
		{"rewrites", "created", "nas.home.example A 192.168.1.50"}, {"rewrites", "created", "kids: tv.home.example A 192.168.1.60"},
	} {
		if !first.has(c[0], c[1], c[2]) {
			t.Errorf("missing change %v in %+v", c, first.Changes)
		}
	}
	if !first.Applied || first.Digest != dry.Digest || len(first.Changes) != len(dry.Changes) {
		t.Fatalf("apply differs from its dry run: %+v / %+v", first, dry)
	}
	if v, a := dnsConfigCounts(t, e); v != versions+1 || a != 1 {
		t.Fatalf("one apply made %d versions and %d audits", v-versions, a)
	}
	stored := getDNSConfig(t, op)
	if stored.Digest != first.Digest || stored.Version != first.Version {
		t.Fatalf("stored %+v, applied %+v", stored, first)
	}

	// The document it returns, and the one that was sent, change nothing when sent again.
	for name, doc := range map[string]map[string]any{"returned": stored.Config, "sent": houseConfig(t)} {
		if r := applyDNSConfig(t, op, map[string]any{"config": doc}); r.Applied || len(r.Changes) != 0 || r.Digest != stored.Digest || r.Version != stored.Version {
			t.Fatalf("applying the %s document again: %+v", name, r)
		}
	}
	if v, a := dnsConfigCounts(t, e); v != versions+1 || a != 1 {
		t.Fatalf("a no-op published: %d versions, %d audits", v-versions, a)
	}

	// A change made elsewhere is noticed and not overwritten.
	var allow struct {
		Revision int64 `json:"revision"`
	}
	if code := op.do(http.MethodGet, "/allowlist", nil, &allow); code != http.StatusOK {
		t.Fatalf("allowlist -> %d", code)
	}
	if code := op.do(http.MethodPut, "/allowlist", map[string]any{"domains": []string{"other.example"}, "revision": allow.Revision}, nil); code != http.StatusOK {
		t.Fatalf("allowlist update -> %d", code)
	}
	var conflict apiErr
	if code := op.do(http.MethodPut, "/dns-config", map[string]any{"config": houseConfig(t), "if_digest": stored.Digest}, &conflict); code != http.StatusConflict || conflict.Code != "config_changed" {
		t.Fatalf("stale digest -> %d %+v", code, conflict)
	}
	if r := applyDNSConfig(t, op, map[string]any{"config": houseConfig(t)}); r.Digest != stored.Digest || len(r.Changes) != 1 {
		t.Fatalf("restoring the document: %+v", r)
	}
}

// A category without sources uses those the catalog enables, whatever was chosen before.
func TestDNSConfigCategorySources(t *testing.T) {
	op, _, _ := categoryClients(t)
	apply := func(sources any) map[string]any {
		t.Helper()
		category := map[string]any{"key": "gambling", "mode": "everyone"}
		if sources != nil {
			category["sources"] = sources
		}
		applyDNSConfig(t, op, map[string]any{"config": map[string]any{"filter_categories": []any{category}}})
		for _, c := range getDNSConfig(t, op).Config["filter_categories"].([]any) {
			if c := c.(map[string]any); c["key"] == "gambling" {
				return c
			}
		}
		t.Fatal("no gambling category")
		return nil
	}
	usual := apply(nil)
	if s, ok := usual["sources"]; ok {
		t.Fatalf("the usual sources are spelled out: %v", s)
	}
	on := []string{}
	for _, s := range apply([]any{map[string]any{"key": "blp-gambling", "enabled": true}})["sources"].([]any) {
		if s := s.(map[string]any); s["enabled"] == true {
			on = append(on, s["key"].(string))
		}
	}
	if len(on) != 1 || on[0] != "blp-gambling" {
		t.Fatalf("one source was chosen, %v are on", on)
	}
	if s, ok := apply(nil)["sources"]; ok {
		t.Fatalf("the usual sources did not come back: %v", s)
	}
	var e apiErr
	if code := op.do(http.MethodPut, "/dns-config", map[string]any{"config": map[string]any{"filter_categories": []any{
		map[string]any{"key": "gambling", "mode": "everyone", "sources": []any{map[string]any{"key": "nope", "enabled": true}}}}}}, &e); code != http.StatusUnprocessableEntity || e.Code != "unknown_source" {
		t.Fatalf("unknown source -> %d %+v", code, e)
	}
}

func TestDNSConfigReplacesSections(t *testing.T) {
	op, _, _ := categoryClients(t)
	applyDNSConfig(t, op, map[string]any{"config": houseConfig(t)})

	// A network moves between groups, in both directions at once.
	groups := []map[string]any{
		{"name": "kids", "cidrs": []string{"192.168.60.0/24"}, "filter_lists": []string{"house"}},
		{"name": "guests", "cidrs": []string{"192.168.50.0/24"}},
	}
	r := applyDNSConfig(t, op, map[string]any{"config": map[string]any{"policy_groups": groups}})
	if len(r.Changes) != 2 || !r.has("policy_groups", "updated", "kids") || !r.has("policy_groups", "updated", "guests") {
		t.Fatalf("swapping networks: %+v", r)
	}

	// Sections left out stay; items left out of a sent section go, and take what depends on them along.
	r = applyDNSConfig(t, op, map[string]any{"config": map[string]any{
		"policy_groups": groups[1:], "filter_lists": []any{}, "filter_categories": []any{}}})
	for _, c := range [][3]string{
		{"policy_groups", "deleted", "kids"}, {"rewrites", "deleted", "kids: tv.home.example A 192.168.1.60"},
		{"filter_lists", "deleted", "house"}, {"filter_categories", "updated", "gambling"},
	} {
		if !r.has(c[0], c[1], c[2]) {
			t.Errorf("missing change %v in %+v", c, r.Changes)
		}
	}
	if up := getDNSConfig(t, op).Config["upstreams"].([]any); len(up) != 2 {
		t.Fatalf("upstreams were not sent and changed: %v", up)
	}
	if g := findCategory(t, op, "gambling"); g.Enabled {
		t.Fatal("a category left out of the list stayed on")
	}
}

func TestDNSConfigIsAllOrNothing(t *testing.T) {
	op, _, e := categoryClients(t)
	before := getDNSConfig(t, op)
	versions, _ := dnsConfigCounts(t, e)
	for name, c := range map[string]struct {
		change func(map[string]any)
		status int
		says   string
	}{
		"invalid rewrite": {func(d map[string]any) {
			d["rewrites"] = []any{map[string]any{"name": "x.example", "type": "A", "value": "fd00::1"}}
		}, 422, "rewrites x.example A fd00::1: value fd00::1 is not an IPv4 address"},
		"unknown list": {func(d map[string]any) {
			d["policy_groups"] = []any{map[string]any{"name": "kids", "cidrs": []string{"10.0.0.0/8"}, "filter_lists": []string{"nope"}}}
		}, 422, `policy_groups kids: filter list "nope" does not exist`},
		"unknown engine group": {func(d map[string]any) {
			d["forward_zones"] = []any{map[string]any{"domain": "a.example", "addresses": []string{"10.0.0.1:53"}, "validate": false, "engine_group": "nope"}}
		}, 422, `engine group "nope" does not exist`},
		"network in two groups": {func(d map[string]any) {
			d["policy_groups"] = []any{map[string]any{"name": "kids", "cidrs": []string{"10.0.0.0/8"}}, map[string]any{"name": "tv", "cidrs": []string{"10.0.0.0/8"}}}
		}, 409, "policy_groups tv"},
		"duplicate name": {func(d map[string]any) {
			u := d["upstreams"].([]any)
			d["upstreams"] = append(slices.Clone(u), u[0])
		}, 400, `upstreams: "main" is listed twice`},
		"unknown category": {func(d map[string]any) {
			d["filter_categories"] = []any{map[string]any{"key": "nope", "mode": "everyone"}}
		}, 422, "unknown category nope"},
		"unacknowledged license": {func(d map[string]any) {
			d["filter_categories"] = []any{map[string]any{"key": "ads-tracking", "mode": "everyone"}}
		}, 422, "filter_categories ads-tracking"},
		"misspelt section": {func(d map[string]any) { d["upstream"] = []any{} }, 400, "upstream"},
	} {
		t.Run(name, func(t *testing.T) {
			doc := houseConfig(t)
			c.change(doc)
			var e apiErr
			if code := op.do(http.MethodPut, "/dns-config", map[string]any{"config": doc}, &e); code != c.status || !strings.Contains(e.Message, c.says) {
				t.Fatalf("got %d %+v, want %d %q", code, e, c.status, c.says)
			}
			if after := getDNSConfig(t, op); after.Digest != before.Digest {
				t.Fatal("a refused document changed settings")
			}
		})
	}
	if v, a := dnsConfigCounts(t, e); v != versions || a != 0 {
		t.Fatalf("refused documents published %d versions, %d audits", v-versions, a)
	}
	ads := map[string]any{"filter_categories": []any{map[string]any{"key": "ads-tracking", "mode": "everyone"}}}
	if r := applyDNSConfig(t, op, map[string]any{"config": ads, "acknowledge_license": true}); !r.has("filter_categories", "updated", "ads-tracking") {
		t.Fatalf("acknowledged license: %+v", r)
	}
}

// A new, empty database becomes the same as the old one from the document alone.
func TestDNSConfigRebuildsAnEmptyDatabase(t *testing.T) {
	op, _, _ := categoryClients(t)
	doc := houseConfig(t)
	start := getDNSConfig(t, op).Config
	for section, change := range map[string]map[string]any{
		"resolver": {"block_ttl": 77, "rebind_protection": true, "rebind_allow_domains": []any{"plex.direct."}}, "safe_search": {"bing": true},
	} {
		s := start[section].(map[string]any)
		for k, v := range change {
			if _, ok := s[k]; !ok {
				t.Fatalf("%s has no %s: %v", section, k, s)
			}
			s[k] = v
		}
		doc[section] = s
	}
	applyDNSConfig(t, op, map[string]any{"config": doc})
	old := getDNSConfig(t, op)

	fresh, _, _ := categoryClients(t)
	r := applyDNSConfig(t, fresh, map[string]any{"config": old.Config})
	rebuilt := getDNSConfig(t, fresh)
	if r.Digest != old.Digest || rebuilt.Digest != old.Digest || !reflect.DeepEqual(rebuilt.Config, old.Config) {
		t.Fatalf("rebuilt %v\nwant %v", rebuilt.Config, old.Config)
	}
}

func TestRebindProtectionSettings(t *testing.T) {
	op, _, e := categoryClients(t)
	get := func() map[string]any {
		t.Helper()
		var s map[string]any
		if code := op.do(http.MethodGet, "/resolver-settings", nil, &s); code != http.StatusOK {
			t.Fatalf("settings -> %d", code)
		}
		return s
	}
	protection := func() *controlv1.RebindProtection {
		t.Helper()
		var raw []byte
		if err := e.st.Pool.QueryRow(context.Background(), "select snapshot from group_snapshots order by version desc limit 1").Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var snap controlv1.ConfigSnapshot
		if err := proto.Unmarshal(raw, &snap); err != nil {
			t.Fatal(err)
		}
		return snap.RebindProtection
	}
	s := get()
	if s["rebind_protection"] != false || protection() != nil {
		t.Fatalf("protection must be off by default: %v", s)
	}
	s["rebind_protection"], s["rebind_allow_domains"] = true, []string{" Plex.Direct", "plex.direct."}
	if code := op.do(http.MethodPut, "/resolver-settings", s, nil); code != http.StatusOK {
		t.Fatalf("enable -> %d", code)
	}
	if p := protection(); p == nil || !slices.Equal(p.AllowDomains, []string{"plex.direct."}) {
		t.Fatalf("snapshot has %v", p)
	}
	// A client that does not know the fields leaves them alone.
	s = get()
	delete(s, "rebind_protection")
	delete(s, "rebind_allow_domains")
	if code := op.do(http.MethodPut, "/resolver-settings", s, nil); code != http.StatusOK || protection() == nil {
		t.Fatalf("update without the fields -> %d, protection %v", code, protection())
	}
	s = get()
	for _, bad := range []string{".", "a..b"} {
		s["rebind_allow_domains"] = []string{bad}
		if code := op.do(http.MethodPut, "/resolver-settings", s, nil); code != http.StatusBadRequest {
			t.Errorf("domain %q -> %d", bad, code)
		}
	}
}
