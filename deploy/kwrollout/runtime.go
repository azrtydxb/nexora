package kwrollout

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"
)

// RuntimeConfig selects the existing kw installation and its engine topology. This path
// does not create a cluster or bootstrap policy: it requires a healthy installed fleet first.
type RuntimeConfig struct {
	Context, Root, Tag, Origin, ProbeHelper string
	Topology                                Topology
	Report                                  func(string)
}

// Rollout assembles the real lock, readers, authenticated health checks, DNS monitor and
// UID-safe transition for the configured topology. It refuses dirty sources.
// Supporting-resource and bootstrap subprocesses check the same lock owner via
// a private Unix socket before every Kubernetes/API call.
func Rollout(ctx context.Context, config RuntimeConfig, client *http.Client) error {
	return rolloutWith(ctx, config, client, executeCommand)
}

func rolloutWith(ctx context.Context, config RuntimeConfig, client *http.Client, execute commandRunner) error {
	switch config.Topology {
	case TopologyTwoEngine:
		return rolloutTwoEngineWith(ctx, config, client, execute)
	case TopologyPaired:
		return rolloutPairedWith(ctx, config, client, execute)
	}
	return fmt.Errorf("explicit kw topology required (%s or %s)", TopologyTwoEngine, TopologyPaired)
}

// session is the topology-independent part of a rollout: the clean committed source and tag
// checks, the retained deployment lock and its mutation guard, supporting phases run as child
// processes under that guard, and the toolbox DNS probe. Callers must close it.
type session struct {
	config                      RuntimeConfig
	execute                     commandRunner
	client                      *http.Client
	reader                      *FleetReader
	image, chart                string
	acquire, release, ownership func(context.Context) error
	progress                    func(context.Context, string)
	guard                       *mutationGuard
}

func newSession(ctx context.Context, config RuntimeConfig, client *http.Client, execute commandRunner) (*session, error) {
	if config.Context == "" || !filepath.IsAbs(config.Root) || !regexp.MustCompile(`^sha-[0-9a-f]{7}$`).MatchString(config.Tag) || config.Report == nil || client == nil {
		return nil, fmt.Errorf("explicit rollout context, source root, immutable tag, reporter and authenticated client required")
	}
	var reportMu sync.Mutex
	reporter := config.Report
	config.Report = func(message string) {
		reportMu.Lock()
		defer reportMu.Unlock()
		reporter(message)
	}
	git := func(args ...string) ([]byte, error) {
		return execute(ctx, commandSpec{Program: "git", Args: append([]string{"-C", config.Root}, args...)})
	}
	status, err := git("status", "--porcelain", "--untracked-files=normal")
	if err != nil || len(bytes.TrimSpace(status)) != 0 {
		return nil, fmt.Errorf("rollout requires a clean committed source tree")
	}
	head, err := git("rev-parse", "--short=7", "HEAD")
	if err != nil || config.Tag != "sha-"+strings.TrimSpace(string(head)) {
		return nil, fmt.Errorf("rollout image tag must name the committed source HEAD")
	}
	lock, err := NewDeploymentLock(config.Context, "nexora", "nexora")
	if err != nil {
		return nil, err
	}
	lock.execute = kubectlWith(config.Context, "nexora", execute)
	var lockMu sync.Mutex
	serialized := func(operation func(context.Context) error) func(context.Context) error {
		return func(ctx context.Context) error {
			lockMu.Lock()
			defer lockMu.Unlock()
			if err := ctx.Err(); err != nil {
				return err
			}
			return operation(ctx)
		}
	}
	s := &session{
		config: config, execute: execute, client: client,
		reader:    &FleetReader{execute: kubectlWith(config.Context, "nexora", execute)},
		image:     "ant.kw.watteel.lab/oci-hosted/azrtydxb/nexora-engine:" + config.Tag,
		chart:     filepath.Join(config.Root, "deploy/helm/nexora"),
		acquire:   serialized(lock.Acquire),
		release:   serialized(lock.Release),
		ownership: serialized(lock.Check),
	}
	s.progress = func(ctx context.Context, stage string) {
		_ = serialized(func(ctx context.Context) error { return lock.Note(ctx, stage) })(ctx) // advisory only
	}
	s.guard, err = newMutationGuard(ctx, s.ownership)
	if err != nil {
		return nil, err
	}
	return s, nil
}

