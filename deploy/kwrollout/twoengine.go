package kwrollout

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"
)

// rolloutTwoEngineWith performs the default kw rollout: one engine per client VIP, from
// values-kw.yaml alone. It runs the same guard as the paired rollout (retained lock, complete
// baseline and final DNS rounds, a DNS monitor for the whole upgrade, and UID/identity checks).
// The release change is one guarded helm upgrade --wait. Any Helm failure or lost DNS query
// rolls the release back to the revision that was deployed before the upgrade, then fails.
// A fleet that is already two-engine upgrades the same way; a paired fleet transitions through
// the same path, and helm removes its c/d DaemonSets and pair PodDisruptionBudgets.
func rolloutTwoEngineWith(ctx context.Context, config RuntimeConfig, client *http.Client, execute commandRunner) error {
	sess, err := newSession(ctx, config, client, execute)
	if err != nil {
		return err
	}
	defer sess.close()
	topology := TopologyTwoEngine
	required := topology.Members()
	counts := &probeCounts{}
	probe := func(ctx context.Context, probes []DNSProbe) error {
		return sess.probe(ctx, probes, func(sample ProbeSample) {
			counts.observe(sample)
			sess.reportSample(sample)
		})
	}
	// Validate the target render before any production lock is taken.
	if err := sess.renderTwoEngine(ctx); err != nil {
		return err
	}
	var bound, observed FleetSnapshot
	s := steps{
		lock: sess.acquire, unlock: sess.release, ownership: sess.ownership, progress: sess.progress,
		prepare: sess.phase("support"), finalize: sess.phase("bootstrap"),
		monitorInterval: time.Second,
		checkDNS: func(ctx context.Context) error {
			err := probe(ctx, VIPDNSProbes())
			if err == nil || ctx.Err() == nil {
				counts.round(err != nil)
			}
			return err
		},
		inspect: func(ctx context.Context) (bool, error) {
			var err error
			bound, err = Preflight(ctx, sess.reader, TopologyTwoEngine, client, config.Origin, probe, config.Report)
			if err == nil {
				err = sess.reader.CheckNodes(ctx, bound, TopologyTwoEngine)
			}
			return bound.LegacySelectors, err
		},
		health: func(ctx context.Context, gate Gate) error {
			current, err := sess.reader.inspect(ctx, sess.image, gate.Desired)
			if err != nil {
				return err
			}
			if len(gate.Desired) > 0 && current.Topology != topology {
				return fmt.Errorf("two-engine fleet incomplete at %s", gate.Name)
			}
			for _, need := range gate.Required {
				if !slices.ContainsFunc(current.Pods, func(p ServingPod) bool { return p.Workload == need }) {
					return fmt.Errorf("required workload %s missing at %s", need, gate.Name)
				}
			}
			// Paired members that the transition removes are not expected to survive it;
			// every engine of the target topology keeps its persisted identity.
			retained := slices.DeleteFunc(slices.Clone(bound.Pods), func(p ServingPod) bool {
				return !slices.ContainsFunc(required, func(m Member) bool { return m.Workload == p.Workload })
			})
			if err := CheckBoundFleet(retained, current.Pods); err != nil {
				return err
			}
			if err := CheckFleetManagement(ctx, client, config.Origin, current); err != nil {
				return err
			}
			if err := probe(ctx, FleetDNSProbes(current)); err != nil {
				return err
			}
			if err := sess.reader.CheckVIPServing(ctx, vipGateSettle); err != nil {
				return err
			}
			bound, observed = current, current
			config.Report("health passed: " + gate.Name)
			return nil
		},
	}
	ops := twoEngineOps{
		revision: func(ctx context.Context) (int, error) { return sess.revision(ctx) },
		upgrade: func(ctx context.Context) error {
			if err := sess.reader.CheckNodes(ctx, observed, TopologyTwoEngine); err != nil {
				return err
			}
			if err := sess.renderTwoEngine(ctx); err != nil {
				return err
			}
			if err := sess.ownership(ctx); err != nil {
				return err
			}
			stageCtx, cancel := context.WithTimeout(ctx, 16*time.Minute)
			defer cancel()
			config.Report("applying guarded two-engine Helm upgrade")
			if _, err := execute(stageCtx, commandSpec{Program: "helm", Args: sess.twoEngineUpgradeArgs()}); err != nil {
				// Helm diagnostics can include Secret manifests. Never forward them.
				return fmt.Errorf("Helm upgrade failed; rolling back")
			}
			return stageCtx.Err()
		},
		drained: func(ctx context.Context) error {
			var names []string
			for _, p := range observed.Pods {
				names = append(names, p.Name)
			}
			return sess.reader.waitGone(ctx, names, 5*time.Minute)
		},
		rollout: func(ctx context.Context) error {
			for _, target := range []string{"daemonset/nexora-engine-a", "daemonset/nexora-engine-b", "deployment/nexora-mgmt"} {
				stageCtx, cancel := context.WithTimeout(ctx, 11*time.Minute)
				args := []string{"--context", config.Context, "-n", "nexora", "rollout", "status", target, "--timeout=10m"}
				_, err := execute(stageCtx, commandSpec{Program: "kubectl", Args: args})
				cancel()
				if err != nil {
					return fmt.Errorf("rollout status %s failed", target)
				}
			}
			return nil
		},
		diagnose: func(ctx context.Context) {
			config.Report(diagnoseManagement(ctx, sess.reader.execute))
		},
		restorePods: func(ctx context.Context) error {
			return sess.restorePods(ctx, probe).restore(ctx)
		},
		checkVIPs: func(ctx context.Context) error {
			// After restoration the whole fleet must be sound again, not just reachable.
			current, err := sess.reader.inspect(ctx, "", nil)
			if err != nil {
				return fmt.Errorf("fleet after rollback: %w", err)
			}
			if err := probe(ctx, FleetDNSProbes(current)); err != nil {
				return fmt.Errorf("DNS after rollback: %w", err)
			}
			return sess.reader.CheckVIPServing(ctx, vipRollbackSettle)
		},
		rollback: func(ctx context.Context, revision int) error {
			if err := sess.ownership(ctx); err != nil {
				return fmt.Errorf("ownership before rollback: %w", err)
			}
			args := []string{"rollback", "nexora", strconv.Itoa(revision), "--kube-context", config.Context, "-n", "nexora", "--wait=legacy", "--timeout", "15m"}
			if _, err := execute(ctx, commandSpec{Program: "helm", Args: args}); err != nil {
				return fmt.Errorf("helm rollback to revision %d failed; diagnose Helm status under the retained lock", revision)
			}
			return nil
		},
	}
	err = runTwoEngine(ctx, s, ops)
	config.Report(counts.String())
	if err != nil {
		return fmt.Errorf("%w; %s", err, counts.String())
	}
	return nil
}

