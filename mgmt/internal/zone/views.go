package zone

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/miekg/dns"

	"github.com/piwi3910/nexora/mgmt/internal/auth"
	"github.com/piwi3910/nexora/mgmt/internal/snapshot"
	"github.com/piwi3910/nexora/mgmt/internal/store"
)

// Family is one logical zone: the default zone row and its named views. The default is not
// "public"; it is simply the view that serves every client no named view claims.
type Family struct {
	Default *Zone
	Views   []Zone // named views ordered by name, staged and active
}

// All returns the default followed by the named views.
func (f *Family) All() []*Zone {
	out := make([]*Zone, 0, 1+len(f.Views))
	out = append(out, f.Default)
	for i := range f.Views {
		out = append(out, &f.Views[i])
	}
	return out
}

// Split reports whether any named view is active, i.e. whether answers depend on the client.
func (f *Family) Split() bool {
	return slices.ContainsFunc(f.Views, func(v Zone) bool { return v.State == ZoneStateActive })
}

// ActiveViews returns the active named views in matcher order (view index i+1 is element i).
func (f *Family) ActiveViews() []*Zone {
	var out []*Zone
	for i := range f.Views {
		if f.Views[i].State == ZoneStateActive {
			out = append(out, &f.Views[i])
		}
	}
	return out
}

// Matcher builds the matcher of the active views. Staged views take no part: their clients still
// get the default.
func (f *Family) Matcher() (*ViewMatcher, []*Zone, error) {
	active := f.ActiveViews()
	lists := make([][]netip.Prefix, len(active))
	for i, v := range active {
		lists[i] = v.MatchCIDRs
	}
	m, err := NewViewMatcherPrefixes(lists)
	return m, active, err
}

// Select returns the view serving client addr: the active named view with the longest matching
// prefix, else the default. matched is the winning prefix (zero for the default).
func (f *Family) Select(addr netip.Addr) (z *Zone, matched netip.Prefix, err error) {
	m, active, err := f.Matcher()
	if err != nil {
		return nil, netip.Prefix{}, err
	}
	i, p := m.Match(addr)
	if i == 0 {
		return f.Default, netip.Prefix{}, nil
	}
	return active[i-1], p, nil
}

// displayName is the name of the view as operators see it.
func displayName(z *Zone) string {
	if z.ViewOf == nil {
		return "default"
	}
	return z.ViewName
}

// familyRoot is the default zone ID of z's family.
func familyRoot(z *Zone) uuid.UUID {
	if z.ViewOf != nil {
		return *z.ViewOf
	}
	return z.ID
}

// lockFamilyRoot locks the default row of the family zone id belongs to (FOR NO KEY UPDATE, so
// foreign-key key-share locks do not conflict) and returns its ID. Every family mutation takes
// this lock first, then its own rows ordered by ID, so concurrent writers to one family are
// serialised and never deadlock.
func lockFamilyRoot(ctx context.Context, tx pgx.Tx, id uuid.UUID) (uuid.UUID, error) {
	var root uuid.UUID
	err := tx.QueryRow(ctx, `SELECT r.id FROM zones z JOIN zones r ON r.id = COALESCE(z.view_of, z.id)
		WHERE z.id = $1 FOR NO KEY UPDATE OF r`, id).Scan(&root)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, fmt.Errorf("zone %s: %w", id, store.ErrNotFound)
		}
		return uuid.Nil, store.MapError(err)
	}
	return root, nil
}

// bumpConfigRevision records a family-level configuration change on the default row.
func bumpConfigRevision(ctx context.Context, tx pgx.Tx, ids ...uuid.UUID) error {
	_, err := tx.Exec(ctx, "UPDATE zones SET config_revision = config_revision + 1 WHERE id = ANY($1)", ids)
	return err
}

