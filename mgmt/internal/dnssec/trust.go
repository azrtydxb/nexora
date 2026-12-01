package dnssec

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/miekg/dns"

	"github.com/piwi3910/nexora/mgmt/internal/auth"
	"github.com/piwi3910/nexora/mgmt/internal/snapshot"
	"github.com/piwi3910/nexora/mgmt/internal/store"
	"github.com/piwi3910/nexora/mgmt/internal/zone"
)

// Parent trust of split families (spec S-10, owner decision Q3).
//
// A resolver validates a child view through the DS the parent view it selects publishes, so what
// matters is the pair (parent view, child view) a client selects, not view labels. For a parent
// Nexora hosts, the pairs are computed exactly over the address space; for any other parent
// Nexora cannot see the DS and a mixed signed/unsigned family needs an operator acknowledgement.

// Errors of the parent trust checks.
var (
	// ErrTrustCells refuses a change that creates a bogus or missing-DS cell below a hosted parent.
	ErrTrustCells = errors.New("the change would leave resolvers with a bogus or missing DS for some client networks")
	// ErrMixedUnacknowledged refuses a family that mixes signed and unsigned views below a parent
	// Nexora does not host until the operator acknowledged the parent delegation.
	ErrMixedUnacknowledged = errors.New("signed and unsigned views of this family below an external parent need an operator acknowledgement of the parent delegation")
	// ErrParentHosted refuses acknowledging a parent Nexora hosts: its cells are computed instead.
	ErrParentHosted = errors.New("the parent zone is hosted here; its delegation is checked per client network, not acknowledged")
)

// CellClass is the validation outcome for the clients of one (parent view, child view) pair.
type CellClass string

// Cell classes.
const (
	// CellOK: the selected parent view publishes a DS that covers a KSK of the selected child view.
	CellOK CellClass = "ok"
	// CellMissingDS: the child view is signed, but the selected parent view publishes no DS (while
	// others do) or none that covers its KSKs.
	CellMissingDS CellClass = "missing_ds"
	// CellBogus: the child view is unsigned below a parent view that publishes a DS, so validating
	// resolvers reject its answers.
	CellBogus CellClass = "bogus"
	// CellInsecure: no secure delegation is in play (unsigned parent, or no DS anywhere); answers
	// validate as insecure consistently.
	CellInsecure CellClass = "insecure_consistent"
	// CellUnknown: the child view is a secondary whose signing Nexora does not control.
	CellUnknown CellClass = "unknown"
)

// Blocking reports whether the class makes a change refusable.
func (c CellClass) Blocking() bool { return c == CellBogus || c == CellMissingDS }

// maxCellCIDRs bounds the example prefixes of one cell.
const maxCellCIDRs = 8

// TrustCell groups every client network that selects the same parent view and child view.
type TrustCell struct {
	ParentFamilyID, ChildFamilyID uuid.UUID
	ParentName, ChildName         string
	ParentViewID, ChildViewID     uuid.UUID
	ParentView, ChildView         string // "default" or the view name
	Class                         CellClass
	Reason                        string
	// CIDRs are the first prefixes of the cell (at most eight); CIDRCount is their total number.
	CIDRs     []netip.Prefix
	CIDRCount int
}

// Parent kinds of a ParentTrust.
const (
	ParentHosted   = "hosted"
	ParentExternal = "external"
)

// ParentTrust describes the parent delegation of a family.
type ParentTrust struct {
	// Kind is ParentHosted (a primary family Nexora serves holds the delegation) or ParentExternal
	// (no such family, or one whose DS records Nexora cannot see).
	Kind   string
	ZoneID uuid.UUID // the hosted parent's default zone; zero for an external parent
	Name   string    // the hosted parent's name; empty for an external parent
	// Acknowledged is set when an operator acknowledged the external parent.
	Acknowledged   bool
	AcknowledgedBy string
	AcknowledgedAt *time.Time
	// AckRevision is the default-zone revision the operator saw.
	AckRevision int64
}

