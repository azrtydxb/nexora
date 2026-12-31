package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/piwi3910/nexora/mgmt/internal/api"
	"github.com/piwi3910/nexora/mgmt/internal/catzone"
	"github.com/piwi3910/nexora/mgmt/internal/dnssec"
	"github.com/piwi3910/nexora/mgmt/internal/odoh"
	"github.com/piwi3910/nexora/mgmt/internal/snapshot"
	"github.com/piwi3910/nexora/mgmt/internal/tsigkey"
	"github.com/piwi3910/nexora/mgmt/internal/zone"
)

const (
	xfrSecret = "MDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTIzNDU2Nzg5MDE="
	rpzSecret = "YWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXphYmNkZWY="
)

func hostedConfig(expires time.Time) string {
	return `{
  "tsig_keys": [
    {"name": "inside.", "algorithm": "hmac-sha256", "secret": "` + rpzSecret + `"},
    {"name": "xfr.", "algorithm": "hmac-sha256", "secret": "` + xfrSecret + `"}
  ],
  "trust_anchors": [
    {"zone": ".", "ds": "20326 8 2 E06D44B80B8F1D39A95C0B0D7C65D08458E880409BBC683457104237C7F8EC8D"},
    {"zone": ".", "ds": "38696 8 2 683D2D0ACB8C9B712A1948B27F741219298D0A450D612C483AF444A4C0FB2B16"},
    {"zone": "corp.example.", "ds": "12345 13 2 E06D44B80B8F1D39A95C0B0D7C65D08458E880409BBC683457104237C7F8EC8D"}],
  "negative_trust_anchors": [{"domain": "broken.example.", "reason": "their fault", "expires_at": "` + expires.UTC().Format(time.RFC3339) + `"}],
  "rpz_zones": [
    {"name": "threats.example.", "source_type": "transfer", "primary": "192.0.2.9:53", "tsig_key_name": "feed.", "tsig_algorithm": "hmac-sha256",
     "tsig_secret": "` + rpzSecret + `", "min_refresh_seconds": 60, "policy_override": "given", "zonemd_verify": "off"},
    {"name": "local.rpz.", "source_type": "file", "min_refresh_seconds": 60, "policy_override": "nxdomain",
     "content": "$TTL 60\n@ IN SOA a. b. 1 60 60 60 60\n@ IN NS a.\nbad.example IN CNAME .\n"}
  ],
  "catalog_zones": [{"name": "catalog.example.", "role": "producer", "transfer_allow_cidrs": ["192.0.2.0/24"], "transfer_tsig_key": "xfr."}],
  "zones": [
    {"name": "copy.example.", "kind": "secondary", "default_ttl": 3600, "primaries": [{"address": "192.0.2.10:53", "tsig_key": "xfr."}], "zonemd_verify": "required"},
    {"name": "dynamic.example.", "kind": "primary", "default_ttl": 300,
     "soa": {"mname": "ns.dynamic.example.", "rname": "admin.dynamic.example.", "refresh": 10800, "retry": 3600, "expire": 1209600, "minimum": 3600, "ttl": 3600},
     "update_tsig_keys": ["xfr."], "update_allow_cidrs": ["10.0.0.0/8"]},
    {"name": "house.example.", "kind": "primary", "default_ttl": 600, "catalog_zone": "catalog.example.", "engine_group": "default",
     "soa": {"mname": "ns1.house.example.", "rname": "admin.house.example.", "refresh": 7200, "retry": 1800, "expire": 604800, "minimum": 300, "ttl": 600},
     "transfer_allow_cidrs": ["192.0.2.0/24"], "transfer_tsig_key": "xfr.", "notify": [{"address": "192.0.2.10:53"}], "allow_query_cidrs": ["10.0.0.0/8"],
     "zonemd_generate": true,
     "dnssec": {"algorithm": 13, "nsec_mode": "nsec", "key_backend": "kek", "propagation_delay_seconds": 60, "parent_ds_ttl_seconds": 3600, "zsk_lifetime_days": 30},
     "records": ["house.example. 600 NS ns1.house.example.", "house.example. 600 TXT \"hello; world\"", "nas.house.example. 60 A 192.168.1.10", "ns1.house.example. 600 A 192.0.2.1"]},
    {"name": "split.example.", "kind": "primary", "default_ttl": 600,
     "soa": {"mname": "ns1.split.example.", "rname": "admin.split.example.", "refresh": 7200, "retry": 1800, "expire": 604800, "minimum": 300, "ttl": 600},
     "transfer_allow_cidrs": ["192.0.2.0/24"], "transfer_tsig_key": "xfr.",
     "records": ["split.example. 600 NS ns1.split.example.", "ns1.split.example. 600 A 192.0.2.1", "www.split.example. 60 A 192.0.2.80"],
     "views": [{"name": "inside", "kind": "primary", "default_ttl": 600, "cidrs": ["192.168.0.0/16"], "active": true,
       "soa": {"mname": "ns1.split.example.", "rname": "admin.split.example.", "refresh": 7200, "retry": 1800, "expire": 604800, "minimum": 300, "ttl": 600},
       "transfer_allow_cidrs": ["192.168.0.0/16"], "transfer_tsig_key": "inside.", "bound_tsig_keys": ["inside."],
       "records": ["split.example. 600 NS ns1.split.example.", "ns1.split.example. 600 A 192.168.1.1", "www.split.example. 60 A 192.168.1.80"]}]}
  ],
  "odoh": {"target_enabled": false, "proxy_enabled": false, "proxy_targets": [], "proxy_timeout_ms": 1500, "key_rotation_hours": 48}
}`
}