// loadFamilyTx reads the family of default zone root; with forUpdate it locks every row.
func loadFamilyTx(ctx context.Context, q querier, root uuid.UUID, forUpdate bool) (*Family, error) {
	def, err := loadZone(ctx, q, root, forUpdate)
	if err != nil {
		return nil, err
	}
	if def.ViewOf != nil {
		return nil, withMessage(ErrNotAFamily, fmt.Sprintf("zone %s is the view %q, not a default zone", def.ID, def.ViewName))
	}
	sql := "SELECT " + zoneColumns + zoneFrom + " WHERE z.view_of = $1 ORDER BY z.view_name"
	if forUpdate {
		sql += " FOR UPDATE OF z"
	}
	rows, err := q.Query(ctx, sql, root)
	if err != nil {
		return nil, store.MapError(err)
	}
	defer rows.Close()
	f := &Family{Default: def, Views: []Zone{}}
	for rows.Next() {
		v, err := scanZone(rows)
		if err != nil {
			return nil, err
		}
		f.Views = append(f.Views, *v)
	}
	if err := rows.Err(); err != nil {
		return nil, store.MapError(err)
	}
	return f, nil
}

// GetFamily returns the family zone id (a default or any of its views) belongs to.
func (s *Service) GetFamily(ctx context.Context, id uuid.UUID) (*Family, error) {
	var root uuid.UUID
	err := s.Store.Q(ctx).QueryRow(ctx, "SELECT COALESCE(view_of, id) FROM zones WHERE id = $1", id).Scan(&root)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("zone %s: %w", id, store.ErrNotFound)
		}
		return nil, store.MapError(err)
	}
	return loadFamilyTx(ctx, s.Store.Q(ctx), root, false)
}

// GetFamilyByName returns the family named name (absolute, any case): the default zone and its
// named views. It replaces the arbitrary-row GetZoneByName.
func (s *Service) GetFamilyByName(ctx context.Context, name string) (*Family, error) {
	var root uuid.UUID
	err := s.Store.Pool.QueryRow(ctx, "SELECT id FROM zones WHERE name = $1 AND view_of IS NULL", dns.CanonicalName(name)).Scan(&root)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("zone %s: %w", name, store.ErrNotFound)
		}
		return nil, store.MapError(err)
	}
	return loadFamilyTx(ctx, s.Store.Pool, root, false)
}

// ListViews returns the named views of default zone familyID ordered by name.
func (s *Service) ListViews(ctx context.Context, familyID uuid.UUID) ([]Zone, error) {
	f, err := s.GetFamily(ctx, familyID)
	if err != nil {
		return nil, err
	}
	return f.Views, nil
}

// CapabilityGate reports why split DNS cannot be served in engine group groupID (nil: every
// group): engines or management instances that are old, unknown or disconnected. An empty result
// means compatible. The control package supplies it (SplitDNSCompatible) and main wires it into
// Service.SplitDNSGate.
type CapabilityGate func(ctx context.Context, tx pgx.Tx, engineGroupID *uuid.UUID) ([]Blocker, error)

// checkGate runs the capability gate. A missing gate refuses: an unknown fleet is not compatible.
func (s *Service) checkGate(ctx context.Context, tx pgx.Tx, group *uuid.UUID) error {
	if s.SplitDNSGate == nil {
		return &IncompatibleError{Blockers: []Blocker{{Kind: "gate", Reason: "no split DNS capability check is configured"}}}
	}
	blockers, err := s.SplitDNSGate(ctx, tx, group)
	if err != nil {
		return err
	}
	if len(blockers) > 0 {
		return &IncompatibleError{Blockers: blockers}
	}
	return nil
}

// CreateViewInput creates a named view. The view starts staged: its clients keep getting the
// default until ActivateView.
type CreateViewInput struct {
	Name  string
	CIDRs []string
	// Kind is "primary" (default) or "secondary".
	Kind string
	// CloneFromDefault copies the default's records once (new record IDs); afterwards the view is
	// independent. Signing artifacts, journals, transfer credentials and UPDATE grants are never
	// copied. Primary views only.
	CloneFromDefault bool
	// Nameservers seed a primary view that is not cloned (apex NS records).
	Nameservers []string
	// Primaries are the upstream endpoints of a secondary view.
	Primaries []Endpoint
}

