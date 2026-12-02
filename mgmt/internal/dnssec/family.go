package dnssec

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/miekg/dns"

	"github.com/piwi3910/nexora/mgmt/internal/store"
	"github.com/piwi3910/nexora/mgmt/internal/zone"
)

// FamilyDSWarnThreshold is the number of DS records in a family's desired union above which the
// summary warns: registrars commonly accept only about eight.
// debt: a fixed constant; make it a setting when a registrar with a different limit shows up.
const FamilyDSWarnThreshold = 8

// ErrAlgorithmMismatch refuses enabling DNSSEC (or changing the algorithm) on a view of a split
// family when another signed view of the family uses a different algorithm (owner decision Q1):
// older validators do not cope with a DS union that mixes algorithms.
var ErrAlgorithmMismatch = errors.New("all signed views of a zone family must use the same DNSSEC algorithm")

// AlgorithmMismatchError names the views that disagree. It matches ErrAlgorithmMismatch.
type AlgorithmMismatchError struct {
	Family    string
	Requested uint8
	// Conflicts maps the label of each signed view of the family to its algorithm.
	Conflicts map[string]uint8
}

func (e *AlgorithmMismatchError) Error() string {
	var parts []string
	for v, a := range e.Conflicts {
		parts = append(parts, fmt.Sprintf("%s uses algorithm %d", v, a))
	}
	slices.Sort(parts)
	return fmt.Sprintf("%s: algorithm %d requested, but %s: %s", e.Family, e.Requested, strings.Join(parts, ", "), ErrAlgorithmMismatch)
}

func (e *AlgorithmMismatchError) Is(target error) bool { return target == ErrAlgorithmMismatch }

func viewLabel(viewName string) string {
	if viewName == "" {
		return "default view"
	}
	return "view " + viewName
}

// checkFamilyAlgorithm fails when another signed view of zoneID's family uses an algorithm other
// than alg. The caller holds the family lock.
func checkFamilyAlgorithm(ctx context.Context, tx pgx.Tx, zoneID uuid.UUID, alg uint8) error {
	rows, err := tx.Query(ctx, `SELECT COALESCE(z.view_name, ''), d.algorithm, r.name
		FROM zones me JOIN zones z ON COALESCE(z.view_of, z.id) = COALESCE(me.view_of, me.id)
		JOIN zones r ON r.id = COALESCE(z.view_of, z.id)
		JOIN zone_dnssec d ON d.zone_id = z.id AND d.enabled
		WHERE me.id = $1 AND z.id <> $1 AND d.algorithm <> $2`, zoneID, int16(alg))
	if err != nil {
		return store.MapError(err)
	}
	defer rows.Close()
	var e *AlgorithmMismatchError
	for rows.Next() {
		var name, family string
		var a int16
		if err := rows.Scan(&name, &a, &family); err != nil {
			return err
		}
		if e == nil {
			e = &AlgorithmMismatchError{Family: family, Requested: alg, Conflicts: map[string]uint8{}}
		}
		e.Conflicts[viewLabel(name)] = uint8(a)
	}
	if err := rows.Err(); err != nil {
		return store.MapError(err)
	}
	if e != nil {
		return e
	}
	return nil
}

// familyKSK is one active KSK of a signed view of a family.
type familyKSK struct {
	ViewID      uuid.UUID
	ViewName    string
	ViewState   string
	KeyID       uuid.UUID
	KeyTag      uint16
	Algorithm   uint8
	PublicKey   string
	DSState     string
	ActivatedAt time.Time
	// Newest marks the newest active KSK of its view: the key the parent should end up holding.
	Newest bool
}

func (k familyKSK) dnskey(owner string, ttl uint32) *dns.DNSKEY {
	return &dns.DNSKEY{Hdr: hdr(owner, dns.TypeDNSKEY, ttl), Flags: 257, Protocol: 3, Algorithm: k.Algorithm, PublicKey: k.PublicKey}
}

