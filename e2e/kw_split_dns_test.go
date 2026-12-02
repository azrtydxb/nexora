package e2e

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/piwi3910/nexora/e2e/harness"
)

// kwSplitZone is the dedicated zone family TestKwSplitDNS creates and removes. It lives under the
// same test domain as the other kw tests (nexora-smoke.test) and never overlaps a real zone.
const kwSplitZone = "split-dns-acceptance.nexora-smoke.test."

const (
	// kwSplitDefaultA and kwSplitViewA are documentation addresses (RFC 5737).
	kwSplitDefaultA = "192.0.2.80"
	kwSplitViewA    = "192.0.2.81"
	// kwSplitOutsidePrefix is TEST-NET-1: no kw client has an address in it, so moving the view's
	// matcher there puts the runner outside the view.
	kwSplitOutsidePrefix = "192.0.2.0/24"
)

type kwSplitZoneJSON struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Revision int64  `json:"revision"`
}

type kwSplitViewJSON struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	IsDefault  bool     `json:"is_default"`
	State      string   `json:"state"`
	MatchCIDRs []string `json:"match_cidrs"`
	Revision   int64    `json:"revision"`
}

type kwSplitPreviewJSON struct {
	View        kwSplitViewJSON `json:"view"`
	MatchedCIDR *string         `json:"matched_cidr"`
	QueryACL    struct {
		Allowed bool `json:"allowed"`
	} `json:"query_acl"`
}

// kwSplitRunnerIP returns the source address the runner uses towards addr, which is the address an
// engine sees as the transport peer unless the network translates it.
func kwSplitRunnerIP(t *testing.T, addr string) string {
	t.Helper()
	c, err := net.Dial("udp", addr)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	defer func() { _ = c.Close() }()
	return c.LocalAddr().(*net.UDPAddr).IP.String()
}

func kwSplitHostCIDR(ip string) string {
	if p := net.ParseIP(ip); p != nil && p.To4() == nil {
		return ip + "/128"
	}
	return ip + "/32"
}

// kwSplitExpect describes one answer: an authoritative A value, or an authoritative NXDOMAIN.
type kwSplitExpect struct {
	a        string
	nxdomain bool
}

func (e kwSplitExpect) String() string {
	if e.nxdomain {
		return "NXDOMAIN"
	}
	return "A " + e.a
}

func (e kwSplitExpect) matches(r *dns.Msg) bool {
	if !r.Authoritative {
		return false
	}
	if e.nxdomain {
		return r.Rcode == dns.RcodeNameError
	}
	got := aValues(r)
	return r.Rcode == dns.RcodeSuccess && len(got) == 1 && got[0] == e.a
}

// kwSplitWaitAnswers polls until every address returns exactly the wanted answers over UDP and TCP
// (from the bound source when set, else from the runner's own address).
func kwSplitWaitAnswers(t *testing.T, addrs []string, source string, want map[string]kwSplitExpect, label string) {
	t.Helper()
	harness.Eventually(t, 120*time.Second, func() error {
		for _, addr := range addrs {
			for _, tcp := range []bool{false, true} {
				for name, exp := range want {
					r, err := queryErr(addr, name, dns.TypeA, qopt{TCP: tcp, Source: source, Timeout: 3 * time.Second})
					if err != nil {
						return fmt.Errorf("%s %s tcp=%v: %w", addr, name, tcp, err)
					}
					if !exp.matches(r) {
						return fmt.Errorf("%s %s tcp=%v: rcode %s aa=%v answer %v, want %s (a NAT in front of the engine hides the runner: set NEXORA_KW_SPLIT_RUNNER_CIDR)",
							addr, name, tcp, dns.RcodeToString[r.Rcode], r.Authoritative, aValues(r), exp)
					}
				}
			}
		}
		return nil
	})
	t.Logf("%s: %d address(es) answer as expected over UDP and TCP", label, len(addrs))
}

