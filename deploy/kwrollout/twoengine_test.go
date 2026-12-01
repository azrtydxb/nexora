package kwrollout

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const twoEngineImage = "ant.kw.watteel.lab/oci-hosted/azrtydxb/nexora-engine:sha-1234567"

func renderChart(t *testing.T, extra ...string) []byte {
	t.Helper()
	args := append([]string{"template", "nexora", "../helm/nexora", "-n", "nexora", "--set-string", "image.tag=sha-1234567", "--api-versions", "monitoring.coreos.com/v1", "--api-versions", "postgresql.cnpg.io/v1"}, extra...)
	out, err := exec.Command("helm", args...).Output() // #nosec G204 -- fixed helm binary; test-controlled arguments
	if err != nil {
		t.Fatalf("helm template %v: %v", extra, err)
	}
	return out
}

func TestTopologyMembership(t *testing.T) {
	two := TopologyTwoEngine.Members()
	if want := []Member{{Workload: "nexora-engine-a", Node: "master-12"}, {Workload: "nexora-engine-b", Node: "master-13"}}; !reflect.DeepEqual(two, want) {
		t.Fatalf("two-engine members = %v", two)
	}
	if got := TopologyTwoEngine.Nodes(); !reflect.DeepEqual(got, []string{"master-12", "master-13"}) {
		t.Fatalf("two-engine nodes = %v", got)
	}
	if got := TopologyPaired.Nodes(); !reflect.DeepEqual(got, []string{"master-11", "master-12", "master-13"}) {
		t.Fatalf("paired nodes = %v", got)
	}
	if got := len(TopologyPaired.Members()); got != 4 {
		t.Fatalf("paired members = %d", got)
	}
	// Both topologies serve the same two client addresses.
	for _, topology := range []Topology{TopologyTwoEngine, TopologyPaired} {
		var addresses []string
		for _, vip := range topology.VIPs() {
			addresses = append(addresses, vip.Address)
		}
		if !reflect.DeepEqual(addresses, []string{"192.168.10.136", "192.168.10.139"}) {
			t.Fatalf("%s addresses = %v", topology, addresses)
		}
	}
	if _, err := ParseTopology("four"); err == nil {
		t.Fatal("unknown topology accepted")
	}
	if got, err := ParseTopology("two-engine"); err != nil || got != TopologyTwoEngine {
		t.Fatalf("ParseTopology = %v, %v", got, err)
	}
}

func TestTwoEngineRenderValidation(t *testing.T) {
	golden := renderChart(t, "-f", "../kw/values-kw.yaml")
	if err := validateTwoEngineRender(golden, twoEngineImage); err != nil {
		t.Fatalf("two-engine render rejected: %v", err)
	}
	paired := renderChart(t, "-f", "../kw/values-kw.yaml", "-f", "../kw/values-pairs.yaml")
	if err := validateTwoEngineRender(paired, twoEngineImage); err == nil {
		t.Fatal("paired render accepted as two-engine")
	}
	mutations := map[string]string{
		"wrong image":        strings.ReplaceAll(string(golden), twoEngineImage, "image:wrong"),
		"surge disabled":     strings.ReplaceAll(string(golden), "rollingUpdate: { maxSurge: 1, maxUnavailable: 0 }", "rollingUpdate: { maxSurge: 0, maxUnavailable: 1 }"),
		"service on pair":    strings.Replace(string(golden), "nexora.io/engine-instance: b\n  ports:", "nexora.io/failover-pair: dns139\n  ports:", 1),
		"service moved to a": strings.Replace(string(golden), "nexora.io/engine-instance: b\n  ports:", "nexora.io/engine-instance: a\n  ports:", 1),
	}
	for name, body := range mutations {
		if body == string(golden) {
			t.Fatalf("%s: mutation did not change the render", name)
		}
		if err := validateTwoEngineRender([]byte(body), twoEngineImage); err == nil {
			t.Fatalf("%s: unsafe two-engine render accepted", name)
		}
	}
}