func hostedClients(t *testing.T) (admin, op *client, e *apiEnv, gate *[]zone.Blocker) {
	t.Helper()
	gate = &[]zone.Blocker{}
	op, _, e = roleClientsWith(t, func(d *api.Deps) {
		d.Secrets = odohKEK(t)
		d.TSIGKeys = &tsigkey.Service{Store: d.Store, Box: d.Secrets}
		signing := &dnssec.Service{Store: d.Store, Zones: d.Zones, Box: d.Secrets}
		d.Zones.Signer = &dnssec.Store{Box: d.Secrets}
		d.ZoneDNSSEC = signing
		d.Zones.SplitDNSGate = func(context.Context, pgx.Tx, *uuid.UUID) ([]zone.Blocker, error) { return *gate, nil }
		d.Zones.ActivationTrust = func(context.Context, pgx.Tx, uuid.UUID) error { return nil }
		cat := &catzone.Service{Store: d.Store, Zones: d.Zones, Build: d.Build}
		d.Zones.CatalogChanged = cat.Regenerate
		d.CatalogZones = api.NewCatalogZoneService(cat)
		d.ODoH = api.NewODoHService(d.Store, &odoh.Keys{Pool: d.Store.Pool, Box: d.Secrets}, snapshot.BuildConfig{})
	})
	admin = e.client(t)
	if code := admin.do("POST", "/auth/login", map[string]string{"username": "admin", "password": "admin-password-1"}, nil); code != 200 {
		t.Fatalf("login -> %d", code)
	}
	return admin, op, e, gate
}

