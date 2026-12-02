package kwrollout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeEngineCluster models the engine DaemonSets, their ControllerRevisions and pods after a
// helm rollback: every DaemonSet's current (highest) revision is "old"; the pods named in
// stale still carry the failed upgrade's revision "new".
type fakeEngineCluster struct {
	events   []string
	strategy map[string]string // DaemonSet name -> update strategy
	pods     map[string]string // pod name -> controller-revision-hash
	notReady map[string]bool   // replacement pods that stay unready
	unobsGen int               // reads that report an unobserved generation
	deleted  int
}

func newFakeEngineCluster() *fakeEngineCluster {
	return &fakeEngineCluster{
		strategy: map[string]string{"nexora-engine-a": "OnDelete", "nexora-engine-b": "OnDelete", "nexora-engine-c": "OnDelete", "nexora-engine-d": "OnDelete"},
		pods: map[string]string{
			"pod-a": "new", "pod-b": "new", "pod-c": "old", "pod-d": "old",
		},
		notReady: map[string]bool{},
	}
}

var fakeEngineNodes = map[string]string{"a": "master-12", "b": "master-13", "c": "master-11", "d": "master-11"}

func (f *fakeEngineCluster) execute(_ context.Context, _ []byte, args ...string) ([]byte, error) {
	switch {
	case args[0] == "get" && args[1] == "daemonsets":
		var items []map[string]any
		for _, name := range []string{"nexora-engine-a", "nexora-engine-b", "nexora-engine-c", "nexora-engine-d"} {
			observed := 2
			if f.unobsGen > 0 {
				observed = 1
			}
			items = append(items, map[string]any{
				"metadata": map[string]any{"name": name, "uid": "uid-" + name, "generation": 2},
				"spec":     map[string]any{"updateStrategy": map[string]any{"type": f.strategy[name]}},
				"status":   map[string]any{"observedGeneration": observed},
			})
		}
		if f.unobsGen > 0 {
			f.unobsGen--
		}
		return json.Marshal(map[string]any{"items": items})
	case args[0] == "get" && args[1] == "controllerrevisions":
		var items []map[string]any
		for _, name := range []string{"nexora-engine-a", "nexora-engine-b", "nexora-engine-c", "nexora-engine-d"} {
			for revision, hash := range map[int64]string{1: "new", 2: "old"} {
				items = append(items, map[string]any{
					"metadata": map[string]any{"name": name + "-" + hash, "labels": map[string]string{"controller-revision-hash": hash},
						"ownerReferences": []map[string]any{{"kind": "DaemonSet", "name": name, "uid": "uid-" + name, "controller": true}}},
					"revision": revision,
				})
			}
		}
		return json.Marshal(map[string]any{"items": items})
	case args[0] == "get" && args[1] == "pods":
		var items []map[string]any
		names := make([]string, 0, len(f.pods))
		for name := range f.pods {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			instance := strings.TrimPrefix(strings.SplitN(name, "-", 3)[1], "")
			ready := "True"
			if f.notReady[name] {
				ready = "False"
			}
			items = append(items, map[string]any{
				"metadata": map[string]any{"name": name, "labels": map[string]string{"controller-revision-hash": f.pods[name]},
					"ownerReferences": []map[string]any{{"kind": "DaemonSet", "uid": "uid-nexora-engine-" + instance}}},
				"spec":   map[string]any{"nodeName": fakeEngineNodes[instance]},
				"status": map[string]any{"conditions": []map[string]string{{"type": "Ready", "status": ready}}},
			})
		}
		return json.Marshal(map[string]any{"items": items})
	case args[0] == "delete" && args[1] == "pod":
		name := args[2]
		if _, ok := f.pods[name]; !ok {
			return nil, fmt.Errorf("pod %s not found", name)
		}
		f.events = append(f.events, "delete:"+name)
		delete(f.pods, name)
		f.deleted++
		replacement := fmt.Sprintf("%s-r%d", name, f.deleted)
		f.pods[replacement] = "old"
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected kubectl %v", args)
}

func (f *fakeEngineCluster) restorer(verify func(context.Context) error) podRestorer {
	return podRestorer{
		execute:   f.execute,
		ownership: func(context.Context) error { f.events = append(f.events, "ownership"); return nil },
		verify:    verify,
		report:    func(string) {},
		poll:      time.Millisecond,
		timeout:   time.Second,
	}
}

func TestRestoreRecreatesOnlyStalePodsOneAtATime(t *testing.T) {
	f := newFakeEngineCluster()
	f.strategy["nexora-engine-c"], f.strategy["nexora-engine-d"] = "RollingUpdate", "RollingUpdate"
	f.pods["pod-c"] = "new" // stale, but the DaemonSet controller replaces RollingUpdate pods itself
	r := f.restorer(func(context.Context) error {
		f.events = append(f.events, "verify")
		return nil
	})
	if err := r.restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []string{"ownership", "delete:pod-a", "verify", "ownership", "delete:pod-b", "verify"}
	if !slices.Equal(f.events, want) {
		t.Fatalf("events = %v\nwant     %v", f.events, want)
	}
	if f.pods["pod-c"] != "new" || f.pods["pod-d"] != "old" {
		t.Fatalf("restorer touched pods it must leave alone: %v", f.pods)
	}
	for name, hash := range f.pods {
		if name != "pod-c" && hash != "old" {
			t.Fatalf("pod %s still stale: %v", name, f.pods)
		}
	}
}

func TestRestoreLeavesMatchingPodsAlone(t *testing.T) {
	f := newFakeEngineCluster()
	f.pods["pod-a"], f.pods["pod-b"] = "old", "old"
	r := f.restorer(func(context.Context) error { t.Fatal("verify ran without a restoration"); return nil })
	if err := r.restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.deleted != 0 {
		t.Fatalf("deleted %d pods that already matched", f.deleted)
	}
}

func TestRestoreStopsWhenVerificationFails(t *testing.T) {
	f := newFakeEngineCluster()
	failure := errors.New("VIPS MAY BE DOWN: injected")
	r := f.restorer(func(context.Context) error { return failure })
	err := r.restore(context.Background())
	if !errors.Is(err, failure) || !strings.Contains(err.Error(), "pod-a") {
		t.Fatalf("err = %v", err)
	}
	if f.deleted != 1 || slices.Contains(f.events, "delete:pod-b") {
		t.Fatalf("a second pod was deleted after a failed verification: %v", f.events)
	}
}

func TestRestoreStopsWhenReplacementNeverBecomesReady(t *testing.T) {
	f := newFakeEngineCluster()
	execute := f.execute
	r := f.restorer(func(context.Context) error { return nil })
	r.execute = func(ctx context.Context, in []byte, args ...string) ([]byte, error) {
		out, err := execute(ctx, in, args...)
		if args[0] == "delete" {
			f.notReady[fmt.Sprintf("%s-r%d", args[2], f.deleted)] = true
		}
		return out, err
	}
	r.timeout = 20 * time.Millisecond
	err := r.restore(context.Background())
	if err == nil || !strings.Contains(err.Error(), "replacement of pod-a") || f.deleted != 1 {
		t.Fatalf("err = %v, deleted = %d", err, f.deleted)
	}
}

func TestRestoreHonoursLockLoss(t *testing.T) {
	f := newFakeEngineCluster()
	r := f.restorer(func(context.Context) error { return nil })
	r.ownership = func(context.Context) error { return errors.New("lock lost") }
	if err := r.restore(context.Background()); err == nil || f.deleted != 0 {
		t.Fatalf("err = %v, deleted = %d: mutated without the lock", err, f.deleted)
	}
}

func TestRestoreWaitsForTheDaemonSetToObserveTheRollback(t *testing.T) {
	f := newFakeEngineCluster()
	f.unobsGen = 2
	r := f.restorer(func(context.Context) error { return nil })
	if err := r.restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.deleted != 2 {
		t.Fatalf("deleted %d pods, want the two stale ones", f.deleted)
	}
	// A DaemonSet that never observes the template must not be judged by a stale revision.
	f = newFakeEngineCluster()
	f.unobsGen = 1 << 30
	r = f.restorer(func(context.Context) error { return nil })
	r.timeout = 10 * time.Millisecond
	if err := r.restore(context.Background()); err == nil || f.deleted != 0 {
		t.Fatalf("err = %v, deleted = %d", err, f.deleted)
	}
}

// vipFake serves the lease and EndpointSlice reads of CheckVIPServing.
func vipFake(holders map[string]string, ready map[string][]string) func(context.Context, []byte, ...string) ([]byte, error) {
	return func(_ context.Context, _ []byte, args ...string) ([]byte, error) {
		switch args[1] {
		case "lease":
			name := strings.TrimPrefix(args[2], "cilium-l2announce-nexora-")
			return fmt.Appendf(nil, `{"spec":{"holderIdentity":%q}}`, holders[name]), nil
		case "endpointslices":
			name := strings.TrimPrefix(args[3], "kubernetes.io/service-name=")
			var endpoints []string
			for _, node := range ready[name] {
				endpoints = append(endpoints, fmt.Sprintf(`{"nodeName":%q,"conditions":{"ready":true,"serving":true,"terminating":false}}`, node))
			}
			endpoints = append(endpoints, `{"nodeName":"master-99","conditions":{"ready":false}}`)
			return fmt.Appendf(nil, `{"items":[{"endpoints":[%s]}]}`, strings.Join(endpoints, ",")), nil
		}
		return nil, fmt.Errorf("unexpected %v", args)
	}
}

func TestCheckVIPServing(t *testing.T) {
	vipSettleInterval = time.Millisecond
	t.Cleanup(func() { vipSettleInterval = 2 * time.Second })
	holders := map[string]string{"nexora-dns": "master-12", "nexora-dns-2": "master-13"}
	for _, tc := range []struct {
		name    string
		holders map[string]string
		ready   map[string][]string
		want    string // empty means the invariant holds
	}{
		{"holders have local endpoints", holders, map[string][]string{"nexora-dns": {"master-12", "master-11"}, "nexora-dns-2": {"master-13"}}, ""},
		{"incident: only the other node serves", holders, map[string][]string{"nexora-dns": {"master-11"}, "nexora-dns-2": {"master-11"}},
			"VIPS MAY BE DOWN: Service nexora-dns (VIP 192.168.10.136), Cilium lease holder master-12"},
		{"second VIP down", holders, map[string][]string{"nexora-dns": {"master-12"}, "nexora-dns-2": {"master-11"}},
			"Service nexora-dns-2 (VIP 192.168.10.139), Cilium lease holder master-13"},
		{"unready holder endpoint does not count", holders, map[string][]string{"nexora-dns": {"master-12"}, "nexora-dns-2": {"master-99"}},
			"Service nexora-dns-2"},
		{"no endpoints at all", holders, map[string][]string{}, "Service nexora-dns "},
		{"no lease holder", map[string]string{"nexora-dns": "", "nexora-dns-2": "master-13"}, map[string][]string{"nexora-dns": {"master-12"}, "nexora-dns-2": {"master-13"}},
			"no node holds the L2 announcement lease"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &FleetReader{execute: vipFake(tc.holders, tc.ready)}
			err := r.CheckVIPServing(context.Background(), 0)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			var down *VIPsMayBeDownError
			if !errors.As(err, &down) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestCheckVIPServingUnreadableLeaseFailsLoudly(t *testing.T) {
	r := &FleetReader{execute: func(context.Context, []byte, ...string) ([]byte, error) { return nil, errors.New("forbidden") }}
	err := r.CheckVIPServing(context.Background(), 0)
	var down *VIPsMayBeDownError
	if !errors.As(err, &down) || !strings.Contains(err.Error(), "VIPS MAY BE DOWN") {
		t.Fatalf("err = %v", err)
	}
}

func TestCheckVIPServingWaitsForTheFleetToSettle(t *testing.T) {
	vipSettleInterval = time.Millisecond
	t.Cleanup(func() { vipSettleInterval = 2 * time.Second })
	holders := map[string]string{"nexora-dns": "master-12", "nexora-dns-2": "master-13"}
	reads := 0
	good := vipFake(holders, map[string][]string{"nexora-dns": {"master-12"}, "nexora-dns-2": {"master-13"}})
	bad := vipFake(holders, map[string][]string{})
	r := &FleetReader{execute: func(ctx context.Context, in []byte, args ...string) ([]byte, error) {
		if args[1] == "lease" {
			reads++
		}
		if reads <= 3 {
			return bad(ctx, in, args...)
		}
		return good(ctx, in, args...)
	}}
	if err := r.CheckVIPServing(context.Background(), time.Second); err != nil {
		t.Fatalf("settled fleet rejected: %v", err)
	}
	reads = 0
	if err := (&FleetReader{execute: bad}).CheckVIPServing(context.Background(), 20*time.Millisecond); err == nil {
		t.Fatal("never-settling fleet accepted")
	}
}

func TestDiagnoseManagementIsSecretSafeAndComplete(t *testing.T) {
	var logs []string
	for i := 1; i <= 30; i++ {
		logs = append(logs, fmt.Sprintf("migrate line %d", i))
	}
	var calls []string
	execute := func(_ context.Context, _ []byte, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))
		switch {
		case args[0] == "get" && args[1] == "pods":
			return []byte(`{"items":[{"metadata":{"name":"nexora-mgmt-abc"},"status":{"phase":"Pending",
"conditions":[{"type":"Initialized","status":"False","reason":"ContainersNotInitialized"}],
"initContainerStatuses":[{"name":"migrate","ready":false,"restartCount":0,"state":{"running":{"startedAt":"2026-12-01T10:00:00Z"}}}],
"containerStatuses":[{"name":"mgmt","ready":false,"restartCount":0,"state":{"waiting":{"reason":"PodInitializing"}}}]}}]}`), nil
		case args[0] == "logs":
			return []byte(strings.Join(logs, "\n") + "\n"), nil
		case args[0] == "get" && args[1] == "deployment":
			return []byte(`{"status":{"conditions":[{"type":"Progressing","status":"False","reason":"ProgressDeadlineExceeded","message":"ReplicaSet \"nexora-mgmt-abc\" has timed out progressing."}]}}`), nil
		}
		return nil, fmt.Errorf("unexpected %v", args)
	}
	out := diagnoseManagement(context.Background(), execute)
	for _, want := range []string{
		"pod nexora-mgmt-abc phase=Pending", "init container migrate: running since 2026-12-01T10:00:00Z", "container mgmt: waiting(PodInitializing)",
		"migrate line 30", "migrate line 11", "deployment condition Progressing=False reason=ProgressDeadlineExceeded",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("diagnosis lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "migrate line 10\n") || strings.Contains(out, "line 1\n") {
		t.Errorf("diagnosis kept more than the last 20 log lines:\n%s", out)
	}
	for _, call := range calls {
		if strings.Contains(call, "helm") || strings.Contains(call, "secret") {
			t.Errorf("diagnosis ran %q", call)
		}
		if strings.HasPrefix(call, "logs") && (!strings.Contains(call, "-c migrate") || !strings.Contains(call, "--tail=20")) {
			t.Errorf("logs call %q is not the bounded migrate tail", call)
		}
	}
}

func TestDiagnoseManagementSurvivesUnreadableCluster(t *testing.T) {
	out := diagnoseManagement(context.Background(), func(context.Context, []byte, ...string) ([]byte, error) {
		return nil, errors.New("connection refused with token abc123")
	})
	if !strings.Contains(out, "unreadable") || strings.Contains(out, "abc123") {
		t.Fatalf("diagnosis = %q", out)
	}
}

// The rollback sequence: diagnose before rollback, then helm rollback, then pod restoration,
// then the fleet and VIP verification; any failure after the rollback is loud and keeps the lock.
func TestTwoEngineRollbackRestoresPodsAndVerifiesVIPs(t *testing.T) {
	for _, tc := range []struct {
		name         string
		restoreErr   error
		vipErr       error
		wantContains []string
	}{
		{"healthy", nil, nil, []string{"rolled back to Helm revision 7, engine pods restored and VIPs verified (lock retained)"}},
		{"restore fails", errors.New("replacement never ready"), nil, []string{"engine pods were not restored", "replacement never ready"}},
		{"vip invariant fails", nil, &VIPsMayBeDownError{Service: "nexora-dns", Address: "192.168.10.136", Holder: "master-12", Reason: "no local endpoint"},
			[]string{"VIPS MAY BE DOWN", "nexora-dns", "master-12", "not healthy"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var events []string
			s, ops := fakeTwoEngine(&events)
			ops.upgrade = func(context.Context) error {
				events = append(events, "upgrade")
				return errors.New("helm upgrade failed")
			}
			ops.diagnose = func(context.Context) { events = append(events, "diagnose") }
			ops.restorePods = func(context.Context) error { events = append(events, "restore"); return tc.restoreErr }
			ops.checkVIPs = func(context.Context) error { events = append(events, "vips"); return tc.vipErr }
			err := runTwoEngine(context.Background(), s, ops)
			if err == nil {
				t.Fatal("failed upgrade reported success")
			}
			for _, want := range tc.wantContains {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q lacks %q", err, want)
				}
			}
			tail := events[slices.Index(events, "upgrade")+1:]
			if want := []string{"diagnose", "rollback:7", "restore", "vips"}; !slices.Equal(tail, want) {
				t.Fatalf("post-upgrade events = %v, want %v", tail, want)
			}
			if slices.Contains(events, "unlock") {
				t.Fatalf("lock released: %v", events)
			}
			var down *VIPsMayBeDownError
			if tc.vipErr != nil && !errors.As(err, &down) {
				t.Fatalf("VIPsMayBeDownError lost from %v", err)
			}
		})
	}
}

func TestTwoEngineNoRestoreWhenRollbackItselfFails(t *testing.T) {
	var events []string
	s, ops := fakeTwoEngine(&events)
	ops.upgrade = func(context.Context) error { return errors.New("helm upgrade failed") }
	ops.rollback = func(context.Context, int) error { return errors.New("helm rollback failed") }
	ops.restorePods = func(context.Context) error { events = append(events, "restore"); return nil }
	if err := runTwoEngine(context.Background(), s, ops); err == nil || slices.Contains(events, "restore") {
		t.Fatalf("err = %v events = %v", err, events)
	}
}