// Trust statuses.
const (
	TrustConsistent    = "consistent"
	TrustInconsistent  = "inconsistent"
	TrustUnknown       = "unknown_until_acknowledged"
	TrustAcknowledged  = "acknowledged"
	TrustNotApplicable = "not_required"
)

// TrustReport is the parent trust state of a family.
type TrustReport struct {
	FamilyID uuid.UUID
	Name     string
	Parent   ParentTrust
	// Mixed is set when active primary views of the family differ in being signed.
	Mixed bool
	// Cells are the cells below the family's hosted parent and, when the family is itself a hosted
	// parent, those of the families below it. Blocking is the subset a change must not create.
	Cells    []TrustCell
	Blocking []TrustCell
	Status   string
}

// TrustError is the refusal of a change. Cells lists the blocking cells; it matches ErrTrustCells
// or ErrMixedUnacknowledged.
type TrustError struct {
	Kind  error
	Cells []TrustCell
}

func (e *TrustError) Error() string {
	var b strings.Builder
	b.WriteString(e.Kind.Error())
	for _, c := range e.Cells {
		fmt.Fprintf(&b, "; %s %s (parent view %s) -> child view %s: %s", c.Class, c.ChildName, c.ParentView, c.ChildView, c.Reason)
		if len(c.CIDRs) > 0 {
			ss := make([]string, len(c.CIDRs))
			for i, p := range c.CIDRs {
				ss[i] = p.String()
			}
			fmt.Fprintf(&b, " [%s", strings.Join(ss, ", "))
			if c.CIDRCount > len(c.CIDRs) {
				fmt.Fprintf(&b, ", +%d more", c.CIDRCount-len(c.CIDRs))
			}
			b.WriteString("]")
		}
	}
	return b.String()
}

func (e *TrustError) Unwrap() error { return e.Kind }

// trustView is one served view of a family as the trust computation sees it.
type trustView struct {
	z      *zone.Zone
	signed bool
	ksks   []*dns.DNSKEY // active KSKs, owner = family name
}

func (v trustView) label() string {
	if v.z.ViewOf == nil {
		return "default"
	}
	return v.z.ViewName
}

// trustFamily is a family reduced to its served views: views[0] is the default, views[i] the
// i-th active named view (the matcher's view index).
type trustFamily struct {
	root  *zone.Zone
	views []trustView
	// prefixes[i-1] holds the prefixes of views[i].
	prefixes [][]netip.Prefix
}

func (f *trustFamily) split() bool { return len(f.views) > 1 }

func (f *trustFamily) allPrimary() bool {
	return !slices.ContainsFunc(f.views, func(v trustView) bool { return v.z.Kind != "primary" })
}

func (f *trustFamily) mixed() bool {
	var signed, unsigned int
	for _, v := range f.views {
		if v.z.Kind != "primary" {
			continue
		}
		if v.signed {
			signed++
		} else {
			unsigned++
		}
	}
	return signed > 0 && unsigned > 0
}