// CreateView adds a staged named view to the family of default zone familyID. The SOA timers of
// a primary view start as the default's; its serial, image and journal are its own.
func (s *Service) CreateView(ctx context.Context, actor auth.Actor, familyID uuid.UUID, in CreateViewInput) (*Zone, error) {
	name, err := validViewName(in.Name)
	if err != nil {
		return nil, err
	}
	cidrs, err := parseViewCIDRs(in.CIDRs)
	if err != nil {
		return nil, err
	}
	if in.Kind == "" {
		in.Kind = "primary"
	}
	var ns []dns.RR
	switch in.Kind {
	case "primary":
		if len(in.Primaries) > 0 {
			return nil, invalid("invalid_view", "primary views take no primaries")
		}
		if in.CloneFromDefault && len(in.Nameservers) > 0 {
			return nil, invalid("invalid_view", "a cloned view takes its nameservers from the default")
		}
	case "secondary":
		if in.CloneFromDefault || len(in.Nameservers) > 0 {
			return nil, invalid("invalid_view", "a secondary view is bootstrapped from its upstream, not cloned")
		}
		if len(in.Primaries) == 0 {
			return nil, invalid("invalid_view", "secondary views need at least one primary")
		}
		if in.Primaries, err = normEndpoints("primaries", in.Primaries); err != nil {
			return nil, err
		}
	default:
		return nil, invalid("invalid_view", fmt.Sprintf("kind %q must be primary or secondary", in.Kind))
	}
	var out *Zone
	_, err = snapshot.Mutate(ctx, s.Store, s.Build, actor, func(tx pgx.Tx) (auth.Change, error) {
		if _, err := lockFamilyRoot(ctx, tx, familyID); err != nil {
			return auth.Change{}, err
		}
		def, err := loadZone(ctx, tx, familyID, true)
		if err != nil {
			return auth.Change{}, err
		}
		if def.ViewOf != nil {
			return auth.Change{}, withMessage(ErrNotAFamily, fmt.Sprintf("zone %s is a view; create views on its default zone", def.ID))
		}
		if err := checkCanHaveViews(ctx, tx, def); err != nil {
			return auth.Change{}, err
		}
		if def.ViewCount >= MaxNamedViews {
			return auth.Change{}, withMessage(ErrTooManyViews, fmt.Sprintf("zone %s already has %d named views", def.Name, def.ViewCount))
		}
		if in.CloneFromDefault && def.Kind != "primary" {
			return auth.Change{}, withMessage(ErrNothingToClone, fmt.Sprintf("zone %s is a secondary; its records live in its transfer image", def.Name))
		}
		if err := checkPrefixesFree(ctx, tx, def.ID, uuid.Nil, cidrs); err != nil {
			return auth.Change{}, err
		}
		if err := checkKeys(ctx, tx, endpointKeys(in.Primaries)); err != nil {
			return auth.Change{}, err
		}
		if in.Kind == "primary" && !in.CloneFromDefault {
			if len(in.Nameservers) == 0 {
				return auth.Change{}, ErrNameserversNeeded
			}
			for _, n := range in.Nameservers {
				target, err := validName("nameservers", n)
				if err != nil {
					return auth.Change{}, err
				}
				ns = append(ns, &dns.NS{Hdr: dns.RR_Header{Name: def.Name, Rrtype: dns.TypeNS, Class: dns.ClassINET, Ttl: def.DefaultTTL}, Ns: target})
			}
		}
		soa := def.SOA
		if in.Kind == "secondary" {
			// Placeholder SOA until the first transfer copies the upstream's.
			soa = withDefaults(SOA{MName: def.Name, RName: def.Name})
		}
		var id uuid.UUID
		err = tx.QueryRow(ctx, `INSERT INTO zones (name, kind, default_ttl, soa_mname, soa_rname, soa_refresh, soa_retry, soa_expire,
			soa_minimum, soa_ttl, primaries, engine_group_id, view_of, view_name, state)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,'staged') RETURNING id`,
			def.Name, in.Kind, int64(def.DefaultTTL), dns.CanonicalName(soa.MName), dns.CanonicalName(soa.RName),
			int64(soa.Refresh), int64(soa.Retry), int64(soa.Expire), int64(soa.Minimum), int64(soa.TTL),
			nonNil(in.Primaries), def.EngineGroupID, def.ID, name).Scan(&id)
		if err != nil {
			return auth.Change{}, mapViewError(err)
		}
		if err := insertCIDRs(ctx, tx, def.ID, id, cidrs); err != nil {
			return auth.Change{}, err
		}
		switch {
		case in.CloneFromDefault:
			// New record IDs and revisions; DNSSEC types are not stored here, so nothing signed is copied.
			if _, err := tx.Exec(ctx, `INSERT INTO zone_records (zone_id, owner, rtype, ttl, rdata, rdata_wire)
				SELECT $1, owner, rtype, ttl, rdata, rdata_wire FROM zone_records WHERE zone_id = $2`, id, def.ID); err != nil {
				return auth.Change{}, err
			}
		default:
			for _, rr := range ns {
				if _, err := insertRecord(ctx, tx, id, rr); err != nil {
					return auth.Change{}, err
				}
			}
		}
		z, err := loadZone(ctx, tx, id, true)
		if err != nil {
			return auth.Change{}, err
		}
		if z.Kind == "primary" {
			if _, err := Rebuild(ctx, tx, s.Signer, z, RebuildOptions{Force: true}, s.now()); err != nil {
				return auth.Change{}, err
			}
		} else if err := RequestRefresh(ctx, tx, id, "create"); err != nil {
			return auth.Change{}, err
		}
		if err := bumpConfigRevision(ctx, tx, def.ID); err != nil {
			return auth.Change{}, err
		}
		if out, err = loadZone(ctx, tx, id, false); err != nil {
			return auth.Change{}, err
		}
		return auth.Change{Action: "createZoneView", TargetType: "zone", TargetID: id.String(), After: out}, nil
	})
	if err != nil {
		return nil, mapViewError(err)
	}
	return out, nil
}