// twoEngineOps are the release operations of the two-engine layout, separated so that the
// sequencing and rollback policy can be tested with fakes.
type twoEngineOps struct {
	// revision returns the deployed Helm revision, which must be in the deployed state.
	revision func(context.Context) (int, error)
	// upgrade applies the two-engine release with helm upgrade --wait.
	upgrade func(context.Context) error
	// drained waits until the pre-upgrade engine pods are gone, so the monitored
	// gates cannot observe a draining copy of a replaced engine.
	drained func(context.Context) error
	// rollout waits for both engine DaemonSets and the management Deployment.
	rollout func(context.Context) error
	// rollback returns the release to the given revision under the retained lock.
	rollback func(context.Context, int) error
	// diagnose reports why the failed upgrade failed. It runs before the rollback, which
	// would otherwise destroy the evidence. Optional; it must not return secrets.
	diagnose func(context.Context)
	// restorePods recreates every engine pod that no longer matches the rolled-back
	// templates: helm rollback restores templates, and OnDelete DaemonSets keep old pods.
	restorePods func(context.Context) error
	// checkVIPs verifies the whole fleet and the VIP invariant after the restoration.
	checkVIPs func(context.Context) error
}

// runTwoEngine sequences a two-engine rollout inside the shared monitored guard. A failure after
// the release was first touched rolls back to the revision deployed beforehand. The rollback runs
// inside the monitored window, so DNS keeps being observed while it happens.
func runTwoEngine(ctx context.Context, s steps, ops twoEngineOps) error {
	var attempted, rolledBack bool
	var revision int
	rollback := func(ctx context.Context, cause error) error {
		if !attempted || rolledBack {
			return cause
		}
		rolledBack = true
		rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Minute)
		defer cancel()
		if ops.diagnose != nil {
			ops.diagnose(rbCtx)
		}
		if err := ops.rollback(rbCtx, revision); err != nil {
			return errors.Join(cause, fmt.Errorf("rollback (lock retained): %w", err))
		}
		// The release is back, but OnDelete engine pods still run the failed template.
		var restoreErr, vipErr error
		if ops.restorePods != nil {
			if restoreErr = ops.restorePods(rbCtx); restoreErr != nil {
				restoreErr = fmt.Errorf("engine pods were not restored to the rolled-back templates: %w", restoreErr)
			}
		}
		if ops.checkVIPs != nil {
			vipErr = ops.checkVIPs(rbCtx)
		}
		if restoreErr != nil || vipErr != nil {
			return errors.Join(cause, fmt.Errorf("rolled back to Helm revision %d but the fleet is not healthy (lock retained)", revision), restoreErr, vipErr)
		}
		return fmt.Errorf("%w; rolled back to Helm revision %d, engine pods restored and VIPs verified (lock retained)", cause, revision)
	}
	err := monitored(ctx, s, func(ctx context.Context) error {
		if err := twoEngineBody(ctx, s, ops, &revision, &attempted); err != nil {
			return rollback(ctx, err)
		}
		return nil
	})
	if err != nil {
		// A probe loss may be observed after the body already succeeded.
		return rollback(ctx, err)
	}
	return nil
}

