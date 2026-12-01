package snapshot_test

import (
	"net/netip"
	"slices"
	"testing"

	"github.com/google/uuid"
	controlv1 "github.com/piwi3910/nexora/gen/go/nexora/control/v1"
	"github.com/piwi3910/nexora/mgmt/internal/snapshot"
	"github.com/piwi3910/nexora/mgmt/internal/store"
)

func TestBuildPolicySection(t *testing.T) {
	groupOnly := uuid.MustParse("22222222-2222-2222-2222-222222222222")
	unfetched := uuid.MustParse("44444444-4444-4444-4444-444444444444")
	lists := []snapshot.PolicyList{{ID: groupOnly, Ref: &controlv1.BlobRef{Sha256: "ab12", Size: 42, Name: "ads"}, Position: snapshot.CustomListPosition}}
	kidsID := uuid.MustParse("33333333-3333-3333-3333-333333333333")
	kids := store.PolicyGroup{
		ID: kidsID, Name: "kids",
		CIDRs:         []netip.Prefix{netip.MustParsePrefix("192.168.50.0/24")},
		FilterListIDs: []uuid.UUID{groupOnly, unfetched},
		Allowlist:     []string{"school.example"},
		SafeSearch:    store.SafeSearch{Google: true, YouTube: "strict"},
	}
	rewrites := []store.Rewrite{
		{Name: "nas.home.test", Type: "A", Value: "192.168.1.50", TTL: 120},
		{GroupID: &kidsID, Name: "www.google.com", Type: "A", Value: "192.0.2.99", TTL: 60},
	}
	sec := snapshot.BuildPolicySection([]store.PolicyGroup{kids}, lists, rewrites, store.SafeSearch{Bing: true, YouTube: "moderate"})

	if bl := sec.Groups[0].Blocklists; len(bl) != 1 || bl[0].Sha256 != "ab12" || bl[0].Size != 42 {
		t.Fatalf("group blocklists = %v (a list without a fetched blob is skipped)", bl)
	}
	wantGlobal := []string{"custom:global", snapshot.SafeSearchBing, snapshot.SafeSearchYouTubeModerate}
	if !equal(sec.GlobalRewriteSetIDs, wantGlobal) {
		t.Fatalf("global sets = %v, want %v", sec.GlobalRewriteSetIDs, wantGlobal)
	}
	g := sec.Groups[0]
	wantGroup := []string{"custom:group:" + kidsID.String(), snapshot.SafeSearchGoogle, snapshot.SafeSearchYouTubeStrict}
	if g.Id != kidsID.String() || !equal(g.Cidrs, []string{"192.168.50.0/24"}) || !equal(g.RewriteSetIds, wantGroup) || !equal(g.Allowlist, []string{"school.example"}) {
		t.Fatalf("group = %v", g)
	}
	ids := map[string]*controlv1.RewriteSet{}
	for _, s := range sec.RewriteSets {
		if ids[s.Id] != nil {
			t.Fatalf("duplicate set %s", s.Id)
		}
		ids[s.Id] = s
	}
	if len(ids) != 6 {
		t.Fatalf("sets = %d, want 6 (2 custom + google, bing, youtube strict, youtube moderate)", len(ids))
	}
	google := ids[snapshot.SafeSearchGoogle]
	found := false
	for _, r := range google.Rules {
		if r.Name == "www.google.co.uk" && r.Type == controlv1.RewriteType_REWRITE_TYPE_CNAME && r.Value == "forcesafesearch.google.com" {
			found = true
		}
	}
	if !found {
		t.Fatalf("google set lacks www.google.co.uk -> forcesafesearch.google.com")
	}
	if ids[snapshot.SafeSearchYouTubeStrict].Rules[0].Value != "restrict.youtube.com" {
		t.Fatalf("youtube strict target = %s", ids[snapshot.SafeSearchYouTubeStrict].Rules[0].Value)
	}
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// A group blocks the enabled catalog lists of its categories while the category is in mode groups or
// everyone, never while it is off; the selection stays, and an individually disabled source stays out
// when the category returns (#69).
func TestBuildPolicySectionCategoryModes(t *testing.T) {
	ref := func(n string) *controlv1.BlobRef { return &controlv1.BlobRef{Sha256: n, Size: 1, Name: n} }
	on, off, srcOff, custom := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	lists := func(mode string) []snapshot.PolicyList {
		return []snapshot.PolicyList{
			{ID: on, Ref: ref("on"), CategoryKey: "gambling", Position: 1, Enabled: true, Managed: true, CategoryMode: mode},
			{ID: srcOff, Ref: ref("srcoff"), CategoryKey: "gambling", Position: 2, Enabled: false, Managed: true, CategoryMode: mode},
			{ID: off, Ref: ref("other"), CategoryKey: "adult", Position: 3, Enabled: true, Managed: true, CategoryMode: store.CategoryOff},
			{ID: custom, Ref: ref("custom"), Position: snapshot.CustomListPosition},
		}
	}
	g := store.PolicyGroup{ID: uuid.New(), Name: "g", CategoryKeys: []string{"gambling", "adult"}, FilterListIDs: []uuid.UUID{custom, off}}
	g.Allowlist = []string{"ok.casino.test"}
	sec := snapshot.BuildPolicySection([]store.PolicyGroup{g}, lists(store.CategoryEveryone), nil, store.SafeSearch{})
	if pg := sec.Groups[0]; len(pg.BlocklistRefs) == 0 || !slices.Equal(pg.Allowlist, g.Allowlist) {
		t.Fatalf("the group's inline allowlist must ride with its category lists: %v", pg)
	}
	names := func(mode string) []string {
		var out []string
		for _, r := range snapshot.BuildPolicySection([]store.PolicyGroup{g}, lists(mode), nil, store.SafeSearch{}).Groups[0].BlocklistRefs {
			out = append(out, r.Blob.Name)
		}
		return out
	}
	if got, want := names(store.CategoryOff), []string{"custom"}; !slices.Equal(got, want) {
		t.Fatalf("category off: group lists = %v, want %v (catalog lists absent, own list kept)", got, want)
	}
	for _, mode := range []string{store.CategoryGroups, store.CategoryEveryone} {
		if got, want := names(mode), []string{"on", "custom"}; !slices.Equal(got, want) {
			t.Fatalf("category %s: group lists = %v, want %v (only the enabled source returns)", mode, got, want)
		}
	}
}