// checkCanHaveViews refuses families that belong to a catalog (Q10): named views are never
// catalog members and a catalog zone itself has no views.
func checkCanHaveViews(ctx context.Context, tx pgx.Tx, def *Zone) error {
	if def.CatalogZoneID != nil {
		return withMessage(ErrViewCatalog, fmt.Sprintf("zone %s belongs to a catalog and cannot have views", def.Name))
	}
	var isCatalog bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM catalog_zones WHERE zone_id = $1)", def.ID).Scan(&isCatalog); err != nil {
		return err
	}
	if isCatalog {
		return withMessage(ErrViewCatalog, fmt.Sprintf("zone %s is a catalog zone and cannot have views", def.Name))
	}
	return nil
}

// UpdateViewInput renames a view or replaces its client prefixes, at Revision.
type UpdateViewInput struct {
	Revision int64
	Name     *string
	CIDRs    *[]string
}

// UpdateView changes the label or the client prefixes of a named view. Matcher edits bump the
// configuration revision of the view and its family, never a DNS serial.
func (s *Service) UpdateView(ctx context.Context, actor auth.Actor, viewID uuid.UUID, in UpdateViewInput) (*Zone, error) {
	var name string
	var cidrs []netip.Prefix
	var err error
	if in.Name != nil {
		if name, err = validViewName(*in.Name); err != nil {
			return nil, err
		}
	}
	if in.CIDRs != nil {
		if cidrs, err = parseViewCIDRs(*in.CIDRs); err != nil {
			return nil, err
		}
	}
	out, err := s.MutateFenced(ctx, viewID, func(tx pgx.Tx) error {
		_, err := lockFamilyRoot(ctx, tx, viewID)
		return err
	}, func(tx pgx.Tx, z *Zone) (string, any, any, RebuildOptions, error) {
		if z.ViewOf == nil {
			return "", nil, nil, RebuildOptions{}, withMessage(ErrNotAView, "the default zone has no label or client prefixes")
		}
		if z.Revision != in.Revision {
			return "", nil, nil, RebuildOptions{}, fmt.Errorf("zone revision %d is stale (current %d): %w", in.Revision, z.Revision, store.ErrConflict)
		}
		if in.Name != nil {
			if _, err := tx.Exec(ctx, "UPDATE zones SET view_name = $2 WHERE id = $1", z.ID, name); err != nil {
				return "", nil, nil, RebuildOptions{}, mapViewError(err)
			}
		}
		if in.CIDRs != nil {
			if err := checkPrefixesFree(ctx, tx, *z.ViewOf, z.ID, cidrs); err != nil {
				return "", nil, nil, RebuildOptions{}, err
			}
			if _, err := tx.Exec(ctx, "DELETE FROM zone_view_cidrs WHERE view_id = $1", z.ID); err != nil {
				return "", nil, nil, RebuildOptions{}, err
			}
			if err := insertCIDRs(ctx, tx, *z.ViewOf, z.ID, cidrs); err != nil {
				return "", nil, nil, RebuildOptions{}, err
			}
		}
		if err := bumpConfigRevision(ctx, tx, z.ID, *z.ViewOf); err != nil {
			return "", nil, nil, RebuildOptions{}, err
		}
		return "updateZoneView", z, nil, RebuildOptions{}, nil
	}, actor)
	return out, mapViewError(err)
}