// kwSplitAllEnginesAt waits until every connected engine applied at least version without rejecting
// it, and the connected count equals the expected fleet size: the per-engine proof that the view
// configuration reached each engine.
func kwSplitAllEnginesAt(t *testing.T, env kwEnv, api *harness.API, version uint64) {
	t.Helper()
	harness.Eventually(t, 120*time.Second, func() error {
		var engines []harness.EngineView
		if _, err := api.Do(http.MethodGet, "/engines", nil, &engines); err != nil {
			return err
		}
		connected := 0
		for _, e := range engines {
			if !e.Connected || e.RevokedAt != nil {
				continue
			}
			connected++
			if e.RejectedVersion != nil && *e.RejectedVersion >= version {
				return fmt.Errorf("engine %s rejected version %d: %s", e.NodeName, *e.RejectedVersion, e.RejectedReason)
			}
			if e.AppliedVersion < version {
				return fmt.Errorf("engine %s applied %d, want >= %d", e.NodeName, e.AppliedVersion, version)
			}
		}
		if connected != env.engines {
			return fmt.Errorf("%d engines connected, want %d", connected, env.engines)
		}
		return nil
	})
}

// kwSplitCleanup cascade-deletes the family named exactly kwSplitZone and verifies it is gone. It
// never touches any other zone.
func kwSplitCleanup(t *testing.T, api *harness.API) {
	t.Helper()
	find := func() (zs []kwSplitZoneJSON, err error) {
		var all []kwSplitZoneJSON
		if _, err = api.Do(http.MethodGet, "/zones", nil, &all); err != nil {
			return nil, err
		}
		for _, z := range all {
			if strings.EqualFold(strings.TrimSuffix(z.Name, "."), strings.TrimSuffix(kwSplitZone, ".")) {
				zs = append(zs, z)
			}
		}
		return zs, nil
	}
	zs, err := find()
	if err != nil {
		t.Errorf("cleanup: list zones: %v", err)
		return
	}
	for _, z := range zs {
		path := fmt.Sprintf("/zones/%s?revision=%d&cascade=true", z.ID, z.Revision)
		if status, err := api.Do(http.MethodDelete, path, nil, nil); err != nil && status != http.StatusNotFound {
			t.Errorf("cleanup: delete %s: %v", kwSplitZone, err)
		}
	}
	if left, err := find(); err == nil && len(left) > 0 {
		t.Errorf("cleanup: %s still exists", kwSplitZone)
	}
}

