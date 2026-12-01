package e2e

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/piwi3910/nexora/e2e/harness"
)

func setGlobalAllowlist(t *testing.T, api *harness.API, domains []string) {
	t.Helper()
	var allow struct {
		Revision int64 `json:"revision"`
	}
	api.Must(http.MethodGet, "/allowlist", nil, &allow, http.StatusOK)
	api.Must(http.MethodPut, "/allowlist", map[string]any{"domains": domains, "revision": allow.Revision}, nil, http.StatusOK)
}

// TestAllowlistBeatsCategory covers #68: an allowlisted name is answered although an enabled category
// list matches it, for the global allowlist and a policy group's inline allowlist, for clients with
// and without a group, and the verdict follows allowlist edits without an engine restart.
func TestAllowlistBeatsCategory(t *testing.T) {
	s := startCategoryStack(t, "allow-cat-1", nil)
	s.lists.SetList(t, "hagezi-gambling", "casino.allow.test\n")
	if code, reason := s.api.SetFilterCategory("gambling", true, nil, false); code != http.StatusOK {
		t.Fatalf("enable gambling -> %d %s", code, reason)
	}
	s.api.RefreshCategory("gambling")
	var group struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	s.api.Must(http.MethodPost, "/policy-groups", map[string]any{"name": "allow-grp", "cidrs": []string{"127.0.0.2/32"},
		"category_keys": []string{"gambling"}, "allowlist": []string{"inline.casino.allow.test"}}, &group, http.StatusCreated)
	waitLatestApplied(t, s.api, s.node)

	// Positive path: the category blocks the whole domain for both clients.
	for _, ip := range []string{"127.0.0.1", "127.0.0.2"} {
		s.want(t, ip, "www.casino.allow.test.", "0.0.0.0")
		s.want(t, ip, "global.casino.allow.test.", "0.0.0.0")
	}
	s.want(t, "127.0.0.1", "inline.casino.allow.test.", "0.0.0.0")

	// Global allowlist: wins for the client without a group and for the client in the group.
	setGlobalAllowlist(t, s.api, []string{"global.casino.allow.test"})
	waitLatestApplied(t, s.api, s.node)
	for _, ip := range []string{"127.0.0.1", "127.0.0.2"} {
		s.want(t, ip, "global.casino.allow.test.", unblocked)
		s.want(t, ip, "www.casino.allow.test.", "0.0.0.0")
	}
	// Group inline allowlist: wins for the group's client only.
	s.want(t, "127.0.0.2", "inline.casino.allow.test.", unblocked)
	s.want(t, "127.0.0.1", "inline.casino.allow.test.", "0.0.0.0")

	// The query log attributes both answers to the allowlist.
	since := time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339)
	for _, name := range []string{"global.casino.allow.test", "inline.casino.allow.test"} {
		harness.Eventually(t, 60*time.Second, func() error {
			var page struct {
				Records []attributedRecord `json:"records"`
			}
			s.api.Must(http.MethodGet, "/query-log?from="+url.QueryEscape(since)+"&name="+url.QueryEscape(name), nil, &page, http.StatusOK)
			for _, r := range page.Records {
				if strings.TrimSuffix(r.Name, ".") == name && r.Source == "allowlist" && r.Rule == name {
					return nil
				}
			}
			return fmt.Errorf("no allowlist record for %s: %+v", name, page.Records)
		})
	}

	// The verdict changes with the allowlist, without cache eviction or an engine restart.
	setGlobalAllowlist(t, s.api, []string{})
	waitLatestApplied(t, s.api, s.node)
	for _, ip := range []string{"127.0.0.1", "127.0.0.2"} {
		s.want(t, ip, "global.casino.allow.test.", "0.0.0.0")
	}
}