// DeleteView removes a named view at revision. Its clients are served by the next matching view or
// the default from then on.
func (s *Service) DeleteView(ctx context.Context, actor auth.Actor, viewID uuid.UUID, revision int64) error {
	_, err := snapshot.Mutate(ctx, s.Store, s.Build, actor, func(tx pgx.Tx) (auth.Change, error) {
		root, err := lockFamilyRoot(ctx, tx, viewID)
		if err != nil {
			return auth.Change{}, err
		}
		z, err := loadZone(ctx, tx, viewID, true)
		if err != nil {
			return auth.Change{}, err
		}
		if z.ViewOf == nil {
			return auth.Change{}, withMessage(ErrNotAView, "a default zone is deleted with DeleteZone")
		}
		if z.Revision != revision {
			return auth.Change{}, fmt.Errorf("zone revision %d is stale (current %d): %w", revision, z.Revision, store.ErrConflict)
		}
		if err := s.DeleteZoneInTx(ctx, tx, actor, viewID); err != nil {
			return auth.Change{}, mapViewError(err)
		}
		if err := bumpConfigRevision(ctx, tx, root); err != nil {
			return auth.Change{}, err
		}
		return auth.Change{Action: "deleteZoneView", TargetType: "zone", TargetID: viewID.String(), Before: z}, nil
	})
	return mapViewError(err)
}

