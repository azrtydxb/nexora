package e2e

import (
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/piwi3910/nexora/e2e/harness"
)

// updvZone is the zone TestSplitDNSUpdate updates.
const updvZone = "updv.test."

// sendUpdate sends one TSIG-signed RFC 2136 UPDATE for the zone updvZone from src and returns its rcode.
func sendUpdate(src, server string, key tsigKeyResp, build func(m *dns.Msg)) (int, error) {
	m := new(dns.Msg)
	m.SetUpdate(updvZone)
	build(m)
	m.SetTsig(key.Name, dns.HmacSHA256, 300, time.Now().Unix())
	c := &dns.Client{Net: "udp", Timeout: 8 * time.Second, TsigSecret: map[string]string{key.Name: key.Secret},
		Dialer: &net.Dialer{LocalAddr: &net.UDPAddr{IP: net.ParseIP(src)}}}
	r, _, err := c.Exchange(m, server)
	if err != nil {
		return 0, err
	}
	return r.Rcode, nil
}

func insertA(t *testing.T, name, addr string) func(*dns.Msg) {
	return func(m *dns.Msg) { m.Insert([]dns.RR{mustRR(t, fmt.Sprintf("%s 300 IN A %s", name, addr))}) }
}

// TestSplitDNSUpdate covers S-9: a dynamic UPDATE is routed to the view its source selects, is
// authorised by that view's own policy, and changes only that view (records, serial and journal).
// A rejected prerequisite and a refused policy change nothing; a matcher edit re-routes later
// updates and a stale revision cannot edit the matcher.
func TestSplitDNSUpdate(t *testing.T) {
	e := startSplitEnv(t, "updv-1")
	api, eng := e.api, e.engines[0]
	const zn = updvZone
	key := newTSIGKey(t, api, "split-ddns.")

	def := newSplitZone(t, api, zn, "203.0.113.50", nil)
	internal := newSplitView(t, api, def.ID, zn, "internal", []string{"127.0.0.2/32"}, "192.168.10.50")
	// UPDATE grants are per view: only the internal view lets the key update for now.
	api.PatchZone(internal, map[string]any{"update": map[string]any{"tsig_key_ids": []string{key.ID}}})
	activateView(t, api, def.ID, internal, "updv-1")
	wantSplitA(t, eng, srcB, "www."+zn, "192.168.10.50")
	if eng.Metric(t, "nexora_control_connected", nil) != 1 {
		t.Fatal("engine control stream is not connected")
	}
	serial := func(id string) int64 { return api.View(def.ID, id).Serial }
	defSerial0, intSerial0 := serial(def.ID), serial(internal)

	// 1. From the internal view's CIDR the update lands in the internal view only.
	harness.Eventually(t, 15*time.Second, func() error { // KeyMaterial with the new key may still be in flight
		rc, err := sendUpdate(srcB, eng.DNS, key, insertA(t, "new."+zn, "10.9.9.9"))
		if err != nil {
			return err
		}
		if rc != dns.RcodeSuccess {
			return fmt.Errorf("update from the internal CIDR: rcode %s", dns.RcodeToString[rc])
		}
		return nil
	})
	wantSplitA(t, eng, srcB, "new."+zn, "10.9.9.9")
	wantRcode(t, eng, srcDefault, "new."+zn, dns.TypeA, dns.RcodeNameError)
	if got := serial(internal); got <= intSerial0 {
		t.Fatalf("internal serial %d did not advance from %d", got, intSerial0)
	}
	if got := serial(def.ID); got != defSerial0 {
		t.Fatalf("default serial moved %d -> %d by an update of the internal view", defSerial0, got)
	}

	// 2. The default view has no grant: the same key from a default client is refused.
	if rc, err := sendUpdate(srcDefault, eng.DNS, key, insertA(t, "nope."+zn, "10.9.9.10")); err != nil || rc != dns.RcodeRefused {
		t.Fatalf("update from a default client without a grant: rcode %d err %v, want REFUSED", rc, err)
	}
	wantRcode(t, eng, srcDefault, "nope."+zn, dns.TypeA, dns.RcodeNameError)
	wantRcode(t, eng, srcB, "nope."+zn, dns.TypeA, dns.RcodeNameError)

	// 3. A failed prerequisite changes nothing anywhere.
	rc, err := sendUpdate(srcB, eng.DNS, key, func(m *dns.Msg) {
		m.NameNotUsed([]dns.RR{&dns.ANY{Hdr: dns.RR_Header{Name: "new." + zn}}})
		insertA(t, "prereq."+zn, "10.9.9.11")(m)
	})
	if err != nil || rc != dns.RcodeYXDomain {
		t.Fatalf("update with a failing prerequisite: rcode %d err %v, want YXDOMAIN", rc, err)
	}
	wantRcode(t, eng, srcB, "prereq."+zn, dns.TypeA, dns.RcodeNameError)
	wantRcode(t, eng, srcDefault, "prereq."+zn, dns.TypeA, dns.RcodeNameError)

	// 4. Grant the default view too: its clients' updates change the default only.
	api.PatchZone(def.ID, map[string]any{"update": map[string]any{"tsig_key_ids": []string{key.ID}}})
	waitLatestApplied(t, api, "updv-1")
	intSerial1 := serial(internal)
	harness.Eventually(t, 15*time.Second, func() error {
		rc, err := sendUpdate(srcDefault, eng.DNS, key, insertA(t, "dflt."+zn, "203.0.113.60"))
		if err != nil {
			return err
		}
		if rc != dns.RcodeSuccess {
			return fmt.Errorf("update from a default client: rcode %s", dns.RcodeToString[rc])
		}
		return nil
	})
	wantSplitA(t, eng, srcDefault, "dflt."+zn, "203.0.113.60")
	wantRcode(t, eng, srcB, "dflt."+zn, dns.TypeA, dns.RcodeNameError)
	if got := serial(internal); got != intSerial1 {
		t.Fatalf("internal serial moved %d -> %d by an update of the default view", intSerial1, got)
	}

	// 5. A matcher edit needs the current revision; once applied, the same source is routed to
	// the default and the formerly selected view is left alone.
	rev := api.ZoneRevision(internal)
	if st := api.SetViewCIDRs(def.ID, internal, rev+1000, []string{"127.0.0.3/32"}); st != http.StatusConflict {
		t.Fatalf("matcher edit with a stale revision: status %d, want 409", st)
	}
	wantSplitA(t, eng, srcB, "www."+zn, "192.168.10.50") // the refused edit changed nothing
	if st := api.SetViewCIDRs(def.ID, internal, rev, []string{"127.0.0.3/32"}); st != http.StatusOK {
		t.Fatalf("matcher edit: status %d, want 200", st)
	}
	waitLatestApplied(t, api, "updv-1")
	wantSplitA(t, eng, srcC, "www."+zn, "192.168.10.50")
	wantSplitA(t, eng, srcB, "www."+zn, "203.0.113.50")
	intSerial2 := serial(internal)
	if rc, err := sendUpdate(srcB, eng.DNS, key, insertA(t, "moved."+zn, "203.0.113.61")); err != nil || rc != dns.RcodeSuccess {
		t.Fatalf("update from the re-routed source: rcode %d err %v", rc, err)
	}
	wantSplitA(t, eng, srcDefault, "moved."+zn, "203.0.113.61")
	wantRcode(t, eng, srcC, "moved."+zn, dns.TypeA, dns.RcodeNameError)
	if got := serial(internal); got != intSerial2 {
		t.Fatalf("internal serial moved %d -> %d by an update from a source it no longer matches", intSerial2, got)
	}
}