// TestKwSplitDNS proves split-horizon DNS on the live kw fleet with a temporary zone family. It
// creates split-dns-acceptance.nexora-smoke.test with a default view and a named view whose matcher
// holds the runner's source address, previews and activates the view (the capability gate must pass
// against the real fleet), then checks both client-facing addresses and the engine pod over UDP and
// TCP, that every engine applied the configuration, and that moving the matcher away puts the
// runner back on the default view. Everything is removed by cascade, also on failure. It touches no
// other zone.
//
// It runs only with NEXORA_KW_SPLIT_DNS=1 (set by scripts/kw-acceptance.sh unless
// NEXORA_KW_SKIP_SPLIT_DNS=1), plus the NEXORA_KW_* variables of TestKwSmoke. Optional:
//
//	NEXORA_KW_SPLIT_RUNNER_CIDR     the prefix engines see for the runner when the network translates
//	                                its address (default: the runner's /32 or /128).
//	NEXORA_KW_SPLIT_OUTSIDE_SOURCE  a second local address of the runner outside the view, queried
//	                                directly as the "outside" source.
//
// The runner is the only guaranteed source, so "outside the view" is proven by moving the matcher to
// 192.0.2.0/24 and asking again from the same runner.
func TestKwSplitDNS(t *testing.T) {
	if os.Getenv("NEXORA_KW_SPLIT_DNS") != "1" {
		t.Skip("NEXORA_KW_SPLIT_DNS is not set")
	}
	env := loadKwEnv(t)
	if env.secondDNSAddr == "" {
		t.Fatal("NEXORA_KW_DNS_ADDR_2 is required (the second client-facing address)")
	}
	api := kwLogin(t, env)
	vips := []string{env.dnsAddr, env.secondDNSAddr}
	targets := []string{env.dnsAddr, env.secondDNSAddr, env.engineAddr}

	runnerIP := kwSplitRunnerIP(t, env.dnsAddr)
	runnerCIDR := kwSplitHostCIDR(runnerIP)
	runnerSeen := true
	if v := os.Getenv("NEXORA_KW_SPLIT_RUNNER_CIDR"); v != "" {
		runnerCIDR, runnerSeen = v, false
	}
	outsideSource := os.Getenv("NEXORA_KW_SPLIT_OUTSIDE_SOURCE")
	t.Logf("runner source %s, view matcher %s", runnerIP, runnerCIDR)

	// Only a leftover with exactly this test's zone name is removed first; every other zone is left alone.
	kwSplitCleanup(t, api)
	// A split family needs explicit transfer peers and a TSIG key on every view before activation
	// (spec S-8). The key outlives the zone in cleanup order: Cleanups run last-in, first-out.
	guard := newTSIGKey(t, api, kwUniqueName("split-acceptance-xfr"))
	t.Cleanup(func() {
		var keys []tsigKeyResp
		if _, err := api.Do(http.MethodGet, "/tsig-keys", nil, &keys); err != nil {
			t.Errorf("cleanup: list TSIG keys: %v", err)
			return
		}
		// Every split-acceptance-xfr-* key belongs to this test, including any an interrupted run left.
		for _, k := range keys {
			if !strings.HasPrefix(k.Name, "split-acceptance-xfr-") {
				continue
			}
			if status, err := api.Do(http.MethodDelete, fmt.Sprintf("/tsig-keys/%s?revision=%d", k.ID, k.Revision), nil, nil); err != nil && status != http.StatusNotFound {
				t.Errorf("cleanup: delete TSIG key %s: %v", k.Name, err)
			}
		}
	})
	transfer := map[string]any{"transfer": map[string]any{"allow_cidrs": []string{"127.0.0.1/32"}, "tsig_key_id": guard.ID}}
	t.Cleanup(func() { kwSplitCleanup(t, api) })

	appName := "app." + kwSplitZone
	onlyName := "only-view." + kwSplitZone

	// 1. the family: the default view answers 192.0.2.80.
	var def kwSplitZoneJSON
	api.Must(http.MethodPost, "/zones", map[string]any{
		"name": kwSplitZone, "kind": "primary", "default_ttl": 5,
		"soa":         map[string]any{"mname": "ns1." + kwSplitZone, "rname": "hostmaster." + kwSplitZone, "minimum": 5, "ttl": 5},
		"nameservers": []string{"ns1." + kwSplitZone},
	}, &def, http.StatusCreated)
	api.PatchZone(def.ID, transfer)
	addRecord(t, api, def.ID, "ns1."+kwSplitZone, "A", "192.0.2.53")
	addRecord(t, api, def.ID, appName, "A", kwSplitDefaultA)
	kwSplitWaitAnswers(t, vips, "", map[string]kwSplitExpect{appName: {a: kwSplitDefaultA}}, "before the view: default")

	// 2. a staged named view for the runner's prefix with its own records.
	var view kwSplitViewJSON
	api.Must(http.MethodPost, "/zones/"+def.ID+"/views", map[string]any{
		"name": "acceptance", "cidrs": []string{runnerCIDR}, "kind": "primary",
		"nameservers": []string{"ns1." + kwSplitZone},
	}, &view, http.StatusCreated)
	if view.State != "staged" || view.IsDefault {
		t.Fatalf("new view: state %q default %v, want a staged named view", view.State, view.IsDefault)
	}
	api.PatchZone(view.ID, transfer)
	addRecord(t, api, view.ID, "ns1."+kwSplitZone, "A", "192.0.2.53")
	addRecord(t, api, view.ID, appName, "A", kwSplitViewA)
	addRecord(t, api, view.ID, onlyName, "A", kwSplitViewA)

	// A staged view is not served: the runner still gets the default.
	kwSplitWaitAnswers(t, vips, "", map[string]kwSplitExpect{appName: {a: kwSplitDefaultA}}, "staged view not served")

	// 3. preview reports the view that serves an address now: while the view is staged the runner
	// still selects the default, and an outside address always does.
	var in, out kwSplitPreviewJSON
	api.Must(http.MethodPost, "/zones/"+def.ID+"/views/preview", map[string]any{"address": runnerIP}, &in, http.StatusOK)
	if !in.View.IsDefault || in.MatchedCIDR != nil {
		t.Fatalf("preview of %s while the view is staged: view %q matched %v, want the default", runnerIP, in.View.Name, in.MatchedCIDR)
	}
	api.Must(http.MethodPost, "/zones/"+def.ID+"/views/preview", map[string]any{"address": "192.0.2.1"}, &out, http.StatusOK)
	if !out.View.IsDefault || out.MatchedCIDR != nil {
		t.Fatalf("preview of 192.0.2.1: view %q matched %v, want the default", out.View.Name, out.MatchedCIDR)
	}

	// 4. activate: the capability gate must accept the real fleet.
	var fresh kwSplitViewJSON
	api.Must(http.MethodGet, "/zones/"+def.ID+"/views/"+view.ID, nil, &fresh, http.StatusOK)
	status, err := api.Do(http.MethodPost, "/zones/"+def.ID+"/views/"+view.ID+"/activate", map[string]any{"revision": fresh.Revision}, &fresh)
	if err != nil {
		t.Fatalf("activate view: status %d (409 split_dns_incompatible means an engine or instance lacks the capability): %v", status, err)
	}
	if fresh.State != "active" {
		t.Fatalf("view state %q after activation, want active", fresh.State)
	}
	api.Must(http.MethodPost, "/zones/"+def.ID+"/views/preview", map[string]any{"address": runnerIP}, &in, http.StatusOK)
	if runnerSeen && (in.View.ID != view.ID || in.MatchedCIDR == nil || !in.QueryACL.Allowed) {
		t.Fatalf("preview of %s after activation: view %q matched %v acl allowed %v, want view %s allowed", runnerIP, in.View.Name, in.MatchedCIDR, in.QueryACL.Allowed, view.ID)
	}

	// 5. every engine applies the configuration; the runner gets its view's answers on both VIPs
	// and the engine pod, over UDP and TCP.
	kwSplitAllEnginesAt(t, env, api, api.LatestVersion())
	kwSplitWaitAnswers(t, targets, "", map[string]kwSplitExpect{appName: {a: kwSplitViewA}, onlyName: {a: kwSplitViewA}}, "inside the view")

	// 6. a source outside the view gets the default view's answers, and a name that exists only in
	// the named view is NXDOMAIN there.
	outside := map[string]kwSplitExpect{appName: {a: kwSplitDefaultA}, onlyName: {nxdomain: true}}
	if outsideSource != "" {
		kwSplitWaitAnswers(t, vips, outsideSource, outside, "outside source "+outsideSource)
	}
	api.Must(http.MethodGet, "/zones/"+def.ID+"/views/"+view.ID, nil, &fresh, http.StatusOK)
	api.Must(http.MethodPatch, "/zones/"+def.ID+"/views/"+view.ID,
		map[string]any{"revision": fresh.Revision, "cidrs": []string{kwSplitOutsidePrefix}}, &fresh, http.StatusOK)
	kwSplitAllEnginesAt(t, env, api, api.LatestVersion())
	kwSplitWaitAnswers(t, targets, "", outside, "matcher moved away: the runner is on the default view")
}