func (s *session) close() { s.guard.close() }

// phase runs one supporting phase of kw-deploy.sh as a child process under the lock.
// The two-engine topology is named explicitly; the default paired phase needs no flag.
func (s *session) phase(name string) func(context.Context) error {
	return func(ctx context.Context) error {
		s.guard.setContext(ctx)
		s.progress(ctx, "phase "+name)
		s.config.Report("running guarded deployment phase: " + name)
		args := []string{filepath.Join(s.config.Root, "scripts/kw-deploy.sh"), "--skip-build", "--tag", s.config.Tag}
		if s.config.Topology == TopologyTwoEngine {
			args = append(args, "--two-engine")
		}
		command := commandSpec{Program: "bash", Args: args}
		command.Env = guardEnvironment(os.Environ(), map[string]string{
			"NEXORA_KW_CONTEXT": s.config.Context, "NEXORA_KW_API_URL": s.config.Origin,
			"NEXORA_KW_DEPLOY_PHASE": name, "NEXORA_KW_GUARD_SOCKET": s.guard.path,
		})
		if _, err := s.execute(ctx, command); err != nil {
			return fmt.Errorf("guarded %s phase failed; lock retained", name)
		}
		return ctx.Err()
	}
}

// probe runs one toolbox DNS round; record observes every transport query, including failures.
func (s *session) probe(ctx context.Context, probes []DNSProbe, record func(ProbeSample)) error {
	return remoteDNSWith(ctx, kubectlWith(s.config.Context, "nexora-dev", s.execute), s.config.ProbeHelper, probes, record)
}

// reportSample is the default probe observer: one report line per transport query.
func (s *session) reportSample(sample ProbeSample) {
	body, _ := json.Marshal(sample)
	s.config.Report("DNS sample: " + string(body))
}

// valueFiles selects the chart values of a topology. Only the paired layout adds the pair
// overlay; the two-engine layout is values-kw.yaml alone.
func (s *session) valueFiles() []string {
	args := []string{"-f", filepath.Join(s.config.Root, "deploy/kw/values-kw.yaml")}
	if s.config.Topology == TopologyPaired {
		args = append(args, "-f", filepath.Join(s.config.Root, "deploy/kw/values-pairs.yaml"))
	}
	return args
}

