package kwrollout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// podRestorer recreates engine pods that do not match their DaemonSet's current template.
// OnDelete DaemonSets never replace a pod when the template changes, so after a helm rollback
// the pods of the failed upgrade keep running with their old (possibly unlabelled) template
// and the VIP Services stop selecting them. This is the 2026-12-01 blackout: helm rollback
// restored templates, not pods.
type podRestorer struct {
	execute func(context.Context, []byte, ...string) ([]byte, error)
	// ownership re-verifies the deployment lock immediately before each deletion.
	ownership func(context.Context) error
	// verify runs after each recreated pod is Ready, before the next pod is touched.
	verify  func(context.Context) error
	report  func(string)
	poll    time.Duration
	timeout time.Duration
}

type revisionedPod struct {
	Metadata kubeMetadata
	Spec     struct{ NodeName string }
	Status   struct {
		Conditions []struct{ Type, Status string }
	}
}

func (p revisionedPod) ready() bool {
	for _, c := range p.Status.Conditions {
		if c.Type == "Ready" {
			return c.Status == "True"
		}
	}
	return false
}

type engineDaemonSetRevision struct {
	Metadata kubeMetadata
	Spec     struct {
		UpdateStrategy struct{ Type string }
	}
	Status struct{ ObservedGeneration int64 }
}

// stalePod is one pod whose controller-revision-hash differs from its DaemonSet's current one.
type stalePod struct{ DaemonSet, Pod, Node, Hash, Current string }

var errUnobserved = errors.New("DaemonSet has not observed its latest template yet")

// stale lists the OnDelete engine pods that differ from the current template, in stable order.
// The current revision of a DaemonSet is its owned ControllerRevision with the highest revision
// number (a rollback bumps the matching old revision to the top).
func (p podRestorer) stale(ctx context.Context) ([]stalePod, error) {
	var sets struct{ Items []engineDaemonSetRevision }
	if err := p.get(ctx, &sets, "get", "daemonsets", "-l", "app.kubernetes.io/instance=nexora,app.kubernetes.io/name=nexora-engine", "-o", "json"); err != nil {
		return nil, err
	}
	var revisions struct {
		Items []struct {
			Metadata kubeMetadata
			Revision int64
		}
	}
	if err := p.get(ctx, &revisions, "get", "controllerrevisions", "-o", "json"); err != nil {
		return nil, err
	}
	var pods struct{ Items []revisionedPod }
	if err := p.get(ctx, &pods, "get", "pods", "-l", "app.kubernetes.io/name=nexora-engine,app.kubernetes.io/instance=nexora", "-o", "json"); err != nil {
		return nil, err
	}
	var out []stalePod
	for _, ds := range sets.Items {
		if ds.Spec.UpdateStrategy.Type != "OnDelete" {
			continue // the DaemonSet controller replaces the pods of a RollingUpdate set itself
		}
		if ds.Status.ObservedGeneration < ds.Metadata.Generation {
			return nil, fmt.Errorf("%s: %w", ds.Metadata.Name, errUnobserved)
		}
		current, best := "", int64(-1)
		for _, cr := range revisions.Items {
			owned := slices.ContainsFunc(cr.Metadata.OwnerReferences, func(o kubeOwner) bool { return o.Kind == "DaemonSet" && o.UID == ds.Metadata.UID })
			if owned && cr.Revision > best {
				best = cr.Revision
				current = cr.Metadata.Labels["controller-revision-hash"]
				if current == "" {
					current = strings.TrimPrefix(cr.Metadata.Name, ds.Metadata.Name+"-")
				}
			}
		}
		if current == "" {
			return nil, fmt.Errorf("DaemonSet %s has no readable current revision", ds.Metadata.Name)
		}
		for _, pod := range pods.Items {
			owned := slices.ContainsFunc(pod.Metadata.OwnerReferences, func(o kubeOwner) bool { return o.Kind == "DaemonSet" && o.UID == ds.Metadata.UID })
			if owned && pod.Metadata.DeletionTimestamp == nil && pod.Metadata.Labels["controller-revision-hash"] != current {
				out = append(out, stalePod{ds.Metadata.Name, pod.Metadata.Name, pod.Spec.NodeName, pod.Metadata.Labels["controller-revision-hash"], current})
			}
		}
	}
	slices.SortFunc(out, func(a, b stalePod) int { return strings.Compare(a.DaemonSet+"/"+a.Pod, b.DaemonSet+"/"+b.Pod) })
	return out, nil
}

