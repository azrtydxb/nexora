package kwrollout

import (
	"fmt"
	"slices"
)

// Topology names an approved kw engine layout. The default is the paired layout
// (values-pairs.yaml on top of values-kw.yaml): four engines with failover pairs, as the
// owner decided on 2026-12-01. Two engines, one per client VIP (values-kw.yaml alone), is an
// explicit opt-in (--two-engine). The zero value means paired, which is the layout the paired
// migration code was written against.
type Topology string

const (
	TopologyTwoEngine Topology = "two-engine"
	TopologyPaired    Topology = "paired"
)

// ParseTopology accepts only the two named layouts.
func ParseTopology(name string) (Topology, error) {
	switch Topology(name) {
	case TopologyTwoEngine, TopologyPaired:
		return Topology(name), nil
	}
	return "", fmt.Errorf("unknown kw topology %q (want %s or %s)", name, TopologyTwoEngine, TopologyPaired)
}

// VIP binds one client address to the engine members allowed to serve it.
type VIP struct {
	Name, Address string
	Members       []Member
}

// VIPs returns the approved address-to-member mapping for this topology. Both
// topologies serve the same two addresses; only the members behind them differ.
func (t Topology) VIPs() []VIP {
	if t == TopologyTwoEngine {
		return []VIP{
			{Name: "dns136", Address: "192.168.10.136", Members: []Member{{Workload: "nexora-engine-a", Node: "master-12"}}},
			{Name: "dns139", Address: "192.168.10.139", Members: []Member{{Workload: "nexora-engine-b", Node: "master-13"}}},
		}
	}
	var vips []VIP
	for _, pair := range KWPairTopology() {
		vips = append(vips, VIP{Name: pair.Name, Address: pair.Address, Members: slices.Clone(pair.Members[:])})
	}
	return vips
}

// Members lists every engine workload of the topology, in approved order.
func (t Topology) Members() []Member {
	var members []Member
	for _, vip := range t.VIPs() {
		members = append(members, vip.Members...)
	}
	return members
}

// Nodes lists the distinct nodes that must host an engine of this topology, sorted.
func (t Topology) Nodes() []string {
	var nodes []string
	for _, m := range t.Members() {
		if !slices.Contains(nodes, m.Node) {
			nodes = append(nodes, m.Node)
		}
	}
	slices.Sort(nodes)
	return nodes
}

// ConformsTo reports whether a verified fleet has exactly the topology's members and VIP
// selectors: four paired members with failover-pair selectors, or two engines selected by instance.
func (s FleetSnapshot) ConformsTo(t Topology) bool {
	if t == TopologyTwoEngine {
		return s.LegacySelectors && len(s.Pods) == 2 && s.Topology == TopologyTwoEngine
	}
	return !s.LegacySelectors && len(s.Pods) == 4 && s.Topology == TopologyPaired
}