// loadFamilyKSKs returns the active KSKs of every signed view of the family rooted at root,
// ordered by view, then activation; Newest is set per view.
func loadFamilyKSKs(ctx context.Context, q querier, root uuid.UUID) ([]familyKSK, error) {
	rows, err := q.Query(ctx, `SELECT z.id, COALESCE(z.view_name, ''), z.state, k.id, k.key_tag, k.algorithm, k.public_key, k.ds_state,
			COALESCE(k.activated_at, k.published_at)
		FROM zones z JOIN zone_dnssec d ON d.zone_id = z.id AND d.enabled
		JOIN dnssec_keys k ON k.zone_id = z.id AND k.role = 'ksk' AND k.state = 'active'
		WHERE COALESCE(z.view_of, z.id) = $1
		ORDER BY z.id, COALESCE(k.activated_at, k.published_at), k.id`, root)
	if err != nil {
		return nil, store.MapError(err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (familyKSK, error) {
		var k familyKSK
		var tag, alg int32
		err := r.Scan(&k.ViewID, &k.ViewName, &k.ViewState, &k.KeyID, &tag, &alg, &k.PublicKey, &k.DSState, &k.ActivatedAt)
		k.KeyTag, k.Algorithm = uint16(tag), uint8(alg)
		return k, err
	})
	if err != nil {
		return nil, store.MapError(err)
	}
	for i := range out {
		out[i].Newest = i == len(out)-1 || out[i+1].ViewID != out[i].ViewID
	}
	return out, nil
}

// familyCDS returns the public KSKs z must publish in CDS/CDNSKEY besides its own when z is a view
// of a split family (owner decision Q2): while any signed view has a DS pending at the parent,
// every signed view publishes the union of every signed view's should-be-at-parent KSK (its
// newest active one), so a parent-side agent that replaces the DS set from any one view gets the
// complete set. It returns nil for a zone that is not part of a family with named views, and when
// no view has a DS pending (the parent is in sync; CDS is withdrawn as for a single zone).
func familyCDS(ctx context.Context, tx pgx.Tx, z *zone.Zone) ([]*dns.DNSKEY, error) {
	root := z.ID
	if z.ViewOf != nil {
		root = *z.ViewOf
	}
	var views int
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM zones WHERE view_of = $1", root).Scan(&views); err != nil {
		return nil, err
	}
	if views == 0 {
		return nil, nil
	}
	ksks, err := loadFamilyKSKs(ctx, tx, root)
	if err != nil {
		return nil, err
	}
	pending := false
	var out []*dns.DNSKEY
	for _, k := range ksks {
		if !k.Newest {
			continue
		}
		pending = pending || k.DSState == "pending"
		out = append(out, k.dnskey(z.Name, z.SOA.TTL))
	}
	if !pending {
		return nil, nil
	}
	return out, nil
}

// FamilyDS statuses of one KSK of a view.
const (
	// DSPending: an active KSK whose DS the parent does not hold yet and should (ConfirmDS pending).
	DSPending = "pending"
	// DSActive: the view's newest active KSK whose DS the parent holds.
	DSActive = "active"
	// DSRetiring: an older active KSK of a double-signature rollover; the parent may drop its DS
	// once the newer key's DS is confirmed.
	DSRetiring = "retiring"
)

// FamilyDSEntry is the DS (SHA-256) of one active KSK of a view.
type FamilyDSEntry struct {
	ViewID    uuid.UUID
	ViewName  string // "" for the default view
	KeyID     uuid.UUID
	KeyTag    uint16
	Algorithm uint8
	Status    string // DSPending | DSActive | DSRetiring
	DS        string // presentation form
}

// FamilyDSView is one view's DS entries.
type FamilyDSView struct {
	ViewID   uuid.UUID
	ViewName string
	State    string // zone.ZoneStateActive | zone.ZoneStateStaged
	Signed   bool
	Pending  []FamilyDSEntry
	Active   []FamilyDSEntry
	Retiring []FamilyDSEntry
}

// FamilyDSSummary is the family's DS state: what the parent should hold now and where each view
// stands. ConfirmDS stays per view and per key.
type FamilyDSSummary struct {
	FamilyID  uuid.UUID
	Name      string
	Algorithm uint8 // the family's one algorithm; 0 when no view is signed
	Views     []FamilyDSView
	// Desired is the DS union the parent should hold right now: the pending and active entries of
	// every signed view (presentation form, sorted, duplicates removed).
	Desired []string
	// Count is len(Desired); CountWithRetiring adds the DS records of retiring keys, which the
	// parent still holds during a rollover.
	Count, CountWithRetiring int
	Threshold                int
	// Warn is set when Count exceeds Threshold; WarnTransition when CountWithRetiring does.
	Warn, WarnTransition bool
}

