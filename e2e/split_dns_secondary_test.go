package e2e

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/piwi3910/nexora/e2e/harness"
)

type viewSecondaryStatus struct {
	SecondaryStatus struct {
		LastSuccessAt *string `json:"last_success_at"`
		Expired       bool    `json:"expired"`
		LastTrigger   string  `json:"last_trigger"`
	} `json:"secondary_status"`
}

// lastSuccess is the view's last successful refresh time ("" when it never succeeded).
func (s viewSecondaryStatus) lastSuccess() string {
	if s.SecondaryStatus.LastSuccessAt == nil {
		return ""
	}
	return *s.SecondaryStatus.LastSuccessAt
}

func secondaryStatus(t *testing.T, api *harness.API, id string) viewSecondaryStatus {
	t.Helper()
	var s viewSecondaryStatus
	api.Must(http.MethodGet, "/zones/"+id, nil, &s, http.StatusOK)
	return s
}

// TestSplitDNSSecondaryViews covers S-13 with real BIND primaries: a family whose default is a
// primary and whose three named views are secondaries of three independent upstreams that serve
// the same serial. A NOTIFY signed with one upstream's key refreshes only that view; an unbound or
// unsigned NOTIFY wakes nobody; and an upstream that disappears expires only its own view, whose
// clients then get SERVFAIL, never the default's or a sibling's data.
func TestSplitDNSSecondaryViews(t *testing.T) {
	e := startSplitEnv(t, "secv-1")
	api, eng := e.api, e.engines[0]
	const zn = "secv.test."

	soa := func(serial int, timers string) string {
		return fmt.Sprintf("$TTL 60\n@ SOA ns.%s h.%s %d %s\n@ NS ns.%s\nns A 192.0.2.53\n", zn, zn, serial, timers, zn)
	}
	zoneText := func(serial int, timers, www string) string { return soa(serial, timers) + "www A " + www + "\n" }
	const slow = "3600 600 86400 60" // refresh, retry, expire, minimum: only NOTIFY refreshes within the test
	const fast = "5 5 8 60"          // refresh and retry at the 5 s floor, expires after 8 s

	type upstream struct {
		key    tsigKeyResp
		secret string
		named  *harness.Named
		cidr   string
		src    string
		www    string
	}
	ups := []*upstream{
		{cidr: "127.0.0.2/32", src: srcB, www: "10.1.1.1"},
		{cidr: "127.0.0.3/32", src: srcC, www: "10.2.2.2"},
		{cidr: "127.0.0.4/32", src: srcD, www: "10.3.3.3"},
	}
	def := newSplitZone(t, api, zn, "192.0.2.1", nil)
	for i, u := range ups {
		name := fmt.Sprintf("secv-up%d.", i+1)
		u.secret = base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("fixture-secv-key-%d-for-named", i+1)))
		api.Must(http.MethodPost, "/tsig-keys", map[string]any{"name": name, "algorithm": "hmac-sha256", "secret": u.secret}, &u.key, http.StatusCreated)
		timers := slow
		if i == 2 {
			timers = fast
		}
		nz := harness.NamedZone{Name: zn, Type: "primary", AllowTransferKey: name, Text: zoneText(1, timers, u.www)}
		if i == 0 { // only upstream 1 notifies by itself; the test notifies for upstream 2, upstream 3 only has to disappear
			nz.AlsoNotify, nz.NotifyKey = eng.DNS, name
		}
		u.named = e.env.StartNamedConfig(harness.NamedConfig{Keys: []harness.NamedKey{{Name: name, Algorithm: "hmac-sha256", SecretB64: u.secret}}, Zones: []harness.NamedZone{nz}})
	}
	var ids []string
	for i, u := range ups {
		v := api.CreateView(def.ID, map[string]any{
			"name": fmt.Sprintf("up%d", i+1), "kind": "secondary", "cidrs": []string{u.cidr},
			"primaries": []map[string]any{{"address": u.named.Addr, "tsig_key_id": u.key.ID}},
		})
		guardTransfer(t, api, v.ID)
		ids = append(ids, v.ID)
	}
	for i, id := range ids {
		harness.Eventually(t, 90*time.Second, func() error {
			if v := api.View(def.ID, id); !v.Loaded {
				return fmt.Errorf("view up%d has not completed its first transfer", i+1)
			}
			return nil
		})
		activateView(t, api, def.ID, id, "secv-1")
	}

	// Three upstreams at the same serial: each client gets only its own upstream's data.
	wantSplitA(t, eng, srcDefault, "www."+zn, "192.0.2.1")
	for _, u := range ups {
		wantSplitA(t, eng, u.src, "www."+zn, u.www)
	}

	// A NOTIFY from upstream 1 (signed with its key) refreshes view 1 and nobody else.
	before := secondaryStatus(t, api, ids[1])
	ups[0].named.UpdateZone(t, zoneText(2, slow, "10.1.1.9"))
	wantSplitA(t, eng, srcB, "www."+zn, "10.1.1.9")
	if got := secondaryStatus(t, api, ids[0]).SecondaryStatus.LastTrigger; got != "notify" {
		t.Fatalf("view up1 refreshed by %q, want notify", got)
	}
	if v := eng.Metric(t, "nexora_auth_notify_received_total", map[string]string{"result": "forwarded"}); v < 1 {
		t.Fatalf("engine did not forward the NOTIFY (forwarded=%v)", v)
	}
	if after := secondaryStatus(t, api, ids[1]); after.lastSuccess() != before.lastSuccess() || after.SecondaryStatus.LastTrigger == "notify" {
		t.Fatalf("view up2 was woken by up1's NOTIFY: before %+v after %+v", before.SecondaryStatus, after.SecondaryStatus)
	}
	wantSplitA(t, eng, srcC, "www."+zn, "10.2.2.2")

	// Forged or unrouteable NOTIFYs are refused and wake nobody: unsigned, or a valid key that no
	// view of the family is bound to.
	stranger := newTSIGKey(t, api, "secv-stranger.")
	// notify returns the rcode of the reply, or -1 when the reply failed TSIG verification at the
	// client (the engine answers a NOTIFY signed with a key it cannot route with a TSIG error).
	notify := func(key, secret string) int {
		t.Helper()
		m := new(dns.Msg)
		m.SetNotify(zn)
		c := &dns.Client{Timeout: 5 * time.Second}
		if key != "" {
			m.SetTsig(key, dns.HmacSHA256, 300, time.Now().Unix())
			c.TsigSecret = map[string]string{key: secret}
		}
		r, _, err := c.Exchange(m, eng.DNS)
		if err != nil {
			t.Logf("NOTIFY signed with %q: %v", key, err)
			return -1
		}
		return r.Rcode
	}
	harness.EventuallyTrue(t, 15*time.Second, func() bool {
		rc := notify(stranger.Name, stranger.Secret)
		return rc == -1 || rc == dns.RcodeRefused || rc == dns.RcodeNotAuth
	}, "NOTIFY with an unbound key is refused")
	if rc := notify("", ""); rc != dns.RcodeRefused {
		t.Fatalf("unsigned NOTIFY for a split family: rcode %s, want REFUSED", dns.RcodeToString[rc])
	}
	s1 := secondaryStatus(t, api, ids[0])

	// upstream 2 changes silently; a NOTIFY signed with its key refreshes view 2 only.
	ups[1].named.UpdateZone(t, zoneText(2, slow, "10.2.2.9"))
	time.Sleep(2 * time.Second)
	wantSplitA(t, eng, srcC, "www."+zn, "10.2.2.2") // nothing has told view 2 yet
	if rc := notify(ups[1].key.Name, ups[1].secret); rc != dns.RcodeSuccess {
		t.Fatalf("NOTIFY signed with upstream 2's key: rcode %s", dns.RcodeToString[rc])
	}
	wantSplitA(t, eng, srcC, "www."+zn, "10.2.2.9")
	if got := secondaryStatus(t, api, ids[1]).SecondaryStatus.LastTrigger; got != "notify" {
		t.Fatalf("view up2 refreshed by %q, want notify", got)
	}
	if after := secondaryStatus(t, api, ids[0]); after.lastSuccess() != s1.lastSuccess() {
		t.Fatalf("view up1 was woken by up2's NOTIFY: %+v -> %+v", s1.SecondaryStatus, after.SecondaryStatus)
	}
	wantSplitA(t, eng, srcB, "www."+zn, "10.1.1.9")

	// Upstream 3 disappears. Its view expires after its SOA expire time and then answers SERVFAIL
	// (never the default's or another view's records); every sibling keeps serving.
	ups[2].named.Stop()
	harness.Eventually(t, 90*time.Second, func() error {
		r, err := harness.QueryFrom(srcD, eng.DNS, "www."+zn, dns.TypeA, harness.QueryOpts{})
		if err != nil {
			return err
		}
		if r.Rcode != dns.RcodeServerFailure {
			return fmt.Errorf("expired view answers rcode %s A %q, want SERVFAIL", dns.RcodeToString[r.Rcode], harness.FirstA(r))
		}
		return nil
	})
	if len(harness.MustQueryFrom(t, srcD, eng.DNS, "www."+zn, dns.TypeA, harness.QueryOpts{TCP: true}).Answer) != 0 {
		t.Fatal("expired view returned records over TCP")
	}
	wantRcode(t, eng, srcD, "www."+zn, dns.TypeSOA, dns.RcodeServerFailure)
	if !secondaryStatus(t, api, ids[2]).SecondaryStatus.Expired {
		t.Fatal("view up3 is not reported expired")
	}
	wantSplitA(t, eng, srcDefault, "www."+zn, "192.0.2.1")
	wantSplitA(t, eng, srcB, "www."+zn, "10.1.1.9")
	wantSplitA(t, eng, srcC, "www."+zn, "10.2.2.9")
}