func rolloutPairedWith(ctx context.Context, config RuntimeConfig, client *http.Client, execute commandRunner) error {
	sess, err := newSession(ctx, config, client, execute)
	if err != nil {
		return err
	}
	defer sess.close()
	probe := func(ctx context.Context, probes []DNSProbe) error {
		return sess.probe(ctx, probes, sess.reportSample)
	}
	var bound, observed FleetSnapshot
	helmArgs := func(stage Stage) []string {
		args := []string{"--kube-context", config.Context, "-n", "nexora"}
		args = append(args, sess.valueFiles()...)
		return append(args, "--set-string", "image.tag="+config.Tag, "--set-string", "engine.pairedRollout.workload="+stage.RollingWorkload, "--set", fmt.Sprintf("engine.pairedRollout.legacySelectors=%t", stage.LegacySelectors))
	}
	render := func(ctx context.Context, stage Stage) error {
		args := append([]string{"template", "nexora", sess.chart}, helmArgs(stage)...)
		args = append(args, "--api-versions", "monitoring.coreos.com/v1", "--api-versions", "postgresql.cnpg.io/v1")
		body, err := execute(ctx, commandSpec{Program: "helm", Args: args})
		if err != nil {
			return fmt.Errorf("render stage %s failed", stage.Name)
		}
		return validateRenderedEngines(body, stage, sess.image)
	}
	// Validate every permitted stage before acquiring a production lock.
	stages := []Stage{{Name: "frozen", LegacySelectors: true}, {Name: "paired"}}
	for _, pair := range KWPairTopology() {
		for _, m := range pair.Members {
			stages = append(stages, Stage{Name: m.Workload, RollingWorkload: m.Workload})
		}
	}
	for _, stage := range stages {
		if err := render(ctx, stage); err != nil {
			return err
		}
	}
	s := steps{
		lock: sess.acquire, unlock: sess.release, ownership: sess.ownership, progress: sess.progress,
		prepare: sess.phase("support"), finalize: sess.phase("bootstrap"),
		monitorInterval: time.Second,
		checkDNS:        func(ctx context.Context) error { return probe(ctx, VIPDNSProbes()) },
		inspect: func(ctx context.Context) (bool, error) {
			var err error
			bound, err = Preflight(ctx, sess.reader, "", client, config.Origin, probe, config.Report)
			if err == nil {
				err = sess.reader.CheckNodes(ctx, bound, "")
			}
			return bound.LegacySelectors, err
		},
		health: func(ctx context.Context, gate Gate) error {
			current, err := sess.reader.inspect(ctx, sess.image, gate.Desired)
			if err != nil {
				return err
			}
			if gate.PairSelectors && current.LegacySelectors {
				return fmt.Errorf("paired selectors required at %s", gate.Name)
			}
			for _, required := range gate.Required {
				if !slices.ContainsFunc(current.Pods, func(p ServingPod) bool { return p.Workload == required }) {
					return fmt.Errorf("required workload %s missing at %s", required, gate.Name)
				}
			}
			if err := CheckBoundFleet(bound.Pods, current.Pods); err != nil {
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
		enroll: func(ctx context.Context, anchors []string) error {
			return sess.reader.enrollPairs(ctx, observed, anchors, sess.ownership)
		},
		apply: func(ctx context.Context, stage Stage) error {
			if err := sess.reader.CheckNodes(ctx, observed, ""); err != nil {
				return err
			}
			if err := render(ctx, stage); err != nil {
				return err
			}
			// Rendering and capacity inspection take time: check ownership again
			// immediately before the only controller mutation in this stage.
			if err := sess.ownership(ctx); err != nil {
				return err
			}
			stageCtx, cancel := context.WithTimeout(ctx, 16*time.Minute)
			defer cancel()
			args := append([]string{"upgrade", "nexora", sess.chart}, helmArgs(stage)...)
			// Helm 4's watcher insists that even OnDelete DaemonSets have
			// updated pods. Legacy readiness respects intentionally frozen
			// partners; our subsequent gates still require the selected image,
			// exact endpoints, persisted identity, management/config and DNS.
			args = append(args, "--force-conflicts", "--wait=legacy", "--timeout", "15m")
			config.Report("applying guarded Helm stage: " + stage.Name)
			if _, err := execute(stageCtx, commandSpec{Program: "helm", Args: args}); err != nil {
				// Helm diagnostics can include Secret manifests. Never forward
				// them; report a secret-safe kubectl diagnosis of the management plane instead.
				config.Report(diagnoseManagement(context.WithoutCancel(ctx), sess.reader.execute))
				return fmt.Errorf("Helm stage %s failed; lock retained, diagnose Helm status before recovery", stage.Name)
			}
			// Helm can report readiness while the old surge pod is still
			// draining. Wait only for the known replaced target pod to vanish;
			// do not retry or suppress any DNS/management health failure.
			for _, previous := range observed.Pods {
				if previous.Workload != stage.RollingWorkload || previous.Image == sess.image {
					continue
				}
				args := []string{"--context", config.Context, "-n", "nexora", "--request-timeout=130s", "wait", "--for=delete", "pod/" + previous.Name, "--timeout=120s"}
				if _, err := execute(stageCtx, commandSpec{Program: "kubectl", Args: args}); err != nil {
					return fmt.Errorf("old target pod did not finish draining; lock retained")
				}
			}
			return stageCtx.Err()
		},
	}
	return run(ctx, KWPairTopology(), s)
}

// validateRenderedEngines checks one paired stage render: exactly the four approved
// workloads, with only the stage's rolling workload updating by RollingUpdate.
func validateRenderedEngines(body []byte, stage Stage, image string) error {
	strategy := func(m Member) string {
		if m.Workload == stage.RollingWorkload {
			return "RollingUpdate"
		}
		return "OnDelete"
	}
	return validateEngineRender(body, image, TopologyPaired.Members(), strategy)
}

// validateEngineRender checks every rendered engine DaemonSet against the approved members of
// a topology: identity, image, state path, node pinning, capacity requests and update strategy.
// The render must contain exactly those members and no others.
func validateEngineRender(body []byte, image string, members []Member, strategyOf func(Member) string) error {
	decoder := yaml.NewDecoder(bytes.NewReader(body))
	seen := map[string]bool{}
	for {
		var doc map[string]any
		if err := decoder.Decode(&doc); err != nil {
			if err == io.EOF {
				break
			}
			return fmt.Errorf("invalid Helm rendering")
		}
		if doc["kind"] != "DaemonSet" {
			continue
		}
		data, err := json.Marshal(doc)
		if err != nil {
			return err
		}
		var ds engineDaemonSet
		if err := json.Unmarshal(data, &ds); err != nil {
			return err
		}
		var member Member
		for _, candidate := range members {
			if candidate.Workload == ds.Metadata.Name {
				member = candidate
			}
		}
		if member.Workload == "" || seen[member.Workload] {
			return fmt.Errorf("unexpected or duplicate rendered DaemonSet")
		}
		seen[member.Workload] = true
		if _, _, err := verifyEngineSpec(ds.Spec.Template.Spec, kwExpectation(member, image, true)); err != nil {
			return fmt.Errorf("rendered %s: %w", member.Workload, err)
		}
		// Validate the fixed scheduling and resource assumptions used by the
		// node capacity gate independently from Helm helper validation.
		var scheduling struct {
			Spec struct {
				UpdateStrategy struct{ Type string }
				Template       struct {
					Spec struct {
						Affinity struct {
							NodeAffinity struct {
								Required struct {
									Terms []struct {
										Expressions []struct {
											Key, Operator string
											Values        []string
										} `json:"matchExpressions"`
									} `json:"nodeSelectorTerms"`
								} `json:"requiredDuringSchedulingIgnoredDuringExecution"`
							}
						}
						Containers []struct {
							Name      string
							Resources struct{ Requests map[string]string }
						}
					}
				}
			}
		}
		if err := json.Unmarshal(data, &scheduling); err != nil {
			return err
		}
		if scheduling.Spec.UpdateStrategy.Type != strategyOf(member) {
			return fmt.Errorf("rendered stage permits the wrong rolling workloads")
		}
		terms := scheduling.Spec.Template.Spec.Affinity.NodeAffinity.Required.Terms
		if len(terms) == 0 {
			return fmt.Errorf("rendered workload is not node pinned")
		}
		for _, term := range terms {
			pinned := false
			for _, expression := range term.Expressions {
				pinned = pinned || expression.Key == "kubernetes.io/hostname" && expression.Operator == "In" && len(expression.Values) == 1 && expression.Values[0] == member.Node
			}
			if !pinned {
				return fmt.Errorf("rendered workload may schedule outside the approved node")
			}
		}
		containers := scheduling.Spec.Template.Spec.Containers
		if len(containers) != 1 || containers[0].Name != "engine" || containers[0].Resources.Requests["cpu"] != "500m" || containers[0].Resources.Requests["memory"] != "384Mi" {
			return fmt.Errorf("rendered engine requests differ from the capacity budget")
		}
	}
	if len(seen) != len(members) {
		return fmt.Errorf("rendering must contain exactly %d approved engine workloads", len(members))
	}
	return nil
}
