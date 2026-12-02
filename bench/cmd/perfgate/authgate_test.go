package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func authRound(t *testing.T, def, v2, v32 float64) AuthResult {
	t.Helper()
	raw := fmt.Sprintf(`{"rounds":15,"queries":1,"median_ns":{"default_only":%v,"views_2":%v,"views_32x128":%v}}`, def, v2, v32)
	var r AuthResult
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestCompareAuth(t *testing.T) {
	base := []AuthResult{authRound(t, 100, 105, 150), authRound(t, 102, 106, 152), authRound(t, 98, 104, 148)}

	v, err := CompareAuth(base, []AuthResult{authRound(t, 103, 105, 300), authRound(t, 105, 106, 300), authRound(t, 101, 104, 300)}, 0.05)
	if err != nil || !v.Pass {
		t.Fatalf("3%% slower default_only must pass, whatever 32x128 does: %+v %v", v, err)
	}
	if got := v.Configs[2].Ratio; got < 1.9 || v.Configs[2].Gated {
		t.Fatalf("32x128 ratio %v must be reported, not gated", got)
	}

	v, _ = CompareAuth(base, []AuthResult{authRound(t, 107, 105, 150), authRound(t, 109, 106, 152), authRound(t, 104, 104, 148)}, 0.05)
	if v.Pass || len(v.Reasons) != 1 || !strings.Contains(v.Reasons[0], "default_only") {
		t.Fatalf("6%% slower default_only must fail: %+v", v)
	}

	// Exactly at the limit passes.
	v, _ = CompareAuth(base, []AuthResult{authRound(t, 105, 105, 150), authRound(t, 107.1, 106, 152), authRound(t, 102.9, 104, 148)}, 0.05)
	if !v.Pass {
		t.Fatalf("exactly +5%% must pass: %+v", v)
	}

	// One noisy round does not decide: the median ratio does.
	v, _ = CompareAuth(base, []AuthResult{authRound(t, 200, 105, 150), authRound(t, 102, 106, 152), authRound(t, 98, 104, 148)}, 0.05)
	if !v.Pass || v.Configs[0].Max < 1.9 {
		t.Fatalf("single outlier round: pass=%v max=%v", v.Pass, v.Configs[0].Max)
	}

	if v, _ = CompareAuth(base, base, 0.05); !v.Pass || v.Configs[0].Ratio != 1 {
		t.Fatalf("identical runs: %+v", v)
	}
}

func TestCompareAuthErrors(t *testing.T) {
	base := []AuthResult{authRound(t, 100, 100, 100), authRound(t, 100, 100, 100)}
	if _, err := CompareAuth(nil, nil, 0.05); err == nil {
		t.Fatal("no rounds must be an error")
	}
	if _, err := CompareAuth(base, base[:1], 0.05); err == nil {
		t.Fatal("unequal round counts must be an error")
	}
	if _, err := CompareAuth(base, []AuthResult{authRound(t, 100, 100, 100), authRound(t, 0, 100, 100)}, 0.05); err == nil {
		t.Fatal("a missing time must be an error")
	}
}

func TestAuthMarkdown(t *testing.T) {
	base := []AuthResult{authRound(t, 100, 100, 100)}
	v, _ := CompareAuth(base, []AuthResult{authRound(t, 110, 100, 130)}, 0.05)
	md := v.Markdown(0.05, false)
	if !strings.Contains(md, "FAIL") || !strings.Contains(md, "views_32x128") || !strings.Contains(md, "reported") {
		t.Fatalf("summary:\n%s", md)
	}
	aa := v.Markdown(0.05, true)
	if !strings.Contains(aa, "A/A calibration") || strings.Contains(aa, "Gate (") {
		t.Fatalf("A/A summary:\n%s", aa)
	}
}
