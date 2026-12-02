package zone

import (
	"fmt"
	"net/netip"
)

// Limits of a zone family (spec S-12); the database enforces the same numbers.
const (
	// MaxNamedViews is the number of named views of a family (32 views including the default).
	MaxNamedViews = 31
	// MaxCIDRsPerView is the number of client prefixes of one named view.
	MaxCIDRsPerView = 128
)

// ViewMatchError is a matcher definition the engine would reject. Kind is the stable identifier
// shared with the Rust matcher and testdata/viewmatch/vectors.json.
type ViewMatchError struct {
	Kind   string // mapped_v6, duplicate_prefix, empty_view, invalid_cidr, too_many_views, too_many_cidrs
	Detail string
}

func (e *ViewMatchError) Error() string { return e.Kind + ": " + e.Detail }

// ViewMatcher is the management-side twin of the engine's view selector (engine
// authoritative/viewmatch.rs). It exists for source preview and for rechecking a selection inside
// a mutation; it favours obvious correctness over speed (a linear longest-prefix scan).
//
// View 0 is the default view; named view i (1-based) owns the prefixes of views[i-1]. Selection is
// longest prefix per address family and an IPv4-mapped IPv6 client is canonicalised to IPv4.
type ViewMatcher struct {
	entries []matchEntry
	named   int
}

type matchEntry struct {
	prefix netip.Prefix
	view   int
}

// NewViewMatcher builds a matcher from CIDR strings, one list per named view. Host bits are
// masked, so 10.9.9.9/8 is 10.0.0.0/8. The same prefix repeated inside one view is accepted; in
// two views it is a duplicate_prefix error.
func NewViewMatcher(views [][]string) (*ViewMatcher, error) {
	parsed := make([][]netip.Prefix, len(views))
	for i, cidrs := range views {
		for _, c := range cidrs {
			p, err := netip.ParsePrefix(c)
			if err != nil {
				return nil, &ViewMatchError{Kind: "invalid_cidr", Detail: fmt.Sprintf("%q is not a CIDR", c)}
			}
			parsed[i] = append(parsed[i], p)
		}
	}
	return NewViewMatcherPrefixes(parsed)
}

// NewViewMatcherPrefixes is NewViewMatcher for parsed prefixes.
func NewViewMatcherPrefixes(views [][]netip.Prefix) (*ViewMatcher, error) {
	if len(views) > MaxNamedViews {
		return nil, &ViewMatchError{Kind: "too_many_views", Detail: fmt.Sprintf("%d named views, at most %d are allowed", len(views), MaxNamedViews)}
	}
	m := &ViewMatcher{named: len(views)}
	owner := map[netip.Prefix]int{}
	for i, cidrs := range views {
		view := i + 1
		if len(cidrs) == 0 {
			return nil, &ViewMatchError{Kind: "empty_view", Detail: fmt.Sprintf("view %d has no client CIDR", view)}
		}
		if len(cidrs) > MaxCIDRsPerView {
			return nil, &ViewMatchError{Kind: "too_many_cidrs", Detail: fmt.Sprintf("view %d has %d client CIDRs, at most %d are allowed", view, len(cidrs), MaxCIDRsPerView)}
		}
		for _, p := range cidrs {
			if !p.IsValid() {
				return nil, &ViewMatchError{Kind: "invalid_cidr", Detail: "invalid prefix"}
			}
			p = p.Masked()
			if isMappedPrefix(p) {
				return nil, &ViewMatchError{Kind: "mapped_v6", Detail: fmt.Sprintf("%s is an IPv4-mapped IPv6 prefix; use IPv4 notation", p)}
			}
			if first, ok := owner[p]; ok {
				if first != view {
					return nil, &ViewMatchError{Kind: "duplicate_prefix", Detail: fmt.Sprintf("%s is assigned to views %d and %d", p, first, view)}
				}
				continue
			}
			owner[p] = view
			m.entries = append(m.entries, matchEntry{prefix: p, view: view})
		}
	}
	return m, nil
}

// isMappedPrefix reports whether p (masked) lies inside ::ffff:0:0/96.
func isMappedPrefix(p netip.Prefix) bool {
	return p.Addr().Is4In6() && p.Bits() >= 96
}

// NamedViews is the number of named views.
func (m *ViewMatcher) NamedViews() int { return m.named }

// Select returns the view index for a client address: 0 (default) or 1..NamedViews. An
// IPv4-mapped IPv6 address is looked up as IPv4; an invalid address selects nothing special and
// returns 0, so callers must reject invalid sources themselves (the engine fails closed).
func (m *ViewMatcher) Select(ip netip.Addr) int {
	view, _ := m.Match(ip)
	return view
}

// Match is Select that also returns the winning prefix (the zero Prefix for the default view).
func (m *ViewMatcher) Match(ip netip.Addr) (int, netip.Prefix) {
	ip = ip.Unmap().WithZone("")
	best, bestView := -1, 0
	var bestPrefix netip.Prefix
	for _, e := range m.entries {
		if e.prefix.Addr().Is4() != ip.Is4() || !e.prefix.Contains(ip) {
			continue
		}
		if e.prefix.Bits() > best {
			best, bestView, bestPrefix = e.prefix.Bits(), e.view, e.prefix
		}
	}
	return bestView, bestPrefix
}
