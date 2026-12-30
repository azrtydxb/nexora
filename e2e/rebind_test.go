package e2e

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/piwi3910/nexora/e2e/harness"
)

// A public name that answers with an address inside the network is withheld once protection is on,
// unless its domain is allowed or it comes from a forward zone; the query log names the reason.
func TestRebindProtection(t *testing.T) {
	env := harness.New(t)
	mgmt := env.StartMgmt(env.StartPostgres(), env.InitCA(), harness.MgmtOptions{})
	api := harness.Bootstrap(t, env, mgmt.SetupToken(t), mgmt.BaseURL)
	api.DisableForwardedValidation()
	outside, inside := env.StartDNSFixture(), env.StartDNSFixture()
	outside.SetRecords(t, "evil.test. 300 IN A 192.168.1.1", "evil6.test. 300 IN AAAA fd00::1",
		"app.plex.test. 300 IN A 192.168.1.2", "good.test. 300 IN A 192.0.2.1")
	inside.SetRecords(t, "nas.corp.test. 300 IN A 192.168.1.3")
	api.Must("POST", "/upstreams", map[string]any{"name": "outside", "protocol": "udp", "address": outside.UDP, "timeout_ms": 3000, "enabled": true, "position": 0}, nil, 201)
	api.Must("POST", "/forward-zones", map[string]any{"domain": "corp.test", "addresses": []string{inside.UDP}, "validate": false}, nil, 201)
	eng := env.StartManagedEngine("rebind-engine", []string{mgmt.GRPCURL}, api.CreateJoinToken())
	applied := func() {
		t.Helper()
		v := api.LatestVersion()
		api.WaitEngine("rebind-engine", 60*time.Second, func(e harness.EngineView) bool { return e.AppliedVersion == v })
	}
	ask := func(name string, qtype uint16, want ...string) {
		t.Helper()
		r := harness.MustQuery(t, eng.DNS, name, qtype, harness.QueryOpts{})
		var got []string
		for _, rr := range r.Answer {
			got = append(got, dns.Field(rr, 1))
		}
		if r.Rcode != dns.RcodeSuccess || !slices.Equal(got, want) {
			t.Fatalf("%s: rcode %d, answers %v, want %v", name, r.Rcode, got, want)
		}
	}
	applied()
	ask("evil.test.", dns.TypeA, "192.168.1.1") // off by default; this answer is cached

	var rs map[string]any
	api.Must("GET", "/resolver-settings", nil, &rs, 200)
	rs["rebind_protection"], rs["rebind_allow_domains"] = true, []string{"plex.test"}
	api.Must("PUT", "/resolver-settings", rs, nil, 200)
	applied()
	ask("evil.test.", dns.TypeA)
	ask("evil6.test.", dns.TypeAAAA)
	ask("app.plex.test.", dns.TypeA, "192.168.1.2")
	ask("good.test.", dns.TypeA, "192.0.2.1")
	ask("nas.corp.test.", dns.TypeA, "192.168.1.3")

	harness.EventuallyTrue(t, 5*time.Second, func() bool {
		return eng.Metric(t, "nexora_rebind_blocked_total", nil) == 2
	}, "withheld answers counted")
	harness.EventuallyTrue(t, 30*time.Second, func() bool {
		var page struct {
			Records []struct{ Name, Filter string } `json:"records"`
		}
		api.Must("GET", "/query-log?limit=10&source=rebind", nil, &page, 200)
		var names []string
		for _, r := range page.Records {
			if r.Filter == "blocked" {
				names = append(names, strings.TrimSuffix(r.Name, "."))
			}
		}
		slices.Sort(names)
		return slices.Equal(names, []string{"evil.test", "evil6.test"})
	}, "query log shows the withheld answers by source")
}