// TestDisableCategoryEverywhere covers #69: a category that is off blocks nothing for any client,
// including a policy group that selects it; the group keeps its selection and re-enabling the
// category restores exactly the sources that were enabled before.
func TestDisableCategoryEverywhere(t *testing.T) {
	s := startCategoryStack(t, "cat-off-1", nil)
	s.lists.SetList(t, "hagezi-gambling", "casino.off.test\n")
	s.lists.SetList(t, "blp-gambling", "bets.off.test\n")
	if code, reason := s.api.SetFilterCategory("gambling", true, nil, false); code != http.StatusOK {
		t.Fatalf("enable gambling -> %d %s", code, reason)
	}
	s.api.RefreshCategory("gambling")
	s.api.Must(http.MethodPost, "/policy-groups", map[string]any{"name": "off-grp", "cidrs": []string{"127.0.0.2/32"}, "category_keys": []string{"gambling"}}, nil, http.StatusCreated)
	// One source is switched off on its own; it has to stay off across the category toggle.
	if code, reason := s.api.SetFilterCategory("gambling", true, map[string]bool{"blp-gambling": false}, false); code != http.StatusOK {
		t.Fatalf("disable blp-gambling -> %d %s", code, reason)
	}
	waitLatestApplied(t, s.api, s.node)
	for _, ip := range []string{"127.0.0.1", "127.0.0.2"} {
		s.want(t, ip, "casino.off.test.", "0.0.0.0")
		s.want(t, ip, "bets.off.test.", unblocked)
	}

	if code, reason := s.api.SetFilterCategory("gambling", false, nil, false); code != http.StatusOK {
		t.Fatalf("disable gambling -> %d %s", code, reason)
	}
	waitLatestApplied(t, s.api, s.node)
	for _, ip := range []string{"127.0.0.1", "127.0.0.2"} {
		s.want(t, ip, "casino.off.test.", unblocked)
		s.want(t, ip, "bets.off.test.", unblocked)
	}
	// The group keeps its selection; the category reads as disabled.
	var groups []struct {
		Name         string   `json:"name"`
		CategoryKeys []string `json:"category_keys"`
	}
	s.api.Must(http.MethodGet, "/policy-groups", nil, &groups, http.StatusOK)
	if len(groups) != 1 || len(groups[0].CategoryKeys) != 1 || groups[0].CategoryKeys[0] != "gambling" {
		t.Fatalf("group selection after disabling the category: %+v", groups)
	}
	if c := s.api.FilterCategory("gambling"); c.Enabled || c.Mode != "off" {
		t.Fatalf("category reads as %q (enabled=%v), want off", c.Mode, c.Enabled)
	}

	// Groups only: the selecting group gets the category, ungrouped clients do not.
	if code, reason := s.api.SetFilterCategoryMode("gambling", "groups", nil, false); code != http.StatusOK {
		t.Fatalf("gambling -> groups only: %d %s", code, reason)
	}
	waitLatestApplied(t, s.api, s.node)
	s.want(t, "127.0.0.2", "casino.off.test.", "0.0.0.0")
	s.want(t, "127.0.0.2", "bets.off.test.", unblocked)
	s.want(t, "127.0.0.1", "casino.off.test.", unblocked)

	if code, reason := s.api.SetFilterCategory("gambling", true, nil, false); code != http.StatusOK {
		t.Fatalf("re-enable gambling -> %d %s", code, reason)
	}
	waitLatestApplied(t, s.api, s.node)
	for _, ip := range []string{"127.0.0.1", "127.0.0.2"} {
		s.want(t, ip, "casino.off.test.", "0.0.0.0")
		s.want(t, ip, "bets.off.test.", unblocked) // switched off on its own: not silently re-enabled
	}
	for _, src := range s.api.FilterCategory("gambling").Sources {
		if src.Key == "blp-gambling" && src.Enabled {
			t.Fatal("source blp-gambling re-enabled by the category toggle")
		}
		if src.Key == "hagezi-gambling" && !src.Enabled {
			t.Fatal("source hagezi-gambling lost its enabled state across the category toggle")
		}
	}
}
