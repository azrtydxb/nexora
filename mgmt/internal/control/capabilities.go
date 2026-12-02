package control

import (
	"context"
	"log/slog"
	"slices"
	"sort"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/piwi3910/nexora/mgmt/internal/store"
)

// CapSplitDNSV1 is the capability of engines and management instances that understand split-horizon
// DNS views.
const CapSplitDNSV1 = "split_dns.v1"

// ManagementCapabilities are the capabilities this management binary advertises in its heartbeat.
var ManagementCapabilities = []string{CapSplitDNSV1}

// instanceLiveWindow is how recent a heartbeat must be for a management instance to count as live
// (the heartbeat interval is 5 s; engines use the same 15 s for "connected").
const instanceLiveWindow = "15 seconds"

// Blocker kinds.
const (
	BlockerEngine   = "engine"
	BlockerInstance = "instance"
)

// Blocker is an engine or management instance that lacks a capability.
type Blocker struct {
	Kind    string // BlockerEngine or BlockerInstance
	ID      string // engine UUID or management instance id
	Name    string // engine node name; empty for instances
	Missing []string
}

// normalizeCapabilities returns a non-nil, sorted, de-duplicated copy for storage.
func normalizeCapabilities(in []string) []string {
	out := make([]string, 0, len(in))
	for _, c := range in {
		if c != "" && !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	sort.Strings(out)
	return out
}

// missingCapabilities returns the required capabilities that have is missing.
func missingCapabilities(required, have []string) []string {
	var missing []string
	for _, r := range required {
		if !slices.Contains(have, r) {
			missing = append(missing, r)
		}
	}
	return missing
}

// SplitDNSCompatible returns what lacks CapSplitDNSV1: non-deleted, non-revoked engines in
// engineGroupID (every group when nil) and management instances with a recent heartbeat. Engines
// that never sent a Hello with capabilities count as lacking. An empty result means every
// participant can serve split DNS. Call it inside the activating transaction.
func SplitDNSCompatible(ctx context.Context, q store.PolicyQuerier, engineGroupID *uuid.UUID) ([]Blocker, error) {
	rows, err := q.Query(ctx, `select id, node_name from engines
		where deleted_at is null and revoked_at is null
		  and ($1::uuid is null or engine_group_id = $1)
		  and not ($2::text = any(capabilities))
		order by node_name, id`, engineGroupID, CapSplitDNSV1)
	if err != nil {
		return nil, store.MapError(err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Blocker, error) {
		b := Blocker{Kind: BlockerEngine, Missing: []string{CapSplitDNSV1}}
		err := r.Scan(&b.ID, &b.Name)
		return b, err
	})
	if err != nil {
		return nil, store.MapError(err)
	}
	rows, err = q.Query(ctx, `select id from instances
		where heartbeat_at > now() - $1::interval and not ($2::text = any(capabilities))
		order by id`, instanceLiveWindow, CapSplitDNSV1)
	if err != nil {
		return nil, store.MapError(err)
	}
	insts, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Blocker, error) {
		b := Blocker{Kind: BlockerInstance, Missing: []string{CapSplitDNSV1}}
		err := r.Scan(&b.ID)
		return b, err
	})
	if err != nil {
		return nil, store.MapError(err)
	}
	return append(out, insts...), nil
}

// recordCapabilityWithheld counts and logs (once per subscriber and version) a snapshot that was
// not offered because the subscriber lacks a required capability.
func (h *Hub) recordCapabilityWithheld(s *subscriber, version uint64, missing []string) {
	h.withheld.Add(1)
	s.mu.Lock()
	first := s.withheldVersion != version
	s.withheldVersion = version
	s.mu.Unlock()
	if first {
		slog.Warn("snapshot withheld: engine lacks required capability", "engine", s.engineID, "version", version, "missing", missing)
	}
}

// CapabilityWithheldTotal is the number of snapshot offers skipped because the engine lacked a
// required capability.
func (h *Hub) CapabilityWithheldTotal() uint64 { return h.withheld.Load() }
