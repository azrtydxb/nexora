package snapshot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	controlv1 "github.com/piwi3910/nexora/gen/go/nexora/control/v1"
)

// authJournalListed is how many journal deltas before the current serial each AuthZone lists
// beyond its image, so engines holding a recent version apply deltas instead of the image.
const authJournalListed = 32

var authZoneKinds = map[string]controlv1.AuthZoneKind{
	"primary":   controlv1.AuthZoneKind_AUTH_ZONE_KIND_PRIMARY,
	"secondary": controlv1.AuthZoneKind_AUTH_ZONE_KIND_SECONDARY,
}

// CapSplitDNSV1 is the engine capability a snapshot with a split family requires. It is the same
// string as control.CapSplitDNSV1 (this package cannot import control).
const CapSplitDNSV1 = "split_dns.v1"

// Matcher size estimate per address family (review section 3): a range table of n prefixes has at
// most 2n+1 boundaries, each costing the address width plus one byte for the view index. With the
// 31x128 prefix limit that is about 40 KB for IPv4 and 135 KB for IPv6.
const (
	matcherEntryBytes4 = 4 + 1
	matcherEntryBytes6 = 16 + 1
)

// ErrAuthMemoryBudget is wrapped by the error BuildForGroup returns when an engine group's
// authoritative data (images, listed journals and view matchers) exceeds the budget.
var ErrAuthMemoryBudget = errors.New("authoritative memory budget exceeded")

type authZoneRow struct {
	id                    string
	az                    *controlv1.AuthZone
	imageSeq, currentSeq  int64
	notifyRaw, primaryRaw []byte
	split, hasImage       bool // image present and, for a secondary, loaded
	imageRaw              int64
	cidrs, bindKeys       []string
}

// matcherBytes estimates the memory of one family's view matcher from its CIDR counts.
func matcherBytes(n4, n6 int) int64 {
	var b int64
	if n4 > 0 {
		b += int64(2*n4+1) * matcherEntryBytes4
	}
	if n6 > 0 {
		b += int64(2*n6+1) * matcherEntryBytes6
	}
	return b
}

type endpointJSON struct {
	Address   string  `json:"address"`
	TSIGKeyID *string `json:"tsig_key_id"`
}

// AddAuthZones lists every zone engine group engineGroupID serves (primaries and loaded
// secondaries of every group or of that group) with its image, the contiguous journal deltas,
// transfer/NOTIFY/update settings and TSIG key names. It applies no memory budget.
func AddAuthZones(ctx context.Context, tx pgx.Tx, snap *controlv1.ConfigSnapshot, engineGroupID uuid.UUID) error {
	return AddAuthZonesBudget(ctx, tx, snap, engineGroupID, 0)
}

