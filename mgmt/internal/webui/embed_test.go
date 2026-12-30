package webui

import (
	"strings"
	"testing"
)

func TestRebase(t *testing.T) {
	const index = `<meta name="nexora-base" content="" /><script src="./theme.js"></script><link href="./assets/a.css">`
	for base, want := range map[string]string{
		"":            `<meta name="nexora-base" content="" /><script src="/theme.js"></script><link href="/assets/a.css">`,
		"/dns-filter": `<meta name="nexora-base" content="/dns-filter" /><script src="/dns-filter/theme.js"></script><link href="/dns-filter/assets/a.css">`,
	} {
		if got := string(rebase([]byte(index), base)); got != want {
			t.Errorf("base %q: %s", base, got)
		}
	}
}

// The source index.html must keep the markers rebase replaces.
func TestIndexHasBaseMarker(t *testing.T) {
	index, err := dist.ReadFile("dist/index.html")
	if err != nil || !strings.Contains(string(index), `id="root"`) {
		t.Skip("placeholder GUI")
	}
	if s := string(index); !strings.Contains(s, `name="nexora-base" content=""`) || !strings.Contains(s, `="./assets/`) || strings.Contains(s, `="/`) {
		t.Fatalf("index.html cannot be moved below a path:\n%s", s)
	}
}
