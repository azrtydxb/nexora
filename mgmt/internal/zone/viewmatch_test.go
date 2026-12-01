package zone_test

import (
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"testing"

	"github.com/piwi3910/nexora/mgmt/internal/zone"
)

type vmQuery struct {
	IP   string `json:"ip"`
	View int    `json:"view"`
}

// inlineMatchVectors is a small self-contained set so the matcher is exercised even while the
// shared file is absent. The shared file has the same shape: views[i] is view i+1, view 0 is the
// default.
var inlineMatchVectors = []struct {
	name    string
	views   [][]string
	queries []vmQuery
}{
	{"default_only", nil, []vmQuery{{"10.0.0.1", 0}, {"2001:db8::1", 0}, {"::ffff:10.0.0.1", 0}}},
	{"nested", [][]string{{"10.0.0.0/8", "10.1.2.128/25"}, {"10.1.0.0/16"}, {"10.1.2.0/24"}}, []vmQuery{
		{"10.0.0.0", 1}, {"10.1.0.0", 2}, {"10.1.2.0", 3}, {"10.1.2.127", 3}, {"10.1.2.128", 1},
		{"10.1.3.0", 2}, {"11.0.0.0", 0}, {"9.255.255.255", 0},
	}},
	{"mapped_clients", [][]string{{"10.0.0.0/8"}, {"10.1.0.0/16"}}, []vmQuery{
		{"::ffff:10.0.0.1", 1}, {"::ffff:10.1.0.1", 2}, {"::ffff:11.0.0.1", 0},
	}},
	{"v6_overlap", [][]string{{"2001:db8::/32"}, {"2001:db8:1::/48"}, {"2001:db8:1:2::/64"}}, []vmQuery{
		{"2001:db8::1", 1}, {"2001:db8:1::1", 2}, {"2001:db8:1:2::1", 3}, {"2001:db9::1", 0}, {"10.0.0.1", 0},
	}},
	{"slash_zero_is_per_family", [][]string{{"0.0.0.0/0"}, {"::/0"}}, []vmQuery{
		{"1.2.3.4", 1}, {"255.255.255.255", 1}, {"2001:db8::1", 2}, {"::ffff:1.2.3.4", 1},
	}},
	{"host_bits_masked", [][]string{{"10.9.9.9/8"}}, []vmQuery{{"10.0.0.1", 1}, {"11.0.0.1", 0}}},
}

var inlineMatchErrors = []struct {
	name  string
	views [][]string
	kind  string
}{
	{"mapped_prefix", [][]string{{"::ffff:10.0.0.0/104"}}, "mapped_v6"},
	{"mapped_block", [][]string{{"::ffff:0:0/96"}}, "mapped_v6"},
	{"equal_prefix", [][]string{{"10.0.0.0/8"}, {"10.0.0.0/8"}}, "duplicate_prefix"},
	{"equal_after_masking", [][]string{{"10.0.0.0/8"}, {"10.9.9.9/8"}}, "duplicate_prefix"},
	{"empty_view", [][]string{{"10.0.0.0/8"}, {}}, "empty_view"},
	{"invalid", [][]string{{"10.0.0.0/33"}}, "invalid_cidr"},
	{"not_a_cidr", [][]string{{"nonsense"}}, "invalid_cidr"},
}

func runVectors(t *testing.T, views [][]string, queries []vmQuery) {
	t.Helper()
	m, err := zone.NewViewMatcher(views)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range queries {
		ip, err := netip.ParseAddr(q.IP)
		if err != nil {
			t.Fatal(err)
		}
		if got := m.Select(ip); got != q.View {
			t.Errorf("select(%s) = %d, want %d", q.IP, got, q.View)
		}
	}
}

func matchErrKind(err error) string {
	var me *zone.ViewMatchError
	if errors.As(err, &me) {
		return me.Kind
	}
	return "<" + err.Error() + ">"
}

func TestViewMatcherInlineVectors(t *testing.T) {
	for _, c := range inlineMatchVectors {
		t.Run(c.name, func(t *testing.T) { runVectors(t, c.views, c.queries) })
	}
	for _, c := range inlineMatchErrors {
		t.Run("error_"+c.name, func(t *testing.T) {
			_, err := zone.NewViewMatcher(c.views)
			if err == nil || matchErrKind(err) != c.kind {
				t.Fatalf("error = %v, want kind %s", err, c.kind)
			}
		})
	}
}

func TestViewMatcherLimits(t *testing.T) {
	var views [][]string
	for i := 1; i <= zone.MaxNamedViews; i++ {
		views = append(views, []string{netip.PrefixFrom(netip.AddrFrom4([4]byte{0, byte(i), 0, 0}), 16).String()})
	}
	if _, err := zone.NewViewMatcher(views); err != nil {
		t.Fatalf("31 views: %v", err)
	}
	views = append(views, []string{"0.200.0.0/16"})
	if _, err := zone.NewViewMatcher(views); matchErrKind(err) != "too_many_views" {
		t.Fatalf("32 views: %v", err)
	}
	var cidrs []string
	for i := 0; i < zone.MaxCIDRsPerView+1; i++ {
		cidrs = append(cidrs, netip.PrefixFrom(netip.AddrFrom4([4]byte{0, byte(i), 0, 0}), 16).String())
	}
	if _, err := zone.NewViewMatcher([][]string{cidrs[:zone.MaxCIDRsPerView]}); err != nil {
		t.Fatalf("128 cidrs: %v", err)
	}
	if _, err := zone.NewViewMatcher([][]string{cidrs}); matchErrKind(err) != "too_many_cidrs" {
		t.Fatalf("129 cidrs: %v", err)
	}
}

// repoRoot finds the directory holding go.mod above the test's working directory.
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above the working directory")
		}
		dir = parent
	}
}

// TestViewMatcherSharedVectors runs testdata/viewmatch/vectors.json, the file the Rust matcher
// also loads. While the file is absent the shared part is reported as pending (see the log); a
// file that exists but does not parse fails the test.
func TestViewMatcherSharedVectors(t *testing.T) {
	path := filepath.Join(repoRoot(t), "testdata", "viewmatch", "vectors.json")
	raw, err := os.ReadFile(path) //nolint:gosec // fixed fixture path under the repository
	if errors.Is(err, os.ErrNotExist) {
		t.Logf("PENDING: shared vectors %s not present; only the inline vectors ran", path)
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Cases []struct {
			Name    string     `json:"name"`
			Views   [][]string `json:"views"`
			Queries []vmQuery  `json:"queries"`
		} `json:"cases"`
		Errors []struct {
			Name  string     `json:"name"`
			Views [][]string `json:"views"`
			Error string     `json:"error"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("%s exists but does not parse: %v", path, err)
	}
	if len(doc.Cases) == 0 || len(doc.Errors) == 0 {
		t.Fatalf("%s has %d cases and %d error cases; expected both", path, len(doc.Cases), len(doc.Errors))
	}
	checked := 0
	for _, c := range doc.Cases {
		t.Run(c.Name, func(t *testing.T) { runVectors(t, c.Views, c.Queries) })
		checked += len(c.Queries)
	}
	for _, c := range doc.Errors {
		t.Run("error_"+c.Name, func(t *testing.T) {
			_, err := zone.NewViewMatcher(c.Views)
			if err == nil || matchErrKind(err) != c.Error {
				t.Fatalf("error = %v, want kind %s", err, c.Error)
			}
		})
	}
	t.Logf("shared vectors: %d cases, %d queries, %d error cases", len(doc.Cases), checked, len(doc.Errors))
}