// AddAuthZonesBudget is AddAuthZones with a memory budget in bytes (0 = none).
//
// Families without active named views are listed exactly as before split DNS: primaries and
// loaded secondaries that have an image, none of the split fields set. A family with at least one
// active named view (a split family) lists every active view, the default first and then by view
// name, with zone_id, family_id, view_name, match_cidrs, config_revision and transfer_bind_keys;
// a view without a usable image is listed as UNAVAILABLE (never dropped, so its clients get
// SERVFAIL and do not fall through to default). Staged views are not listed. A split family sets
// the split_dns.v1 required capability on the snapshot.
//
// The budget counts the raw size of the image and the listed journal deltas of every listed zone
// plus the estimated matcher of every split family. It is enforced only for a snapshot that
// contains a split family, so a default-only group is never newly refused.
func AddAuthZonesBudget(ctx context.Context, tx pgx.Tx, snap *controlv1.ConfigSnapshot, engineGroupID uuid.UUID, budget int64) error {
	keyNames := map[string]string{}
	rows, err := tx.Query(ctx, "SELECT id::text, name FROM tsig_keys")
	if err != nil {
		return fmt.Errorf("tsig keys: %w", err)
	}
	var id, name string
	if _, err := pgx.ForEachRow(rows, []any{&id, &name}, func() error { keyNames[id] = name; return nil }); err != nil {
		return fmt.Errorf("tsig keys: %w", err)
	}

	rows, err = tx.Query(ctx, `SELECT z.id::text, z.name, z.kind, z.serial, z.image_seq, z.current_seq,
		coalesce(i.serial, 0), coalesce(i.blob_sha256, ''), coalesce(b.size, 0), coalesce(i.raw_size, 0), b.sha256 IS NOT NULL AND (z.kind = 'primary' OR z.loaded),
		array(SELECT host(c) || '/' || masklen(c) FROM unnest(z.transfer_allow_cidrs) WITH ORDINALITY AS u(c, n) ORDER BY n),
		coalesce(z.transfer_tsig_key_id::text, ''), z.notify_targets, z.primaries,
		array(SELECT k.name FROM tsig_keys k WHERE k.id = ANY(z.update_tsig_key_ids) ORDER BY k.name), z.expired,
		array(SELECT host(c) || '/' || masklen(c) FROM unnest(z.allow_query_cidrs) WITH ORDINALITY AS u(c, n) ORDER BY n),
		array(SELECT host(c) || '/' || masklen(c) FROM unnest(z.update_allow_cidrs) WITH ORDINALITY AS u(c, n) ORDER BY n),
		coalesce(z.view_of, z.id)::text, coalesce(z.view_name, ''), z.config_revision,
		EXISTS (SELECT 1 FROM zones v WHERE v.view_of = coalesce(z.view_of, z.id) AND v.state = 'active') AS split,
		array(SELECT host(c.cidr) || '/' || masklen(c.cidr) FROM zone_view_cidrs c WHERE c.view_id = z.id),
		array(SELECT k.name FROM zone_view_transfer_bindings tb JOIN tsig_keys k ON k.id = tb.tsig_key_id WHERE tb.view_id = z.id ORDER BY k.name)
		FROM zones z LEFT JOIN zone_images i ON i.zone_id = z.id AND i.seq = z.image_seq LEFT JOIN blobs b ON b.sha256 = i.blob_sha256
		WHERE z.state = 'active' AND (z.engine_group_id IS NULL OR z.engine_group_id = $1)
		ORDER BY z.name, z.view_of IS NOT NULL, z.view_name`, engineGroupID)
	if err != nil {
		return fmt.Errorf("auth zones: %w", err)
	}
	var zones []authZoneRow
	for rows.Next() {
		r := authZoneRow{az: &controlv1.AuthZone{Image: &controlv1.BlobRef{}, Transfer: &controlv1.TransferPolicy{}}}
		var kind, transferKey, familyID, viewName string
		var serial, imageSerial, size, revision int64
		if err := rows.Scan(&r.id, &r.az.Name, &kind, &serial, &r.imageSeq, &r.currentSeq, &imageSerial, &r.az.Image.Sha256, &size, &r.imageRaw, &r.hasImage,
			&r.az.Transfer.AllowCidrs, &transferKey, &r.notifyRaw, &r.primaryRaw, &r.az.UpdateTsigKeys, &r.az.Expired,
			&r.az.AllowQueryCidrs, &r.az.UpdateAllowCidrs, &familyID, &viewName, &revision, &r.split, &r.cidrs, &r.bindKeys); err != nil {
			rows.Close()
			return fmt.Errorf("auth zones: %w", err)
		}
		r.az.Kind = authZoneKinds[kind]
		r.az.Serial, r.az.ImageSerial = uint32(serial), uint32(imageSerial)
		r.az.Image.Size, r.az.Image.Name = uint64(size), fmt.Sprintf("%s@%d", r.az.Name, imageSerial)
		r.az.Transfer.TsigKey = keyNames[transferKey]
		if r.split {
			r.az.ZoneId, r.az.FamilyId, r.az.ViewName = r.id, familyID, viewName
			r.az.ConfigRevision = uint64(revision)
			r.az.State = controlv1.AuthViewState_AUTH_VIEW_STATE_ACTIVE
		}
		if !r.split && !r.hasImage {
			continue // as before split DNS: a default-only zone without a servable image is not listed
		}
		zones = append(zones, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("auth zones: %w", err)
	}

	var used int64
	type famCount struct{ n4, n6 int }
	families := map[string]*famCount{}
	anySplit := false
	for _, r := range zones {
		anySplit = anySplit || r.split
	}
	for _, r := range zones {
		az := r.az
		if anySplit && az.ZoneId == "" {
			// The engine keys a snapshot with a split family by zone id throughout (view-safe
			// reuse); a plain zone beside a split family therefore carries its id too.
			az.ZoneId = r.id
		}
		if r.split {
			cidrs, err := canonicalCIDRs(r.cidrs)
			if err != nil {
				return fmt.Errorf("zone %s view %q: %w", az.Name, az.ViewName, err)
			}
			az.MatchCidrs = cidrs
			if len(r.bindKeys) > 0 {
				az.TransferBindKeys = r.bindKeys
			}
			fc := families[az.FamilyId]
			if fc == nil {
				fc = &famCount{}
				families[az.FamilyId] = fc
			}
			for _, c := range cidrs {
				if p, _ := netip.ParsePrefix(c); p.Addr().Is4() {
					fc.n4++
				} else {
					fc.n6++
				}
			}
			if !r.hasImage {
				// Never drop an active view: its clients must get SERVFAIL, not another view's data.
				az.State = controlv1.AuthViewState_AUTH_VIEW_STATE_UNAVAILABLE
				az.Image = nil
				az.ImageSerial = 0
				snap.AuthZones = append(snap.AuthZones, az)
				continue
			}
		}
		used += r.imageRaw
		var notify, primaries []endpointJSON
		if err := json.Unmarshal(r.notifyRaw, &notify); err != nil {
			return fmt.Errorf("zone %s notify targets: %w", az.Name, err)
		}
		if err := json.Unmarshal(r.primaryRaw, &primaries); err != nil {
			return fmt.Errorf("zone %s primaries: %w", az.Name, err)
		}
		for _, n := range notify {
			t := &controlv1.NotifyTarget{Address: n.Address}
			if n.TSIGKeyID != nil {
				t.TsigKey = keyNames[*n.TSIGKeyID]
			}
			az.Notify = append(az.Notify, t)
		}
		keyed := false
		for _, p := range primaries {
			az.Primaries = append(az.Primaries, p.Address)
			key := ""
			if p.TSIGKeyID != nil {
				key, keyed = keyNames[*p.TSIGKeyID], true
			}
			az.PrimaryTsigKeys = append(az.PrimaryTsigKeys, key)
		}
		if !keyed {
			az.PrimaryTsigKeys = nil // no primary requires a key: keep the field empty
		}
		rows, err := tx.Query(ctx, `SELECT j.seq, j.from_serial, j.to_serial, j.blob_sha256, b.size, j.raw_size
			FROM zone_journal j JOIN blobs b ON b.sha256 = j.blob_sha256
			WHERE j.zone_id = $1 AND j.seq > LEAST($2::bigint, $3::bigint - $4) AND j.seq <= $3 ORDER BY j.seq`,
			r.id, r.imageSeq, r.currentSeq, authJournalListed)
		if err != nil {
			return fmt.Errorf("zone %s journal: %w", az.Name, err)
		}
		var seq, from, to, dsize, draw int64
		var sha string
		_, err = pgx.ForEachRow(rows, []any{&seq, &from, &to, &sha, &dsize, &draw}, func() error {
			used += draw
			if seq <= r.imageSeq {
				az.ImageDeltaOffset++
			}
			az.Deltas = append(az.Deltas, &controlv1.ZoneDelta{FromSerial: uint32(from), ToSerial: uint32(to),
				Blob: &controlv1.BlobRef{Sha256: sha, Size: uint64(dsize), Name: fmt.Sprintf("%s@%d", az.Name, to)}})
			return nil
		})
		if err != nil {
			return fmt.Errorf("zone %s journal: %w", az.Name, err)
		}
		snap.AuthZones = append(snap.AuthZones, az)
	}
	if !anySplit {
		return nil
	}
	snap.RequiredCapabilities = append(snap.RequiredCapabilities, CapSplitDNSV1)
	for _, fc := range families {
		used += matcherBytes(fc.n4, fc.n6)
	}
	if budget > 0 && used > budget {
		return fmt.Errorf("engine group %s: %w: images, journals and view matchers need %d bytes, the budget is %d (NEXORA_AUTH_MEMORY_BUDGET_BYTES)",
			engineGroupID, ErrAuthMemoryBudget, used, budget)
	}
	return nil
}

// canonicalCIDRs parses the stored prefixes, masks them, and returns them as canonical strings
// ordered by address then prefix length (IPv4 before IPv6).
func canonicalCIDRs(in []string) ([]string, error) {
	ps := make([]netip.Prefix, 0, len(in))
	for _, c := range in {
		p, err := netip.ParsePrefix(c)
		if err != nil {
			return nil, fmt.Errorf("client prefix %q: %w", c, err)
		}
		ps = append(ps, p.Masked())
	}
	slices.SortFunc(ps, func(a, b netip.Prefix) int {
		if c := a.Addr().Compare(b.Addr()); c != 0 {
			return c
		}
		return a.Bits() - b.Bits()
	})
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.String()
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}