func twoEngineBody(ctx context.Context, s steps, ops twoEngineOps, revision *int, attempted *bool) error {
	required := TopologyTwoEngine.Members()
	var names []string
	for _, m := range required {
		names = append(names, m.Workload)
	}
	if _, err := s.inspect(ctx); err != nil {
		return fmt.Errorf("inspect fleet (lock retained): %w", err)
	}
	if err := s.health(ctx, Gate{Name: "existing", Required: names}); err != nil {
		return err
	}
	if err := s.ownership(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.prepare(ctx); err != nil {
		return fmt.Errorf("supporting resources (lock retained): %w", err)
	}
	if err := s.health(ctx, Gate{Name: "prepared", Required: names}); err != nil {
		return err
	}
	rev, err := ops.revision(ctx)
	if err != nil {
		return err
	}
	*revision = rev
	if err := s.ownership(ctx); err != nil {
		return err
	}
	// From here on helm may have changed the release even if the command reports failure.
	*attempted = true
	if err := ops.upgrade(ctx); err != nil {
		return err
	}
	if err := ops.drained(ctx); err != nil {
		return fmt.Errorf("pre-upgrade engine pods did not terminate (lock retained): %w", err)
	}
	if err := ops.rollout(ctx); err != nil {
		return fmt.Errorf("%w (lock retained)", err)
	}
	if err := s.health(ctx, Gate{Name: "two-engine", Required: names, Desired: names}); err != nil {
		return err
	}
	if err := s.ownership(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.finalize(ctx); err != nil {
		return fmt.Errorf("bootstrap (lock retained): %w", err)
	}
	return s.health(ctx, Gate{Name: "bootstrapped", Required: names, Desired: names})
}

// renderTwoEngine validates the release that helm upgrade will apply: exactly the two approved
// engine DaemonSets, both rolling, and the two VIP Services selecting their own engine instance.
func (s *session) renderTwoEngine(ctx context.Context) error {
	args := []string{"template", "nexora", s.chart, "--kube-context", s.config.Context, "-n", "nexora"}
	args = append(args, s.valueFiles()...)
	args = append(args, "--set-string", "image.tag="+s.config.Tag, "--api-versions", "monitoring.coreos.com/v1", "--api-versions", "postgresql.cnpg.io/v1")
	body, err := s.execute(ctx, commandSpec{Program: "helm", Args: args})
	if err != nil {
		return fmt.Errorf("render two-engine release failed")
	}
	return validateTwoEngineRender(body, s.image)
}

// validateTwoEngineRender checks the two-engine chart output: exactly the two approved engines,
// rolling one surge at a time, and the two VIP Services each selecting its own engine instance.
func validateTwoEngineRender(body []byte, image string) error {
	rolling := func(Member) string { return "RollingUpdate" }
	if err := validateEngineRender(body, image, TopologyTwoEngine.Members(), rolling); err != nil {
		return err
	}
	decoder := yaml.NewDecoder(bytes.NewReader(body))
	wantService := map[string]struct{ instance, ip string }{
		"nexora-dns":   {"a", "192.168.10.136"},
		"nexora-dns-2": {"b", "192.168.10.139"},
	}
	found := map[string]bool{}
	for {
		var doc map[string]any
		if err := decoder.Decode(&doc); err != nil {
			if err == io.EOF {
				break
			}
			return fmt.Errorf("invalid Helm rendering")
		}
		data, err := json.Marshal(doc)
		if err != nil {
			return err
		}
		switch doc["kind"] {
		case "PodDisruptionBudget":
			var pdb struct {
				Spec struct {
					Selector struct {
						MatchLabels map[string]string `json:"matchLabels"`
					} `json:"selector"`
				} `json:"spec"`
			}
			if err := json.Unmarshal(data, &pdb); err != nil {
				return err
			}
			if _, pair := pdb.Spec.Selector.MatchLabels["nexora.io/failover-pair"]; pair {
				return fmt.Errorf("two-engine render must not contain failover-pair PodDisruptionBudgets")
			}
		case "DaemonSet":
			var ds struct {
				Spec struct {
					UpdateStrategy struct {
						RollingUpdate struct {
							MaxSurge       any `json:"maxSurge"`
							MaxUnavailable any `json:"maxUnavailable"`
						} `json:"rollingUpdate"`
					} `json:"updateStrategy"`
				} `json:"spec"`
			}
			if err := json.Unmarshal(data, &ds); err != nil {
				return err
			}
			if ds.Spec.UpdateStrategy.RollingUpdate.MaxSurge != float64(1) || ds.Spec.UpdateStrategy.RollingUpdate.MaxUnavailable != float64(0) {
				return fmt.Errorf("two-engine DaemonSets must surge one engine with no unavailable pod")
			}
		case "Service":
			var svc struct {
				Metadata struct{ Name string }
				Spec     struct {
					LoadBalancerIP string `json:"loadBalancerIP"`
					Selector       map[string]string
				}
			}
			if err := json.Unmarshal(data, &svc); err != nil {
				return err
			}
			if _, pair := svc.Spec.Selector["nexora.io/failover-pair"]; pair {
				return fmt.Errorf("two-engine Service %s must not select a failover pair", svc.Metadata.Name)
			}
			want, ok := wantService[svc.Metadata.Name]
			if !ok {
				continue
			}
			if svc.Spec.Selector["nexora.io/engine-instance"] != want.instance || svc.Spec.LoadBalancerIP != want.ip {
				return fmt.Errorf("two-engine Service %s selects the wrong engine or address", svc.Metadata.Name)
			}
			found[svc.Metadata.Name] = true
		}
	}
	if len(found) != len(wantService) {
		return fmt.Errorf("two-engine render must expose exactly the nexora-dns and nexora-dns-2 Services")
	}
	return nil
}

// revision reads the deployed Helm revision. Only a deployed release can be upgraded or rolled
// back safely; a pending, failed or missing release is diagnosed by an operator first.
func (s *session) revision(ctx context.Context) (int, error) {
	args := []string{"status", "nexora", "--kube-context", s.config.Context, "-n", "nexora", "-o", "json"}
	out, err := s.execute(ctx, commandSpec{Program: "helm", Args: args})
	if err != nil {
		return 0, fmt.Errorf("read Helm release status failed; an existing release is required")
	}
	var status struct {
		Version int `json:"version"`
		Info    struct {
			Status string `json:"status"`
		} `json:"info"`
	}
	if err := json.Unmarshal(out, &status); err != nil || status.Version <= 0 {
		return 0, fmt.Errorf("invalid Helm release status")
	}
	if status.Info.Status != "deployed" {
		return 0, fmt.Errorf("Helm release is %s, not deployed; resolve it before a two-engine rollout", status.Info.Status)
	}
	return status.Version, nil
}

// waitGone polls until none of the named engine pods remain. It never deletes anything.
func (r *FleetReader) waitGone(ctx context.Context, names []string, timeout time.Duration) error {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		data, err := r.execute(ctx, nil, "get", "pods", "-l", "app.kubernetes.io/name=nexora-engine,app.kubernetes.io/instance=nexora", "-o", "name")
		if err != nil {
			return err
		}
		present := strings.Fields(string(data))
		var remaining []string
		for _, name := range names {
			if slices.Contains(present, "pod/"+name) {
				remaining = append(remaining, name)
			}
		}
		if len(remaining) == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("pods still present: %v", remaining)
		case <-time.After(2 * time.Second):
		}
	}
}