// fakeTwoEngine records every step in order, so the tests can assert the exact sequence.
func fakeTwoEngine(events *[]string) (steps, twoEngineOps) {
	record := func(event string) { *events = append(*events, event) }
	s := fakeSteps(events, true)
	s.prepare = func(context.Context) error { record("prepare"); return nil }
	s.finalize = func(context.Context) error { record("bootstrap"); return nil }
	ops := twoEngineOps{
		revision: func(context.Context) (int, error) { record("revision"); return 7, nil },
		upgrade:  func(context.Context) error { record("upgrade"); return nil },
		drained:  func(context.Context) error { record("drained"); return nil },
		rollout:  func(context.Context) error { record("rollout"); return nil },
		rollback: func(_ context.Context, revision int) error { record(fmt.Sprintf("rollback:%d", revision)); return nil },
	}
	return s, ops
}

func TestTwoEngineSequenceSucceeds(t *testing.T) {
	var events []string
	s, ops := fakeTwoEngine(&events)
	if err := runTwoEngine(context.Background(), s, ops); err != nil {
		t.Fatal(err)
	}
	want := []string{"lock", "inspect", "health:existing", "prepare", "health:prepared", "revision", "upgrade", "drained", "rollout", "health:two-engine", "bootstrap", "health:bootstrapped", "unlock"}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("events = %v\nwant    %v", events, want)
	}
}

func TestTwoEngineRollsBackOnlyAfterTheReleaseIsTouched(t *testing.T) {
	cases := []struct {
		name         string
		fail         string
		wantRollback bool
	}{
		{"prepare fails before release", "prepare", false},
		{"revision unreadable", "revision", false},
		{"helm upgrade fails", "upgrade", true},
		{"old pods do not drain", "drained", true},
		{"rollout status fails", "rollout", true},
		{"two-engine gate fails", "health:two-engine", true},
		{"bootstrap fails", "bootstrap", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var events []string
			s, ops := fakeTwoEngine(&events)
			failure := errors.New("injected " + tc.fail)
			wrap := func(name string, op func(context.Context) error) func(context.Context) error {
				return func(ctx context.Context) error {
					if err := op(ctx); err != nil {
						return err
					}
					if tc.fail == name {
						return failure
					}
					return nil
				}
			}
			s.prepare = wrap("prepare", s.prepare)
			s.finalize = wrap("bootstrap", s.finalize)
			ops.revision = func(context.Context) (int, error) {
				events = append(events, "revision")
				if tc.fail == "revision" {
					return 0, failure
				}
				return 7, nil
			}
			ops.upgrade = func(context.Context) error {
				events = append(events, "upgrade")
				if tc.fail == "upgrade" {
					return failure
				}
				return nil
			}
			ops.drained = func(context.Context) error {
				events = append(events, "drained")
				if tc.fail == "drained" {
					return failure
				}
				return nil
			}
			ops.rollout = func(context.Context) error {
				events = append(events, "rollout")
				if tc.fail == "rollout" {
					return failure
				}
				return nil
			}
			health := s.health
			s.health = func(ctx context.Context, gate Gate) error {
				if err := health(ctx, gate); err != nil {
					return err
				}
				if tc.fail == "health:"+gate.Name {
					return failure
				}
				return nil
			}
			err := runTwoEngine(context.Background(), s, ops)
			if !errors.Is(err, failure) {
				t.Fatalf("err = %v, want injected failure", err)
			}
			rolledBack := slices.Contains(events, "rollback:7")
			if rolledBack != tc.wantRollback {
				t.Fatalf("rollback = %v, want %v; events %v", rolledBack, tc.wantRollback, events)
			}
			if slices.Contains(events, "unlock") {
				t.Fatalf("failure released the lock: %v", events)
			}
			if tc.wantRollback && !strings.Contains(err.Error(), "rolled back to Helm revision 7") {
				t.Fatalf("rollback not reported: %v", err)
			}
		})
	}
}

func TestTwoEngineRollsBackOnLostDNSDuringUpgrade(t *testing.T) {
	var events []string
	s, ops := fakeTwoEngine(&events)
	s.monitorInterval = time.Millisecond
	rounds := 0
	s.checkDNS = func(context.Context) error {
		rounds++
		if rounds == 1 {
			return nil // complete baseline round
		}
		return errors.New("VIP .139 lost a query")
	}
	ops.upgrade = func(ctx context.Context) error {
		events = append(events, "upgrade")
		<-ctx.Done() // the upgrade is still running when the monitor cancels it
		return ctx.Err()
	}
	err := runTwoEngine(context.Background(), s, ops)
	if err == nil || !strings.Contains(err.Error(), "lost a query") {
		t.Fatalf("err = %v", err)
	}
	if !slices.Contains(events, "rollback:7") || slices.Contains(events, "unlock") {
		t.Fatalf("events = %v", events)
	}
}