// loadTrustFamily reads the family rooted at root. state overrides the state of named views by
// ID, so a check can ask "what if this view were (de)activated".
func loadTrustFamily(ctx context.Context, tx pgx.Tx, root uuid.UUID, state map[uuid.UUID]string) (*trustFamily, error) {
	f, err := zone.LoadFamilyTx(ctx, tx, root, false)
	if err != nil {
		return nil, err
	}
	for i := range f.Views {
		if s, ok := state[f.Views[i].ID]; ok {
			f.Views[i].State = s
		}
	}
	// The twin of the engine matcher validates the matcher exactly as the engine will.
	if _, _, err := f.Matcher(); err != nil {
		return nil, err
	}
	served := append([]*zone.Zone{f.Default}, f.ActiveViews()...)
	ids := make([]uuid.UUID, len(served))
	for i, z := range served {
		ids[i] = z.ID
	}
	signed, err := signedSet(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	ksks, err := loadFamilyKSKs(ctx, tx, f.Default.ID)
	if err != nil {
		return nil, err
	}
	tf := &trustFamily{root: f.Default}
	for i, z := range served {
		v := trustView{z: z, signed: signed[z.ID]}
		for _, k := range ksks {
			if k.ViewID == z.ID {
				v.ksks = append(v.ksks, k.dnskey(f.Default.Name, z.SOA.TTL))
			}
		}
		tf.views = append(tf.views, v)
		if i > 0 {
			tf.prefixes = append(tf.prefixes, z.MatchCIDRs)
		}
	}
	return tf, nil
}

// familyRootOf returns the default zone ID of the family zone id belongs to.
func familyRootOf(ctx context.Context, q querier, id uuid.UUID) (uuid.UUID, error) {
	var root uuid.UUID
	if err := q.QueryRow(ctx, "SELECT COALESCE(view_of, id) FROM zones WHERE id = $1", id).Scan(&root); err != nil {
		return uuid.Nil, fmt.Errorf("zone %s: %w", id, store.MapError(err))
	}
	return root, nil
}

type hostedZone struct {
	id   uuid.UUID
	name string
}

// hostedAncestor returns the default zone with the longest name above name, if any.
func hostedAncestor(ctx context.Context, q querier, name string) (*hostedZone, error) {
	var names []string
	labels := dns.SplitDomainName(name)
	for i := 1; i < len(labels); i++ {
		names = append(names, strings.ToLower(strings.Join(labels[i:], "."))+".")
	}
	if len(labels) > 0 {
		names = append(names, ".")
	}
	if len(names) == 0 {
		return nil, nil
	}
	rows, err := q.Query(ctx, "SELECT id, lower(name) FROM zones WHERE view_of IS NULL AND lower(name) = ANY($1)", names)
	if err != nil {
		return nil, store.MapError(err)
	}
	found, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (hostedZone, error) {
		var h hostedZone
		return h, r.Scan(&h.id, &h.name)
	})
	if err != nil {
		return nil, store.MapError(err)
	}
	var best *hostedZone
	for i := range found {
		if best == nil || len(found[i].name) > len(best.name) {
			best = &found[i]
		}
	}
	return best, nil
}

// hostedChildren returns the default zones whose nearest hosted ancestor is name.
func hostedChildren(ctx context.Context, q querier, id uuid.UUID, name string) ([]hostedZone, error) {
	name = strings.ToLower(name)
	rows, err := q.Query(ctx, `SELECT id, lower(name) FROM zones WHERE view_of IS NULL AND id <> $1
		AND ($2 = '.' OR right(lower(name), length($2) + 1) = '.' || $2)`, id, name)
	if err != nil {
		return nil, store.MapError(err)
	}
	cands, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (hostedZone, error) {
		var h hostedZone
		return h, r.Scan(&h.id, &h.name)
	})
	if err != nil {
		return nil, store.MapError(err)
	}
	var out []hostedZone
	for _, c := range cands {
		if !dns.IsSubDomain(name, c.name) || c.name == name {
			continue
		}
		nested := slices.ContainsFunc(cands, func(d hostedZone) bool {
			return d.id != c.id && d.name != c.name && dns.IsSubDomain(d.name, c.name)
		})
		if !nested {
			out = append(out, c)
		}
	}
	slices.SortFunc(out, func(a, b hostedZone) int { return strings.Compare(a.name, b.name) })
	return out, nil
}

// loadDS returns the DS records the parent view publishes at the child's name.
func loadDS(ctx context.Context, q querier, parentViewID uuid.UUID, child string) ([]*dns.DS, error) {
	rows, err := q.Query(ctx, "SELECT rdata FROM zone_records WHERE zone_id = $1 AND lower(owner) = $2 AND rtype = $3",
		parentViewID, strings.ToLower(dns.CanonicalName(child)), int32(dns.TypeDS))
	if err != nil {
		return nil, store.MapError(err)
	}
	texts, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, store.MapError(err)
	}
	var out []*dns.DS
	for _, t := range texts {
		rr, err := dns.NewRR(fmt.Sprintf("%s 3600 IN DS %s", dns.CanonicalName(child), t))
		if err != nil {
			continue // an unparsable DS validates nothing; the zone service rejects them on write
		}
		if ds, ok := rr.(*dns.DS); ok {
			out = append(out, ds)
		}
	}
	return out, nil
}