// ActivateView moves a staged view to active in one transaction under the family lock.
//
//   - A primary view needs a built image; a secondary view needs its first successful transfer
//     (loaded). Otherwise ErrViewNotReady.
//   - The family must satisfy the split-family rules with the view active (transfer settings and
//     bindings, spec S-8; secondary upstream keys, Q4).
//   - The capability gate must report no blockers; otherwise an *IncompatibleError
//     (ErrSplitDNSIncompatible) lists them. A Service without a gate refuses.
func (s *Service) ActivateView(ctx context.Context, actor auth.Actor, viewID uuid.UUID, revision int64) (*Zone, error) {
	out, err := s.MutateFenced(ctx, viewID, func(tx pgx.Tx) error {
		_, err := lockFamilyRoot(ctx, tx, viewID)
		return err
	}, func(tx pgx.Tx, z *Zone) (string, any, any, RebuildOptions, error) {
		fail := func(err error) (string, any, any, RebuildOptions, error) {
			return "", nil, nil, RebuildOptions{}, err
		}
		if z.ViewOf == nil {
			return fail(withMessage(ErrNotAView, "the default zone is always active"))
		}
		if z.Revision != revision {
			return fail(fmt.Errorf("zone revision %d is stale (current %d): %w", revision, z.Revision, store.ErrConflict))
		}
		if z.State != ZoneStateStaged {
			return fail(withMessage(ErrViewState, fmt.Sprintf("view %s is %s, not staged", z.ViewName, z.State)))
		}
		switch z.Kind {
		case "primary":
			var built bool
			if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM zone_images WHERE zone_id = $1)", z.ID).Scan(&built); err != nil {
				return fail(err)
			}
			if !built {
				return fail(withMessage(ErrViewNotReady, fmt.Sprintf("view %s has no built image", z.ViewName)))
			}
		default:
			if !z.Loaded {
				return fail(withMessage(ErrViewNotReady, fmt.Sprintf("secondary view %s has not completed its first transfer", z.ViewName)))
			}
		}
		if _, err := tx.Exec(ctx, "UPDATE zones SET state = 'active', config_revision = config_revision + 1 WHERE id = $1", z.ID); err != nil {
			return fail(err)
		}
		if err := bumpConfigRevision(ctx, tx, *z.ViewOf); err != nil {
			return fail(err)
		}
		if err := validateFamilyTx(ctx, tx, *z.ViewOf); err != nil {
			return fail(err)
		}
		if err := s.checkGate(ctx, tx, z.EngineGroupID); err != nil {
			return fail(err)
		}
		if s.ActivationTrust == nil {
			return fail(withMessage(ErrDNSSECTrust, "the DNSSEC trust check is not configured"))
		}
		if err := s.ActivationTrust(ctx, tx, z.ID); err != nil {
			return fail(err)
		}
		return "activateZoneView", z, nil, RebuildOptions{}, nil
	}, actor)
	return out, mapViewError(err)
}