// FamilyDS returns the DS summary of the family zone familyID (a default or one of its views)
// belongs to.
func (s *Service) FamilyDS(ctx context.Context, familyID uuid.UUID) (*FamilyDSSummary, error) {
	tx, err := s.Store.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, store.MapError(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	return FamilyDSTx(ctx, tx, familyID)
}

// FamilyDSTx is FamilyDS inside tx.
func FamilyDSTx(ctx context.Context, tx pgx.Tx, familyID uuid.UUID) (*FamilyDSSummary, error) {
	f, err := zone.LoadFamilyTx(ctx, tx, familyID, false)
	if err != nil {
		return nil, err
	}
	ksks, err := loadFamilyKSKs(ctx, tx, f.Default.ID)
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, 0, 1+len(f.Views))
	for _, z := range f.All() {
		ids = append(ids, z.ID)
	}
	signed, err := signedSet(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	sum := &FamilyDSSummary{FamilyID: f.Default.ID, Name: f.Default.Name, Threshold: FamilyDSWarnThreshold,
		Views: []FamilyDSView{}, Desired: []string{}}
	rows, err := tx.Query(ctx, "SELECT algorithm FROM zone_dnssec WHERE enabled AND zone_id = ANY($1) LIMIT 1", ids)
	if err != nil {
		return nil, store.MapError(err)
	}
	algs, err := pgx.CollectRows(rows, pgx.RowTo[int16])
	if err != nil {
		return nil, store.MapError(err)
	}
	if len(algs) > 0 {
		sum.Algorithm = uint8(algs[0])
	}
	desired := map[string]bool{}
	all := map[string]bool{}
	for _, z := range f.All() {
		v := FamilyDSView{ViewID: z.ID, ViewName: z.ViewName, State: z.State, Signed: signed[z.ID]}
		for _, k := range ksks {
			if k.ViewID != z.ID {
				continue
			}
			ds := k.dnskey(f.Default.Name, z.SOA.TTL).ToDS(dns.SHA256)
			if ds == nil {
				return nil, fmt.Errorf("zone %s key %s: no DS for algorithm %d", z.Name, k.KeyID, k.Algorithm)
			}
			e := FamilyDSEntry{ViewID: z.ID, ViewName: z.ViewName, KeyID: k.KeyID, KeyTag: k.KeyTag, Algorithm: k.Algorithm, DS: ds.String()}
			switch {
			case !k.Newest:
				e.Status = DSRetiring
				v.Retiring = append(v.Retiring, e)
			case k.DSState == "pending":
				e.Status = DSPending
				v.Pending = append(v.Pending, e)
				desired[e.DS] = true
			default:
				e.Status = DSActive
				v.Active = append(v.Active, e)
				desired[e.DS] = true
			}
			all[e.DS] = true
		}
		sum.Views = append(sum.Views, v)
	}
	for d := range desired {
		sum.Desired = append(sum.Desired, d)
	}
	slices.Sort(sum.Desired)
	sum.Count, sum.CountWithRetiring = len(desired), len(all)
	sum.Warn = sum.Count > sum.Threshold
	sum.WarnTransition = sum.CountWithRetiring > sum.Threshold
	return sum, nil
}

// signedSet returns which of ids have DNSSEC enabled.
func signedSet(ctx context.Context, q querier, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	rows, err := q.Query(ctx, "SELECT zone_id FROM zone_dnssec WHERE enabled AND zone_id = ANY($1)", ids)
	if err != nil {
		return nil, store.MapError(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return nil, store.MapError(err)
	}
	out := make(map[uuid.UUID]bool, len(got))
	for _, id := range got {
		out[id] = true
	}
	return out, nil
}

// rebuildSiblings rebuilds the other signed primary views of self's family so their CDS/CDNSKEY
// follow a change of self's keys (union publication). A rebuild that changes nothing writes no
// version. Zones outside a family with named views have no siblings. The caller holds the family
// lock.
func (s *Service) rebuildSiblings(ctx context.Context, tx pgx.Tx, self uuid.UUID) error {
	rows, err := tx.Query(ctx, `SELECT z.id FROM zones me JOIN zones z ON COALESCE(z.view_of, z.id) = COALESCE(me.view_of, me.id)
		JOIN zone_dnssec d ON d.zone_id = z.id AND d.enabled
		WHERE me.id = $1 AND z.id <> $1 AND z.kind = 'primary' ORDER BY z.id`, self)
	if err != nil {
		return store.MapError(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return store.MapError(err)
	}
	for _, id := range ids {
		z, err := zone.LoadZoneTx(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if _, err := zone.Rebuild(ctx, tx, s.Zones.Signer, z, zone.RebuildOptions{}, s.now()); err != nil {
			return fmt.Errorf("rebuild sibling view %s: %w", id, err)
		}
	}
	return nil
}