// covers reports whether some DS of dss matches some key of keys.
func covers(dss []*dns.DS, keys []*dns.DNSKEY) bool {
	for _, ds := range dss {
		for _, k := range keys {
			if c := k.ToDS(ds.DigestType); c != nil && c.KeyTag == ds.KeyTag && c.Algorithm == ds.Algorithm && strings.EqualFold(c.Digest, ds.Digest) {
				return true
			}
		}
	}
	return false
}

// classify returns the class of the pair (parent view p, child view c); dss are the DS records p
// publishes at the child's name and anyDS says whether any active view of the parent does.
func classify(p, c trustView, dss []*dns.DS, anyDS bool) (CellClass, string) {
	switch {
	case c.z.Kind != "primary":
		return CellUnknown, "the child view is a secondary; its signing is not controlled here"
	case !p.signed:
		return CellInsecure, "the parent view is unsigned"
	case len(dss) > 0 && !c.signed:
		return CellBogus, "the child view is unsigned but the parent view publishes a DS"
	case len(dss) > 0 && covers(dss, c.ksks):
		return CellOK, "the parent DS covers a KSK of the child view"
	case len(dss) > 0:
		return CellMissingDS, "the parent DS matches no KSK of the child view"
	case !c.signed:
		return CellInsecure, "neither the child view nor its parent view has a DS"
	case anyDS:
		return CellMissingDS, "other parent views publish a DS for the child but this one does not"
	default:
		return CellInsecure, "the child is signed but no parent view publishes a DS yet"
	}
}

// pfx is one matcher prefix in the combined walk. side 0 is the parent matcher, 1 the child
// matcher, 2 a barrier (the IPv4-mapped range, which both matchers answer through IPv4).
type pfx struct {
	p    netip.Prefix
	side int
	view int
}

type pair struct{ parent, child int }

type pairAcc struct {
	count int
	cidrs []netip.Prefix
}

// mappedRange is ::ffff:0:0/96: clients in it are looked up as IPv4, so the IPv6 walk skips it.
var mappedRange = netip.MustParsePrefix("::ffff:0:0/96")

// enumeratePairs walks the address space once per IP family and returns, for every pair of
// (parent view, child view) selected by some address, the prefixes of that cell. It merges the two
// matchers' prefix sets in one recursive descent: a node is a leaf, selecting one pair, when no
// prefix of either matcher lies strictly inside it, so the result is exact and its size is
// bounded by the number of prefixes times the address width.
func enumeratePairs(parent, child [][]netip.Prefix) map[pair]*pairAcc {
	out := map[pair]*pairAcc{}
	enumerateLeaves(parent, child, func(p netip.Prefix, pv, cv int) {
		a := out[pair{pv, cv}]
		if a == nil {
			a = &pairAcc{}
			out[pair{pv, cv}] = a
		}
		a.count++
		if len(a.cidrs) < maxCellCIDRs {
			a.cidrs = append(a.cidrs, p)
		}
	})
	return out
}

// enumerateLeaves calls emit for every prefix of the partition of the address space in which both
// matchers select one view each (0 is the default view).
func enumerateLeaves(parent, child [][]netip.Prefix, emit func(p netip.Prefix, parentView, childView int)) {
	var v4, v6 []pfx
	add := func(lists [][]netip.Prefix, side int) {
		for i, l := range lists {
			for _, p := range l {
				p = p.Masked()
				if p.Addr().Is4() {
					v4 = append(v4, pfx{p, side, i + 1})
				} else {
					v6 = append(v6, pfx{p, side, i + 1})
				}
			}
		}
	}
	add(parent, 0)
	add(child, 1)
	v6 = append(v6, pfx{mappedRange, 2, 0})
	walk(netip.PrefixFrom(netip.IPv4Unspecified(), 0), v4, 0, 0, emit)
	walk(netip.PrefixFrom(netip.IPv6Unspecified(), 0), v6, 0, 0, emit)
}

