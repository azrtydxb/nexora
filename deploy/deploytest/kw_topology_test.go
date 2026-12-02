package deploytest

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The default kw topology is the four-engine paired layout (values-kw.yaml plus values-pairs.yaml).
// The two-engine topology (values-kw.yaml alone, one engine per DNS VIP) is an explicit --two-engine opt-in.

func kindsNamed(docs []obj, kind string) map[string]obj {
	out := map[string]obj{}
	for _, d := range docs {
		if d["kind"] == kind {
			out[d.path("metadata", "name").(string)] = d
		}
	}
	return out
}

func TestKwTwoEngineValuesRender(t *testing.T) {
	docs := render(t, "-f", "../kw/values-kw.yaml", "--api-versions", "monitoring.coreos.com/v1", "--set", "image.tag=sha-0000000")
	daemonSets := kindsNamed(docs, "DaemonSet")
	if len(daemonSets) != 2 || daemonSets["nexora-engine-a"] == nil || daemonSets["nexora-engine-b"] == nil {
		t.Fatalf("default topology DaemonSets = %d, want exactly nexora-engine-a and nexora-engine-b", len(daemonSets))
	}
	for _, name := range []string{"nexora-engine-a", "nexora-engine-b"} {
		ds := daemonSets[name]
		if got := ds.path("spec", "updateStrategy", "type"); got != "RollingUpdate" {
			t.Errorf("%s update strategy = %v, want RollingUpdate", name, got)
		}
		if surge := ds.path("spec", "updateStrategy", "rollingUpdate", "maxSurge"); surge != 1 {
			t.Errorf("%s maxSurge = %v, want 1 (zero-downtime engine updates)", name, surge)
		}
	}
	for _, d := range docs {
		if d["kind"] == "PodDisruptionBudget" && d.path("spec", "selector", "matchLabels", "nexora.io/failover-pair") != nil {
			t.Errorf("default topology renders a failover-pair budget: %v", d.path("metadata", "name"))
		}
	}
	for name, want := range map[string]struct{ instance, ip string }{
		"nexora-dns":   {"a", "192.168.10.136"},
		"nexora-dns-2": {"b", "192.168.10.139"},
	} {
		svc := find(t, docs, "Service", name)
		if svc.path("spec", "selector", "nexora.io/engine-instance") != want.instance || svc.path("spec", "selector", "nexora.io/failover-pair") != nil || svc.path("spec", "loadBalancerIP") != want.ip {
			t.Errorf("%s does not select engine %s at %s: %v", name, want.instance, want.ip, svc.path("spec"))
		}
	}
}