// probeCounts is the DNS evidence reported for every two-engine rollout, and in
// particular for a failed one.
type probeCounts struct {
	mu                                       sync.Mutex
	rounds, failedRounds, queries, failedQry int
}

func (c *probeCounts) observe(sample ProbeSample) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.queries++
	if sample.Error != "" {
		c.failedQry++
	}
}

func (c *probeCounts) round(failed bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rounds++
	if failed {
		c.failedRounds++
	}
}

func (c *probeCounts) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return fmt.Sprintf("DNS probe counts: %d rounds (%d failed), %d transport queries (%d failed)", c.rounds, c.failedRounds, c.queries, c.failedQry)
}

// restorePods builds the pod restorer of a rollback. Between pods it re-runs the VIP DNS probes
// and the VIP invariant; the full fleet check runs once after the last pod. The lock is
// re-verified before every deletion.
func (s *session) restorePods(ctx context.Context, probe func(context.Context, []DNSProbe) error) podRestorer {
	return podRestorer{
		execute: s.reader.execute, ownership: s.ownership, report: s.config.Report,
		poll: 3 * time.Second, timeout: 5 * time.Minute,
		verify: func(ctx context.Context) error {
			if err := probe(ctx, VIPDNSProbes()); err != nil {
				return err
			}
			return s.reader.CheckVIPServing(ctx, vipRollbackSettle)
		},
	}
}

// twoEngineUpgradeArgs is the live two-engine helm upgrade. --api-versions is a
// helm template flag only: the upgrade reads capabilities from the cluster, and
// helm upgrade rejects the flag outright.
func (s *session) twoEngineUpgradeArgs() []string {
	args := []string{"upgrade", "nexora", s.chart, "--kube-context", s.config.Context, "-n", "nexora"}
	args = append(args, s.valueFiles()...)
	return append(args, "--set-string", "image.tag="+s.config.Tag, "--wait", "--timeout", "15m")
}