func walk(p netip.Prefix, items []pfx, cp, cc int, emit func(netip.Prefix, int, int)) {
	var inside []pfx
	for _, it := range items {
		if it.p.Bits() > p.Bits() {
			inside = append(inside, it)
			continue
		}
		switch it.side {
		case 0:
			cp = it.view
		case 1:
			cc = it.view
		default:
			return
		}
	}
	if len(inside) == 0 {
		emit(p, cp, cc)
		return
	}
	var l, r []pfx
	for _, it := range inside {
		if bitAt(it.p.Addr(), p.Bits()) == 0 {
			l = append(l, it)
		} else {
			r = append(r, it)
		}
	}
	lp, rp := halves(p)
	walk(lp, l, cp, cc, emit)
	walk(rp, r, cp, cc, emit)
}

func bitAt(a netip.Addr, i int) byte {
	b := a.AsSlice()
	return (b[i/8] >> (7 - uint(i%8))) & 1
}

func halves(p netip.Prefix) (left, right netip.Prefix) {
	b := p.Addr().AsSlice()
	left = netip.PrefixFrom(p.Addr(), p.Bits()+1)
	b[p.Bits()/8] |= 1 << (7 - uint(p.Bits()%8))
	a, _ := netip.AddrFromSlice(b)
	return left, netip.PrefixFrom(a, p.Bits()+1)
}

// cellsBetween classifies every selected pair of the hosted parent family and its child family.
func cellsBetween(ctx context.Context, q querier, parent, child *trustFamily) ([]TrustCell, error) {
	pairs := enumeratePairs(parent.prefixes, child.prefixes)
	dss := make([][]*dns.DS, len(parent.views))
	anyDS := false
	for i, v := range parent.views {
		var err error
		if dss[i], err = loadDS(ctx, q, v.z.ID, child.root.Name); err != nil {
			return nil, err
		}
		anyDS = anyDS || len(dss[i]) > 0
	}
	keys := make([]pair, 0, len(pairs))
	for k := range pairs {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b pair) int {
		if a.parent != b.parent {
			return a.parent - b.parent
		}
		return a.child - b.child
	})
	cells := make([]TrustCell, 0, len(keys))
	for _, k := range keys {
		acc := pairs[k]
		p, c := parent.views[k.parent], child.views[k.child]
		class, reason := classify(p, c, dss[k.parent], anyDS)
		cells = append(cells, TrustCell{
			ParentFamilyID: parent.root.ID, ChildFamilyID: child.root.ID, ParentName: parent.root.Name, ChildName: child.root.Name,
			ParentViewID: p.z.ID, ChildViewID: c.z.ID, ParentView: p.label(), ChildView: c.label(),
			Class: class, Reason: reason, CIDRs: acc.cidrs, CIDRCount: acc.count,
		})
	}
	return cells, nil
}