// SetEngineGroup moves the whole family of default zone familyID to engine group groupID (nil:
// served by every group) at the default's revision, atomically under the default-row lock. A
// family with active named views also needs the capability gate to pass for the target group.
func (s *Service) SetEngineGroup(ctx context.Context, actor auth.Actor, familyID uuid.UUID, revision int64, groupID *uuid.UUID) (*Family, error) {
	var out *Family
	_, err := snapshot.Mutate(ctx, s.Store, s.Build, actor, func(tx pgx.Tx) (auth.Change, error) {
		if _, err := lockFamilyRoot(ctx, tx, familyID); err != nil {
			return auth.Change{}, err
		}
		fam, err := loadFamilyTx(ctx, tx, familyID, true)
		if err != nil {
			return auth.Change{}, err
		}
		def := fam.Default
		if err := checkCatalogManaged(ctx, tx, def); err != nil {
			return auth.Change{}, err
		}
		if def.Revision != revision {
			return auth.Change{}, fmt.Errorf("zone revision %d is stale (current %d): %w", revision, def.Revision, store.ErrConflict)
		}
		if groupID != nil {
			var one int
			err := tx.QueryRow(ctx, "SELECT 1 FROM engine_groups WHERE id = $1 FOR KEY SHARE", *groupID).Scan(&one)
			if errors.Is(err, pgx.ErrNoRows) {
				return auth.Change{}, ErrUnknownEngineGroup
			}
			if err != nil {
				return auth.Change{}, err
			}
		}
		if fam.Split() {
			if err := s.checkGate(ctx, tx, groupID); err != nil {
				return auth.Change{}, err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE zones SET engine_group_id = $2, revision = revision + 1, config_revision = config_revision + 1,
			updated_at = now() WHERE id = $1 OR view_of = $1`, familyID, groupID); err != nil {
			return auth.Change{}, mapViewError(err)
		}
		if out, err = loadFamilyTx(ctx, tx, familyID, false); err != nil {
			return auth.Change{}, err
		}
		return auth.Change{Action: "setZoneFamilyEngineGroup", TargetType: "zone", TargetID: familyID.String(), Before: fam, After: out}, nil
	})
	if err != nil {
		return nil, mapViewError(err)
	}
	return out, nil
}

// TransferBinding binds a TSIG key to one concrete view of a family for AXFR/IXFR and apex SOA
// selection (spec S-8). It never changes selection for ordinary queries, UPDATE or NOTIFY.
type TransferBinding struct {
	FamilyID uuid.UUID
	ViewID   uuid.UUID
	KeyID    uuid.UUID
}

// ListTransferBindings returns the transfer bindings of the family of zone id.
func (s *Service) ListTransferBindings(ctx context.Context, id uuid.UUID) ([]TransferBinding, error) {
	f, err := s.GetFamily(ctx, id)
	if err != nil {
		return nil, err
	}
	return listTransferBindings(ctx, s.Store.Q(ctx), f.Default.ID)
}

func listTransferBindings(ctx context.Context, q querier, root uuid.UUID) ([]TransferBinding, error) {
	rows, err := q.Query(ctx, "SELECT family_id, view_id, tsig_key_id FROM zone_view_transfer_bindings WHERE family_id = $1 ORDER BY view_id, tsig_key_id", root)
	if err != nil {
		return nil, store.MapError(err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (TransferBinding, error) {
		var b TransferBinding
		err := r.Scan(&b.FamilyID, &b.ViewID, &b.KeyID)
		return b, err
	})
	return out, store.MapError(err)
}

// BindTransferKey binds TSIG key keyID to view viewID (a named view or the default) at the view's
// revision. A key binds to at most one view per family (ErrKeyBoundElsewhere); a key that is an
// UPDATE key of another view of the family, or the transfer key of another view, is refused.
// Binding the same key to the same view again is a no-op.
func (s *Service) BindTransferKey(ctx context.Context, actor auth.Actor, viewID uuid.UUID, revision int64, keyID uuid.UUID) (*Zone, error) {
	out, err := s.MutateFenced(ctx, viewID, func(tx pgx.Tx) error {
		_, err := lockFamilyRoot(ctx, tx, viewID)
		return err
	}, func(tx pgx.Tx, z *Zone) (string, any, any, RebuildOptions, error) {
		fail := func(err error) (string, any, any, RebuildOptions, error) {
			return "", nil, nil, RebuildOptions{}, err
		}
		if z.Revision != revision {
			return fail(fmt.Errorf("zone revision %d is stale (current %d): %w", revision, z.Revision, store.ErrConflict))
		}
		if err := checkKeys(ctx, tx, []uuid.UUID{keyID}); err != nil {
			return fail(err)
		}
		root := familyRoot(z)
		if _, err := tx.Exec(ctx, `INSERT INTO zone_view_transfer_bindings (family_id, view_id, tsig_key_id) VALUES ($1, $2, $3)
			ON CONFLICT (family_id, tsig_key_id) DO NOTHING`, root, z.ID, keyID); err != nil {
			return fail(mapViewError(err))
		}
		var owner uuid.UUID
		if err := tx.QueryRow(ctx, "SELECT view_id FROM zone_view_transfer_bindings WHERE family_id = $1 AND tsig_key_id = $2", root, keyID).Scan(&owner); err != nil {
			return fail(err)
		}
		if owner != z.ID {
			return fail(withMessage(ErrKeyBoundElsewhere, "the TSIG key is already bound to another view of this zone"))
		}
		if err := bumpConfigRevision(ctx, tx, z.ID, root); err != nil {
			return fail(err)
		}
		if err := validateFamilyTx(ctx, tx, root); err != nil {
			return fail(err)
		}
		return "bindZoneTransferKey", z, nil, RebuildOptions{}, nil
	}, actor)
	return out, mapViewError(err)
}

// UnbindTransferKey removes the binding of key keyID from view viewID (a no-op when absent).
func (s *Service) UnbindTransferKey(ctx context.Context, actor auth.Actor, viewID uuid.UUID, revision int64, keyID uuid.UUID) (*Zone, error) {
	out, err := s.MutateFenced(ctx, viewID, func(tx pgx.Tx) error {
		_, err := lockFamilyRoot(ctx, tx, viewID)
		return err
	}, func(tx pgx.Tx, z *Zone) (string, any, any, RebuildOptions, error) {
		if z.Revision != revision {
			return "", nil, nil, RebuildOptions{}, fmt.Errorf("zone revision %d is stale (current %d): %w", revision, z.Revision, store.ErrConflict)
		}
		tag, err := tx.Exec(ctx, "DELETE FROM zone_view_transfer_bindings WHERE view_id = $1 AND tsig_key_id = $2", z.ID, keyID)
		if err != nil {
			return "", nil, nil, RebuildOptions{}, err
		}
		if tag.RowsAffected() > 0 {
			if err := bumpConfigRevision(ctx, tx, z.ID, familyRoot(z)); err != nil {
				return "", nil, nil, RebuildOptions{}, err
			}
		}
		return "unbindZoneTransferKey", z, nil, RebuildOptions{}, nil
	}, actor)
	return out, mapViewError(err)
}

// parseViewCIDRs parses, masks and de-duplicates the client prefixes of one named view.
func parseViewCIDRs(in []string) ([]netip.Prefix, error) {
	out := make([]netip.Prefix, 0, len(in))
	for _, c := range in {
		p, err := netip.ParsePrefix(strings.TrimSpace(c))
		if err != nil {
			return nil, invalid("invalid_cidr", fmt.Sprintf("%q is not a CIDR", c))
		}
		p = p.Masked()
		if isMappedPrefix(p) {
			return nil, withMessage(ErrMappedCIDR, fmt.Sprintf("%s is an IPv4-mapped IPv6 prefix; write it in IPv4 notation (for example 10.0.0.0/8)", c))
		}
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil, ErrViewNeedsCIDR
	}
	if len(out) > MaxCIDRsPerView {
		return nil, withMessage(ErrTooManyCIDRs, fmt.Sprintf("%d client CIDRs, at most %d are allowed per view", len(out), MaxCIDRsPerView))
	}
	return out, nil
}

// checkPrefixesFree rejects a prefix another view of the family already owns.
func checkPrefixesFree(ctx context.Context, tx pgx.Tx, root, self uuid.UUID, prefixes []netip.Prefix) error {
	var cidr netip.Prefix
	var view string
	err := tx.QueryRow(ctx, `SELECT c.cidr, z.view_name FROM zone_view_cidrs c JOIN zones z ON z.id = c.view_id
		WHERE c.family_id = $1 AND c.view_id <> $2 AND c.cidr = ANY($3) ORDER BY c.cidr LIMIT 1`, root, self, prefixes).Scan(&cidr, &view)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return withMessage(ErrDuplicatePrefix, fmt.Sprintf("%s is already assigned to view %q", cidr, view))
}

func insertCIDRs(ctx context.Context, tx pgx.Tx, root, view uuid.UUID, prefixes []netip.Prefix) error {
	for _, p := range prefixes {
		if _, err := tx.Exec(ctx, "INSERT INTO zone_view_cidrs (family_id, view_id, cidr) VALUES ($1, $2, $3)", root, view, p); err != nil {
			return mapViewError(err)
		}
	}
	return nil
}