func TestTwoEngineRollsBackWhenDNSFailsAfterTheBody(t *testing.T) {
	var events []string
	s, ops := fakeTwoEngine(&events)
	armed := false
	s.checkDNS = func(context.Context) error {
		if armed {
			return errors.New("final round lost a query")
		}
		return nil
	}
	finalize := s.finalize
	s.finalize = func(ctx context.Context) error {
		armed = true
		return finalize(ctx)
	}
	err := runTwoEngine(context.Background(), s, ops)
	if err == nil || !slices.Contains(events, "rollback:7") {
		t.Fatalf("err = %v events = %v", err, events)
	}
	if slices.Contains(events, "unlock") {
		t.Fatalf("unlocked after a failed final round: %v", events)
	}
}

func TestTwoEngineReportsFailedRollback(t *testing.T) {
	var events []string
	s, ops := fakeTwoEngine(&events)
	ops.upgrade = func(context.Context) error { return errors.New("helm upgrade failed") }
	ops.rollback = func(context.Context, int) error { return errors.New("helm rollback failed") }
	err := runTwoEngine(context.Background(), s, ops)
	if err == nil || !strings.Contains(err.Error(), "helm upgrade failed") || !strings.Contains(err.Error(), "rollback (lock retained)") {
		t.Fatalf("err = %v", err)
	}
	if slices.Contains(events, "unlock") {
		t.Fatalf("lock released after failed rollback: %v", events)
	}
}

func TestProbeCountsReport(t *testing.T) {
	var counts probeCounts
	counts.observe(ProbeSample{Address: "192.168.10.136", Transport: "udp"})
	counts.observe(ProbeSample{Address: "192.168.10.139", Transport: "tcp", Error: "timeout"})
	counts.round(false)
	counts.round(true)
	want := "DNS probe counts: 2 rounds (1 failed), 2 transport queries (1 failed)"
	if got := counts.String(); got != want {
		t.Fatalf("String() = %q", got)
	}
}

func TestFleetConformance(t *testing.T) {
	two := FleetSnapshot{Topology: TopologyTwoEngine, LegacySelectors: true, Pods: make([]ServingPod, 2)}
	paired := FleetSnapshot{Topology: TopologyPaired, Pods: make([]ServingPod, 4)}
	if !two.ConformsTo(TopologyTwoEngine) || two.ConformsTo(TopologyPaired) {
		t.Fatal("two-engine snapshot misclassified")
	}
	if !paired.ConformsTo(TopologyPaired) || paired.ConformsTo(TopologyTwoEngine) {
		t.Fatal("paired snapshot misclassified")
	}
	// A two-member fleet still behind failover-pair selectors is not a completed two-engine fleet.
	partial := FleetSnapshot{Topology: TopologyTwoEngine, Pods: make([]ServingPod, 2)}
	if partial.ConformsTo(TopologyTwoEngine) {
		t.Fatal("failover-selected two-member fleet conforms to two-engine")
	}
}

// The real helm binary must accept every flag of the live two-engine upgrade. The first
// kw transition failed because helm upgrade rejects --api-versions (a template-only flag),
// which a fake executor never notices. --help makes helm parse the flags without running.
func TestTwoEngineUpgradeFlagsAcceptedByHelm(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not installed")
	}
	s := &session{chart: "../helm/nexora", config: RuntimeConfig{Context: "kw", Root: "../..", Tag: "sha-1234567", Topology: TopologyTwoEngine}}
	args := s.twoEngineUpgradeArgs()
	if args[0] != "upgrade" || slices.Contains(args, "--api-versions") {
		t.Fatalf("upgrade args = %v", args)
	}
	out, err := exec.Command("helm", append(args, "--help")...).CombinedOutput() // #nosec G204 -- fixed helm binary; test-controlled arguments
	if err != nil {
		t.Fatalf("helm rejects the two-engine upgrade flags: %v\n%s", err, out)
	}
}