// evaluateTrust computes the trust report of the family rooted at root. state overrides the
// state of named views of that family by ID.
func evaluateTrust(ctx context.Context, tx pgx.Tx, root uuid.UUID, state map[uuid.UUID]string) (*TrustReport, error) {
	fam, err := loadTrustFamily(ctx, tx, root, state)
	if err != nil {
		return nil, err
	}
	rep := &TrustReport{FamilyID: root, Name: fam.root.Name, Mixed: fam.mixed(), Cells: []TrustCell{}, Blocking: []TrustCell{}}
	anc, err := hostedAncestor(ctx, tx, fam.root.Name)
	if err != nil {
		return nil, err
	}
	var parentFam *trustFamily
	if anc != nil {
		if parentFam, err = loadTrustFamily(ctx, tx, anc.id, nil); err != nil {
			return nil, err
		}
		if !parentFam.allPrimary() {
			parentFam = nil // its DS records are transferred, not stored here
		}
	}
	if parentFam == nil {
		rep.Parent = ParentTrust{Kind: ParentExternal}
		if anc != nil {
			rep.Parent.Name = anc.name
		}
		var by string
		var at time.Time
		err := tx.QueryRow(ctx, "SELECT acknowledged_by, acknowledged_at, revision FROM zone_family_parent_acks WHERE family_id = $1", root).
			Scan(&by, &at, &rep.Parent.AckRevision)
		switch {
		case err == nil:
			rep.Parent.Acknowledged, rep.Parent.AcknowledgedBy, rep.Parent.AcknowledgedAt = true, by, &at
		case !errors.Is(err, pgx.ErrNoRows):
			return nil, store.MapError(err)
		}
		switch {
		case rep.Parent.Acknowledged:
			rep.Status = TrustAcknowledged
		case rep.Mixed:
			rep.Status = TrustUnknown
		default:
			rep.Status = TrustNotApplicable
		}
	} else {
		rep.Parent = ParentTrust{Kind: ParentHosted, ZoneID: parentFam.root.ID, Name: parentFam.root.Name}
		if fam.split() || parentFam.split() {
			cells, err := cellsBetween(ctx, tx, parentFam, fam)
			if err != nil {
				return nil, err
			}
			rep.Cells = append(rep.Cells, cells...)
		}
	}
	if fam.allPrimary() {
		kids, err := hostedChildren(ctx, tx, root, fam.root.Name)
		if err != nil {
			return nil, err
		}
		for _, k := range kids {
			cf, err := loadTrustFamily(ctx, tx, k.id, nil)
			if err != nil {
				return nil, err
			}
			if !fam.split() && !cf.split() {
				continue
			}
			cells, err := cellsBetween(ctx, tx, fam, cf)
			if err != nil {
				return nil, err
			}
			rep.Cells = append(rep.Cells, cells...)
		}
	}
	for _, c := range rep.Cells {
		if c.Class.Blocking() {
			rep.Blocking = append(rep.Blocking, c)
		}
	}
	if rep.Parent.Kind == ParentHosted {
		rep.Status = TrustConsistent
		if len(rep.Cells) == 0 {
			rep.Status = TrustNotApplicable
		}
		if len(rep.Blocking) > 0 {
			rep.Status = TrustInconsistent
		}
	}
	return rep, nil
}