func (p podRestorer) get(ctx context.Context, out any, args ...string) error {
	data, err := p.execute(ctx, nil, args...)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

// restore recreates every stale pod, one at a time. Each replacement must be Ready on its
// node, and verify must pass, before the next pod is deleted. It never touches a pod that
// already matches its DaemonSet. A failure leaves the remaining pods alone.
func (p podRestorer) restore(ctx context.Context) error {
	stale, err := p.waitStale(ctx)
	if err != nil {
		return err
	}
	if len(stale) == 0 {
		p.report("all engine pods already match their DaemonSet templates")
		return nil
	}
	for _, s := range stale {
		if err := p.ownership(ctx); err != nil {
			return fmt.Errorf("ownership before restoring %s: %w", s.Pod, err)
		}
		p.report(fmt.Sprintf("restoring %s: revision %q differs from current %q of %s; recreating it", s.Pod, s.Hash, s.Current, s.DaemonSet))
		if _, err := p.execute(ctx, nil, "delete", "pod", s.Pod, "--wait=false"); err != nil {
			return fmt.Errorf("delete stale pod %s: %w", s.Pod, err)
		}
		if err := p.waitReplaced(ctx, s); err != nil {
			return fmt.Errorf("replacement of %s: %w", s.Pod, err)
		}
		if err := p.verify(ctx); err != nil {
			return fmt.Errorf("verification after restoring %s: %w", s.Pod, err)
		}
	}
	left, err := p.stale(ctx)
	if err != nil {
		return err
	}
	if len(left) > 0 {
		return fmt.Errorf("%d engine pod(s) still differ from their DaemonSet template, first %s", len(left), left[0].Pod)
	}
	return nil
}

// waitStale reads the stale set, waiting for DaemonSet controllers that have not yet observed
// the rolled-back template.
func (p podRestorer) waitStale(ctx context.Context) ([]stalePod, error) {
	deadline := time.Now().Add(p.timeout)
	for {
		stale, err := p.stale(ctx)
		if !errors.Is(err, errUnobserved) || !time.Now().Add(p.poll).Before(deadline) {
			return stale, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(p.poll):
		}
	}
}

// waitReplaced waits until the deleted pod is gone and its DaemonSet has a Ready pod of the
// current revision on the same node.
func (p podRestorer) waitReplaced(ctx context.Context, s stalePod) error {
	deadline := time.Now().Add(p.timeout)
	for {
		var pods struct{ Items []revisionedPod }
		if err := p.get(ctx, &pods, "get", "pods", "-l", "app.kubernetes.io/name=nexora-engine,app.kubernetes.io/instance=nexora", "-o", "json"); err != nil {
			return err
		}
		gone, replaced := true, false
		for _, pod := range pods.Items {
			if pod.Metadata.Name == s.Pod {
				gone = false
			}
			if pod.Spec.NodeName == s.Node && pod.Metadata.Name != s.Pod && pod.Metadata.DeletionTimestamp == nil &&
				pod.Metadata.Labels["controller-revision-hash"] == s.Current && pod.ready() {
				replaced = true
			}
		}
		if gone && replaced {
			return nil
		}
		if !time.Now().Add(p.poll).Before(deadline) {
			return fmt.Errorf("no Ready pod of revision %s on %s after %s (old pod gone=%t)", s.Current, s.Node, p.timeout, gone)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(p.poll):
		}
	}
}