// Moving the release from four engines to two must not be refused by the chart: nothing may pin the
// retired c/d DaemonSets or the pair budgets with a helm resource policy or hook, or Helm cannot prune them.
func TestKwTransitionIsNotPinnedByTheChart(t *testing.T) {
	entries, err := os.ReadDir("../helm/nexora/templates")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		b, err := os.ReadFile(filepath.Join("../helm/nexora/templates", entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for _, pin := range []string{"helm.sh/resource-policy", "helm.sh/hook"} {
			if bytes.Contains(b, []byte(pin)) {
				t.Errorf("%s uses %s; Helm could keep the retired engines during the 4-to-2 transition", entry.Name(), pin)
			}
		}
	}
	// The paired render still produces the four members the transition retires.
	paired := render(t, "-f", "../kw/values-kw.yaml", "-f", "../kw/values-pairs.yaml", "--api-versions", "monitoring.coreos.com/v1", "--set", "image.tag=sha-0000000")
	if got := len(kindsNamed(paired, "DaemonSet")); got != 4 {
		t.Fatalf("paired render has %d DaemonSets, want the four retired members", got)
	}
}

// stubRoot is a repository-shaped temporary root whose external commands are recorded stubs
// (on PATH, ahead of the real tools). The kw scripts run for real; nothing reaches a cluster.
type stubRoot struct {
	root, bin, log string
}

// newStubRoot copies one script into the root and writes the stubs. A stub named "bin/x" goes
// on PATH; any other name is a sibling script under scripts/. makeStubs receives the call log path.
func newStubRoot(t *testing.T, script string, makeStubs func(log string) map[string]string) stubRoot {
	t.Helper()
	s := stubRoot{root: t.TempDir()}
	s.bin = filepath.Join(s.root, "bin")
	s.log = filepath.Join(s.root, "calls.log")
	for _, dir := range []string{"scripts", "deploy/kw", "deploy/clickhouse", "bin"} {
		if err := os.MkdirAll(filepath.Join(s.root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	source, err := os.ReadFile(filepath.Join("../../scripts", script))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.root, "scripts", script), source, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range makeStubs(s.log) {
		target := filepath.Join(s.root, "scripts", name)
		if strings.HasPrefix(name, "bin/") {
			target = filepath.Join(s.root, name)
		}
		if err := os.WriteFile(target, []byte("#!/usr/bin/env bash\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, empty := range []string{"deploy/clickhouse/querylog.sql", "deploy/kw/opensearch-querylog-template.json"} {
		if err := os.WriteFile(filepath.Join(s.root, empty), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// run executes a script from the stub root with the stub directory first on PATH.
func (s stubRoot) run(t *testing.T, extraEnv []string, script string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("bash", append([]string{filepath.Join(s.root, "scripts", script)}, args...)...)
	cmd.Dir = s.root
	cmd.Env = append([]string{"PATH=" + s.bin + string(os.PathListSeparator) + os.Getenv("PATH"), "NEXORA_KW_CONTEXT=kw"}, extraEnv...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (s stubRoot) calls(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(s.log)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

// supportStubs answers the support phase: every helm call is recorded and returns the committed
// golden render the chart would produce for its values (two-engine, or the paired overlay).
func supportStubs(t *testing.T, log string, san string) map[string]string {
	t.Helper()
	twoEngine, err := filepath.Abs("testdata/kw-render.golden.yaml")
	if err != nil {
		t.Fatal(err)
	}
	paired, err := filepath.Abs("testdata/kw-pairs-render.golden.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{
		"bin/helm": `echo "helm $*" >> "` + log + `"
case "$*" in *values-pairs.yaml*) cat "` + paired + `" ;; *) cat "` + twoEngine + `" ;; esac
`,
		"bin/kubectl": `case "$*" in
*"nexora-dns-tls"*) echo "Y2VydA==" ;;
*"nexora-clickhouse"*"-o name"*) echo "secret/nexora-clickhouse" ;;
*" exec "*) cat >/dev/null ;;
esac
echo "kubectl $*" >> "` + log + `"
exit 0
`,
		"bin/openssl": "cat >/dev/null\nprintf '%s\\n' 'X509v3 Subject Alternative Name:' '    " + san + "'\n",
		"bin/shasum":  "echo '0000000000000000000000000000000000000000000000000000000000000000  x'\n",
		"kw-guard.sh": "exit 0\n",
	}
}

const sanBothVIPs = "DNS:dns.nexora.kw.watteel.lab, IP Address:192.168.10.136, IP Address:192.168.10.139"

// The support phase renders the release's Service SANs. The paired default adds the pair
// overlay; the explicit two-engine path renders with values-kw.yaml alone.
func TestKwDeploySupportPhaseRendersTheSelectedTopology(t *testing.T) {
	for _, tc := range []struct {
		name      string
		flags     []string
		wantPairs bool
	}{
		{"paired default", nil, true},
		{"paired explicit", []string{"--paired"}, true},
		{"two-engine opt-in", []string{"--two-engine"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStubRoot(t, "kw-deploy.sh", func(log string) map[string]string { return supportStubs(t, log, sanBothVIPs) })
			args := append([]string{"scripts/kw-deploy.sh"}, tc.flags...)
			args = append(args, "--skip-build", "--tag", "sha-1234567")
			if out, err := s.run(t, []string{"NEXORA_KW_DEPLOY_PHASE=support"}, "kw-deploy.sh", args[1:]...); err != nil {
				t.Fatalf("support phase failed: %v\n%s", err, out)
			}
			var helmCalls []string
			for _, line := range strings.Split(s.calls(t), "\n") {
				if strings.HasPrefix(line, "helm ") {
					helmCalls = append(helmCalls, line)
				}
			}
			if len(helmCalls) != 1 {
				t.Fatalf("helm called %d times, want one SAN render: %v", len(helmCalls), helmCalls)
			}
			hasPairs := strings.Contains(helmCalls[0], "values-pairs.yaml")
			if !strings.Contains(helmCalls[0], "values-kw.yaml") || hasPairs != tc.wantPairs {
				t.Fatalf("helm render %q; pair overlay present = %v, want %v", helmCalls[0], hasPairs, tc.wantPairs)
			}
		})
	}
}

func TestKwDeploySupportPhaseChecksTheSANOfBothVIPs(t *testing.T) {
	s := newStubRoot(t, "kw-deploy.sh", func(log string) map[string]string {
		return supportStubs(t, log, "DNS:dns.nexora.kw.watteel.lab, IP Address:192.168.10.136")
	})
	out, err := s.run(t, []string{"NEXORA_KW_DEPLOY_PHASE=support"}, "kw-deploy.sh", "--skip-build", "--tag", "sha-1234567")
	if err == nil || !strings.Contains(out, "lacks required SAN 192.168.10.139") {
		t.Fatalf("two-engine support accepted a certificate without the .139 SAN: err=%v\n%s", err, out)
	}
}

// kw-acceptance.sh defaults to four scheduled engines and requires two only with --two-engine.
func TestKwAcceptanceDefaultsToPaired(t *testing.T) {
	run := func(t *testing.T, scheduled string, args ...string) (string, string, error) {
		t.Helper()
		s := newStubRoot(t, "kw-acceptance.sh", func(log string) map[string]string {
			return map[string]string{
				"kw-preflight.sh": `echo "preflight $*" >> "` + log + `"` + "\n",
				"dev-exec.sh":     `echo "devexec $*" >> "` + log + `"` + "\n",
				"bin/kubectl": `case "$*" in
*" daemonsets "*) printf '` + scheduled + `' ;;
*" pods "*) echo 10.0.0.5 ;;
*" exec "*) cat >/dev/null ;;
*) echo "Y2E=" ;;
esac
exit 0
`,
			}
		})
		out, err := s.run(t, []string{"NEXORA_KW_EXPECTED_ENGINES=[]"}, "kw-acceptance.sh", args...)
		return out, s.calls(t), err
	}
	t.Run("default expects four engines", func(t *testing.T) {
		out, calls, err := run(t, `1\n1\n1\n1\n`, "TestKwSmoke")
		if err != nil {
			t.Fatalf("paired acceptance failed: %v\n%s", err, out)
		}
		if !strings.Contains(calls, "preflight --topology paired") || !strings.Contains(calls, "NEXORA_KW_ENGINES=4") || !strings.Contains(calls, "-run TestKwSmoke") {
			t.Fatalf("calls = %s", calls)
		}
	})
	t.Run("default rejects two engines", func(t *testing.T) {
		out, _, err := run(t, `1\n1\n`)
		if err == nil || !strings.Contains(out, "paired acceptance requires 4 scheduled engines") {
			t.Fatalf("two engines accepted by default: err=%v\n%s", err, out)
		}
	})
	t.Run("two-engine opt-in expects two engines", func(t *testing.T) {
		out, calls, err := run(t, `1\n1\n`, "--two-engine")
		if err != nil {
			t.Fatalf("two-engine acceptance failed: %v\n%s", err, out)
		}
		if !strings.Contains(calls, "preflight --topology two-engine") || !strings.Contains(calls, "NEXORA_KW_ENGINES=2") {
			t.Fatalf("calls = %s", calls)
		}
	})
}