// FamilyTrust returns the parent trust report of the family zone familyID (a default or one of
// its views) belongs to.
func (s *Service) FamilyTrust(ctx context.Context, familyID uuid.UUID) (*TrustReport, error) {
	tx, err := s.Store.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, store.MapError(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	root, err := familyRootOf(ctx, tx, familyID)
	if err != nil {
		return nil, err
	}
	return evaluateTrust(ctx, tx, root, nil)
}

// AcknowledgeExternalParent records that the operator verified the delegation of the family's
// external parent for every resolver context, at the default zone's revision. It is audited as
// acknowledgeExternalParent. A hosted parent is refused with ErrParentHosted. The
// acknowledgement stays until the family is deleted; it lets mixed signed/unsigned views exist.
func (s *Service) AcknowledgeExternalParent(ctx context.Context, actor auth.Actor, familyID uuid.UUID, revision int64) error {
	_, err := snapshot.Mutate(ctx, s.Store, s.Zones.Build, actor, func(tx pgx.Tx) (auth.Change, error) {
		root, err := zone.LockFamilyTx(ctx, tx, familyID)
		if err != nil {
			return auth.Change{}, err
		}
		def, err := zone.LoadZoneTx(ctx, tx, root, false)
		if err != nil {
			return auth.Change{}, err
		}
		if def.Revision != revision {
			return auth.Change{}, fmt.Errorf("zone revision %d is stale (current %d): %w", revision, def.Revision, store.ErrConflict)
		}
		rep, err := evaluateTrust(ctx, tx, root, nil)
		if err != nil {
			return auth.Change{}, err
		}
		if rep.Parent.Kind != ParentExternal {
			return auth.Change{}, ErrParentHosted
		}
		_, err = tx.Exec(ctx, `INSERT INTO zone_family_parent_acks (family_id, acknowledged_by, revision) VALUES ($1, $2, $3)
			ON CONFLICT (family_id) DO UPDATE SET acknowledged_by = EXCLUDED.acknowledged_by, acknowledged_at = now(), revision = EXCLUDED.revision`,
			root, actor.Name, revision)
		if err != nil {
			return auth.Change{}, store.MapError(err)
		}
		type ack struct {
			Acknowledged bool  `json:"acknowledged"`
			Mixed        bool  `json:"mixed"`
			Revision     int64 `json:"revision,omitempty"`
		}
		return auth.Change{Action: "acknowledgeExternalParent", TargetType: "zone", TargetID: root.String(),
			Before: ack{Acknowledged: rep.Parent.Acknowledged, Mixed: rep.Mixed, Revision: rep.Parent.AckRevision},
			After:  ack{Acknowledged: true, Mixed: rep.Mixed, Revision: revision}}, nil
	})
	return err
}

// trustGuard compares the trust state of a family before and after a DNSSEC change made in one
// transaction and refuses transitions into a bad state (states that already were bad stay
// changeable, so the operator can repair them).
type trustGuard struct {
	root        uuid.UUID
	before      map[string]bool
	mixedBefore bool
}

func cellKey(c TrustCell) string {
	return c.ChildFamilyID.String() + "/" + c.ParentViewID.String() + "/" + c.ChildViewID.String()
}

// beginTrustGuard takes the family lock of zoneID and records its trust state.
func beginTrustGuard(ctx context.Context, tx pgx.Tx, zoneID uuid.UUID) (*trustGuard, error) {
	root, err := zone.LockFamilyTx(ctx, tx, zoneID)
	if err != nil {
		return nil, err
	}
	rep, err := evaluateTrust(ctx, tx, root, nil)
	if err != nil {
		return nil, err
	}
	g := &trustGuard{root: root, before: map[string]bool{}, mixedBefore: rep.Mixed}
	for _, c := range rep.Blocking {
		g.before[cellKey(c)] = true
	}
	return g, nil
}

// finish re-evaluates the family after the change and refuses new blocking cells and a new mixed
// state below an unacknowledged external parent.
func (g *trustGuard) finish(ctx context.Context, tx pgx.Tx) error {
	rep, err := evaluateTrust(ctx, tx, g.root, nil)
	if err != nil {
		return err
	}
	var fresh []TrustCell
	for _, c := range rep.Blocking {
		if !g.before[cellKey(c)] {
			fresh = append(fresh, c)
		}
	}
	if len(fresh) > 0 {
		return &TrustError{Kind: ErrTrustCells, Cells: fresh}
	}
	if rep.Parent.Kind == ParentExternal && rep.Mixed && !g.mixedBefore && !rep.Parent.Acknowledged {
		return &TrustError{Kind: ErrMixedUnacknowledged}
	}
	return nil
}

// CheckActivationTrust refuses activating the staged view viewID when that would create a bogus
// or missing-DS cell below a hosted parent (the error lists the cells) or, below an external
// parent, a family mixing signed and unsigned views without an acknowledgement
// (ErrMixedUnacknowledged). It may run before or after the view's state changed inside tx: the
// view is evaluated as active either way. It takes the family lock.
//
// debt: zone.Service.ActivateView does not call it yet; wire it next to validateFamilyTx.
func CheckActivationTrust(ctx context.Context, tx pgx.Tx, viewID uuid.UUID) error {
	root, err := zone.LockFamilyTx(ctx, tx, viewID)
	if err != nil {
		return err
	}
	before, err := evaluateTrust(ctx, tx, root, map[uuid.UUID]string{viewID: zone.ZoneStateStaged})
	if err != nil {
		return err
	}
	after, err := evaluateTrust(ctx, tx, root, map[uuid.UUID]string{viewID: zone.ZoneStateActive})
	if err != nil {
		return err
	}
	var fresh []TrustCell
	for _, c := range after.Blocking {
		if c.ChildViewID == viewID || c.ParentViewID == viewID {
			fresh = append(fresh, c)
		}
	}
	if len(fresh) > 0 {
		return &TrustError{Kind: ErrTrustCells, Cells: fresh}
	}
	if after.Parent.Kind == ParentExternal && after.Mixed && !before.Mixed && !after.Parent.Acknowledged {
		return &TrustError{Kind: ErrMixedUnacknowledged}
	}
	return nil
}
