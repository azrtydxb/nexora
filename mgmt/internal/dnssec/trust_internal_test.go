package dnssec

import (
	"math/rand/v2"
	"net/netip"
	"testing"

	"github.com/miekg/dns"

	"github.com/piwi3910/nexora/mgmt/internal/zone"
)

func mp(ss ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(ss))
	for i, s := range ss {
		out[i] = netip.MustParsePrefix(s)
	}
	return out
}

// randomLists returns up to n views of up to 4 distinct nested-friendly prefixes each, unique
// across the views as the matcher requires.
func randomLists(r *rand.Rand, n int) [][]netip.Prefix {
	seen := map[netip.Prefix]bool{}
	var out [][]netip.Prefix
	for range n {
		var l []netip.Prefix
		for range 1 + r.IntN(4) {
			var p netip.Prefix
			if r.IntN(3) == 0 {
				var b [16]byte
				b[0], b[1] = 0x20, 0x01
				b[2] = byte(r.IntN(4))
				b[3] = byte(r.IntN(4))
				p = netip.PrefixFrom(netip.AddrFrom16(b), 16+r.IntN(25)).Masked()
			} else {
				p = netip.PrefixFrom(netip.AddrFrom4([4]byte{10, byte(r.IntN(4)), byte(r.IntN(4)), byte(r.IntN(256))}), 8+r.IntN(25)).Masked()
			}
			if !seen[p] {
				seen[p] = true
				l = append(l, p)
			}
		}
		if len(l) > 0 {
			out = append(out, l)
		}
	}
	return out
}

// TestEnumerateLeavesAgreesWithTheViewMatchers checks the merged walk against the twin of the
// engine matcher: the leaves partition the address space, and every address selects in the two
// matchers the pair of the leaf that contains it.
func TestEnumerateLeavesAgreesWithTheViewMatchers(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for round := range 200 {
		pl, cl := randomLists(r, 1+r.IntN(4)), randomLists(r, 1+r.IntN(4))
		// the two families are independent, so equal prefixes across families are fine
		pm, err := zone.NewViewMatcherPrefixes(pl)
		if err != nil {
			t.Fatal(err)
		}
		cm, err := zone.NewViewMatcherPrefixes(cl)
		if err != nil {
			t.Fatal(err)
		}
		type leaf struct {
			p      netip.Prefix
			pv, cv int
		}
		var leaves []leaf
		enumerateLeaves(pl, cl, func(p netip.Prefix, pv, cv int) { leaves = append(leaves, leaf{p, pv, cv}) })
		// leaves are disjoint
		for i := range leaves {
			for j := i + 1; j < len(leaves); j++ {
				if leaves[i].p.Overlaps(leaves[j].p) {
					t.Fatalf("round %d: leaves %s and %s overlap", round, leaves[i].p, leaves[j].p)
				}
			}
		}
		check := func(a netip.Addr) {
			found := false
			for _, l := range leaves {
				if !l.p.Contains(a) {
					continue
				}
				found = true
				if got := pm.Select(a); got != l.pv {
					t.Fatalf("round %d: %s parent view %d, leaf %s says %d", round, a, got, l.p, l.pv)
				}
				if got := cm.Select(a); got != l.cv {
					t.Fatalf("round %d: %s child view %d, leaf %s says %d", round, a, got, l.p, l.cv)
				}
			}
			if !found {
				t.Fatalf("round %d: %s is in no leaf", round, a)
			}
		}
		for range 300 {
			check(netip.AddrFrom4([4]byte{10, byte(r.IntN(5)), byte(r.IntN(5)), byte(r.IntN(256))}))
			var b [16]byte
			b[0], b[1], b[2], b[3] = 0x20, 0x01, byte(r.IntN(5)), byte(r.IntN(5))
			b[15] = byte(r.IntN(256))
			check(netip.AddrFrom16(b))
		}
		// Every prefix boundary itself, both sides.
		for _, l := range append(pl, cl...) {
			for _, p := range l {
				check(p.Addr())
			}
		}
	}
}

// TestEnumerateLeavesSkipsMappedAddresses: ::ffff:a.b.c.d is looked up as IPv4, so the IPv6 walk
// does not report the mapped range.
func TestEnumerateLeavesSkipsMappedAddresses(t *testing.T) {
	enumerateLeaves(nil, [][]netip.Prefix{mp("10.0.0.0/8")}, func(p netip.Prefix, _, _ int) {
		if p.Addr().Is6() && mappedRange.Overlaps(p) {
			t.Fatalf("leaf %s covers the IPv4-mapped range", p)
		}
	})
}

func TestEnumerateLeavesDefaultsOnly(t *testing.T) {
	got := enumeratePairs(nil, nil)
	if len(got) != 1 || got[pair{0, 0}] == nil || got[pair{0, 0}].count < 2 {
		t.Fatalf("no views: %+v", got)
	}
}

// TestSignWithoutExtraCDSIsUnchanged: a zone outside a split family signs exactly as before the
// family CDS union existed; nil and empty extras change not one record.
func TestSignWithoutExtraCDSIsUnchanged(t *testing.T) {
	in := Input{Origin: "example.test.", Records: basicRecords(t), Keys: testKeys(t), NSEC3: true, Now: t0}
	base, err := Sign(in)
	if err != nil {
		t.Fatal(err)
	}
	for name, extra := range map[string][]*dns.DNSKEY{"nil": nil, "empty": {}} {
		again := in
		again.Cache = base.Cache
		again.ExtraCDS = extra
		out, err := Sign(again)
		if err != nil {
			t.Fatal(err)
		}
		if len(out.Served) != len(base.Served) {
			t.Fatalf("%s: %d records, want %d", name, len(out.Served), len(base.Served))
		}
		for i := range out.Served {
			if out.Served[i].String() != base.Served[i].String() {
				t.Fatalf("%s: record %d differs:\n%s\n%s", name, i, out.Served[i], base.Served[i])
			}
		}
	}
	// Extra keys add CDS and CDNSKEY and nothing else.
	extra := testKeys(t)[0].DNSKEY
	again := in
	again.Cache = base.Cache
	again.ExtraCDS = []*dns.DNSKEY{extra}
	out, err := Sign(again)
	if err != nil {
		t.Fatal(err)
	}
	count := func(rrs []dns.RR, typ uint16) int {
		n := 0
		for _, rr := range rrs {
			if rr.Header().Rrtype == typ {
				n++
			}
		}
		return n
	}
	for _, typ := range []uint16{dns.TypeCDS, dns.TypeCDNSKEY} {
		if count(out.Served, typ) != count(base.Served, typ)+1 {
			t.Fatalf("%s count %d, want %d", dns.TypeToString[typ], count(out.Served, typ), count(base.Served, typ)+1)
		}
	}
	if count(out.Served, dns.TypeDNSKEY) != count(base.Served, dns.TypeDNSKEY) {
		t.Fatal("an extra CDS key was published as DNSKEY")
	}
}