func parseConfig(t *testing.T, raw string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func withSecrets(t *testing.T, c *client) dnsConfigState {
	t.Helper()
	var st dnsConfigState
	if code := c.do(http.MethodGet, "/dns-config?include_secrets=true", nil, &st); code != http.StatusOK {
		t.Fatalf("get dns config with secrets -> %d", code)
	}
	return st
}

func item(t *testing.T, m map[string]any, section, name string) map[string]any {
	t.Helper()
	for _, i := range m[section].([]any) {
		if i := i.(map[string]any); i["name"] == name {
			return i
		}
	}
	t.Fatalf("%s has no %s", section, name)
	return nil
}

func TestDNSConfigZones(t *testing.T) {
	admin, op, e, _ := hostedClients(t)
	empty := getDNSConfig(t, admin)
	house := func() map[string]any {
		return parseConfig(t, hostedConfig(time.Now().Add(48*time.Hour).Truncate(time.Hour)))
	}

	// Everything in one version, and what is read back is what was sent.
	versions, _ := dnsConfigCounts(t, e)
	if first := applyDNSConfig(t, admin, map[string]any{"config": house()}); !first.Applied || !first.has("zones", "created", "house.example.") || !first.has("odoh", "updated", "") {
		t.Fatalf("apply: %+v", first)
	}
	if v, a := dnsConfigCounts(t, e); v != versions+1 || a != 1 {
		t.Fatalf("one apply made %d versions and %d audits", v-versions, a)
	}
	got := withSecrets(t, admin)
	for section, want := range house() {
		if !reflect.DeepEqual(got.Config[section], want) {
			g, _ := json.MarshalIndent(got.Config[section], "", " ")
			w, _ := json.MarshalIndent(want, "", " ")
			t.Errorf("%s:\n%s\nwant\n%s", section, g, w)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
	if again := applyDNSConfig(t, admin, map[string]any{"config": house()}); again.Applied || len(again.Changes) != 0 {
		t.Fatalf("the same again: %+v", again)
	}

	// Secrets are for administrators who ask, and never in the audit log.
	if code := op.do(http.MethodGet, "/dns-config?include_secrets=true", nil, nil); code != http.StatusForbidden {
		t.Fatalf("operator reads secrets -> %d", code)
	}
	plain := getDNSConfig(t, op)
	raw, _ := json.Marshal(plain.Config)
	if plain.Digest != got.Digest || strings.Contains(string(raw), xfrSecret) || strings.Contains(string(raw), rpzSecret) {
		t.Fatal("secrets without asking for them")
	}
	var leaked int
	if err := e.st.Pool.QueryRow(context.Background(), "select count(*) from audit_log a where a::text like '%' || $1 || '%' or a::text like '%' || $2 || '%'", xfrSecret, rpzSecret).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("secrets in the audit log: %d %v", leaked, err)
	}

	// What an operator reads can be sent back, with a change; keys stay as they are.
	item(t, plain.Config, "zones", "house.example.")["records"] = []string{"house.example. 600 NS ns1.house.example.", "ns1.house.example. 600 A 192.0.2.2"}
	view := item(t, plain.Config, "zones", "split.example.")["views"].([]any)[0].(map[string]any)
	view["cidrs"] = []string{"192.168.0.0/16", "fd00::/8"}
	edit := applyDNSConfig(t, op, map[string]any{"config": plain.Config, "if_digest": plain.Digest})
	if len(edit.Changes) != 2 || !edit.has("zones", "updated", "house.example.") || !edit.has("zones", "updated", "split.example.") {
		t.Fatalf("operator's change: %+v", edit)
	}
	keys := []any{map[string]any{"name": "xfr.", "algorithm": "hmac-sha512"}}
	if code := op.do(http.MethodPut, "/dns-config", map[string]any{"config": map[string]any{"tsig_keys": keys}}, nil); code != http.StatusForbidden {
		t.Fatalf("operator changes keys -> %d", code)
	}

	// Another secret for a key in use; the zones keep it.
	c := house()
	c["tsig_keys"].([]any)[1].(map[string]any)["secret"] = rpzSecret
	c["rpz_zones"] = []any{c["rpz_zones"].([]any)[1], c["rpz_zones"].([]any)[0]}
	if r := applyDNSConfig(t, admin, map[string]any{"config": c}); !r.has("tsig_keys", "updated", "xfr.") {
		t.Fatalf("replace a secret: %+v", r)
	}
	if now := withSecrets(t, admin); !reflect.DeepEqual(now.Config["tsig_keys"], c["tsig_keys"]) || !reflect.DeepEqual(now.Config["zones"], c["zones"]) || !reflect.DeepEqual(now.Config["rpz_zones"], c["rpz_zones"]) {
		t.Fatalf("after replacing a secret: %+v", now.Config)
	}

	// A mistake anywhere changes nothing.
	before := getDNSConfig(t, admin)
	bad := house()
	item(t, bad, "zones", "split.example.")["records"] = []string{"split.example. 600 NS ns1.split.example.", "$INCLUDE /etc/passwd"}
	bad["trust_anchors"] = bad["trust_anchors"].([]any)[:2]
	if code := admin.do(http.MethodPut, "/dns-config", map[string]any{"config": bad}, nil); code != http.StatusBadRequest || getDNSConfig(t, admin).Digest != before.Digest {
		t.Fatalf("bad record -> %d", code)
	}

	// Back to nothing.
	if r := applyDNSConfig(t, admin, map[string]any{"config": empty.Config}); !r.Applied || r.Digest != empty.Digest {
		t.Fatalf("back to the start: %+v", r)
	}
}

// A view that cannot be served yet must not keep the rest of the settings from being applied.
func TestDNSConfigLeavesViewStaged(t *testing.T) {
	admin, _, _, gate := hostedClients(t)
	*gate = []zone.Blocker{{Kind: "engine", Reason: "not connected"}}
	c := parseConfig(t, hostedConfig(time.Now().Add(48*time.Hour).Truncate(time.Hour)))
	active := func() any {
		return item(t, getDNSConfig(t, admin).Config, "zones", "split.example.")["views"].([]any)[0].(map[string]any)["active"]
	}
	if r := applyDNSConfig(t, admin, map[string]any{"config": c}); !r.Applied || active() != nil {
		t.Fatalf("apply without engines: %+v, active %v", r, active())
	}
	*gate = nil
	if r := applyDNSConfig(t, admin, map[string]any{"config": c}); !r.Applied || active() != true {
		t.Fatalf("apply with engines: %+v, active %v", r, active())
	}
}
