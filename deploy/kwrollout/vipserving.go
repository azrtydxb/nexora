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

// vipSettleInterval is the poll interval of CheckVIPServing while it waits for a
// just-changed fleet to settle. It is a variable so tests can run quickly.
var vipSettleInterval = 2 * time.Second

// Settle windows of CheckVIPServing. A health gate tolerates only a brief Cilium lease
// move; after a rollback or pod restoration pods have just been recreated, so more time
// is allowed before the failure is declared.
const (
	vipGateSettle     = 20 * time.Second
	vipRollbackSettle = 90 * time.Second
)

// VIPsMayBeDownError reports that a VIP Service has no ready endpoint on the node that
// currently announces it. With externalTrafficPolicy Local such a VIP drops every query,
// and Cilium keeps the lease on that node anyway: this is how both VIPs blacked out on
// 2026-12-01 while in-cluster probes (which are not subject to Local) stayed green.
type VIPsMayBeDownError struct {
	Service, Address, Holder string
	ReadyNodes               []string
	Reason                   string
}

func (e *VIPsMayBeDownError) Error() string {
	holder := e.Holder
	if holder == "" {
		holder = "(none)"
	}
	return fmt.Sprintf("VIPS MAY BE DOWN: Service %s (VIP %s), Cilium lease holder %s: %s (nodes with a ready endpoint: %v)",
		e.Service, e.Address, holder, e.Reason, e.ReadyNodes)
}

type vipService struct{ Name, Address string }

// vipServices lists the Services that carry the client VIPs, in the approved order. The
// naming convention (nexora-dns, nexora-dns-2) is shared by every topology.
func vipServices() []vipService {
	var out []vipService
	for i, pair := range KWPairTopology() {
		name := "nexora-dns"
		if i > 0 {
			name += "-2"
		}
		out = append(out, vipService{Name: name, Address: pair.Address})
	}
	return out
}

// CheckVIPServing verifies the invariant that makes a Local VIP reachable from the LAN: every
// VIP Service has at least one ready endpoint on the node that holds its Cilium L2 announcement
// lease (kube-system lease cilium-l2announce-nexora-<service>). Probing the VIP from inside the
// cluster cannot establish this. A failure is a *VIPsMayBeDownError. settle bounds how long a
// failing check is retried while pods or the lease are still moving; zero checks once.
func (r *FleetReader) CheckVIPServing(ctx context.Context, settle time.Duration) error {
	deadline := time.Now().Add(settle)
	for {
		err := r.checkVIPServingOnce(ctx)
		var down *VIPsMayBeDownError
		if err == nil || !errors.As(err, &down) || !time.Now().Add(vipSettleInterval).Before(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(vipSettleInterval):
		}
	}
}

func (r *FleetReader) checkVIPServingOnce(ctx context.Context) error {
	for _, svc := range vipServices() {
		data, err := r.execute(ctx, nil, "get", "lease", "cilium-l2announce-nexora-"+svc.Name, "-n", "kube-system", "-o", "json")
		if err != nil {
			return &VIPsMayBeDownError{Service: svc.Name, Address: svc.Address, Reason: "the L2 announcement lease is unreadable: " + err.Error()}
		}
		var lease struct {
			Spec struct{ HolderIdentity string }
		}
		if err := json.Unmarshal(data, &lease); err != nil {
			return &VIPsMayBeDownError{Service: svc.Name, Address: svc.Address, Reason: "the L2 announcement lease is undecodable"}
		}
		holder := strings.TrimSpace(lease.Spec.HolderIdentity)
		data, err = r.execute(ctx, nil, "get", "endpointslices", "-l", "kubernetes.io/service-name="+svc.Name, "-o", "json")
		if err != nil {
			return &VIPsMayBeDownError{Service: svc.Name, Address: svc.Address, Holder: holder, Reason: "the EndpointSlices are unreadable: " + err.Error()}
		}
		var found struct{ Items []dnsEndpointSlice }
		if err := json.Unmarshal(data, &found); err != nil {
			return &VIPsMayBeDownError{Service: svc.Name, Address: svc.Address, Holder: holder, Reason: "the EndpointSlices are undecodable"}
		}
		var ready []string
		for _, slice := range found.Items {
			for _, endpoint := range slice.Endpoints {
				c := endpoint.Conditions
				if c.Ready == nil || !*c.Ready || (c.Terminating != nil && *c.Terminating) || (c.Serving != nil && !*c.Serving) {
					continue
				}
				if endpoint.NodeName != "" && !slices.Contains(ready, endpoint.NodeName) {
					ready = append(ready, endpoint.NodeName)
				}
			}
		}
		slices.Sort(ready)
		switch {
		case holder == "":
			return &VIPsMayBeDownError{Service: svc.Name, Address: svc.Address, ReadyNodes: ready, Reason: "no node holds the L2 announcement lease"}
		case !slices.Contains(ready, holder):
			return &VIPsMayBeDownError{Service: svc.Name, Address: svc.Address, Holder: holder, ReadyNodes: ready,
				Reason: "the announcing node has no ready local endpoint, so externalTrafficPolicy Local drops the traffic"}
		}
	}
	return nil
}
