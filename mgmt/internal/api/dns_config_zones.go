package api

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/miekg/dns"

	"github.com/piwi3910/nexora/mgmt/internal/auth"
	"github.com/piwi3910/nexora/mgmt/internal/nzf"
	"github.com/piwi3910/nexora/mgmt/internal/odoh"
	"github.com/piwi3910/nexora/mgmt/internal/rpz"
	"github.com/piwi3910/nexora/mgmt/internal/store"
	"github.com/piwi3910/nexora/mgmt/internal/zone"
)

// The part of the DNS config document about hosted zones, their keys, RPZ and trust anchors. The
// services of these run inside the transaction of the document (store.WithTx).

const (
	secTsigKeys  = "tsig_keys"
	secAnchors   = "trust_anchors"
	secNegative  = "negative_trust_anchors"
	secRpzZones  = "rpz_zones"
	secCatalogs  = "catalog_zones"
	secZones     = "zones"
	secOdoh      = "odoh"
	maxRecords   = 5000      // of a zone in the document
	maxRpzFile   = 256 << 10 // of an RPZ zone file in the document
	defaultZonem = "if_present"
)

func encodeSecret(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// opt is a field of the document: missing when it has the zero value.
func opt[T comparable](v T) *T {
	var zero T
	if v == zero {
		return nil
	}
	return &v
}

func optList[T any](v []T) *[]T {
	if len(v) == 0 {
		return nil
	}
	return &v
}

func list[T any](v *[]T) []T {
	if v == nil {
		return nil
	}
	return *v
}

func domainKey(name string) string { return dns.CanonicalName(strings.TrimSpace(name)) }

func anchorKey(z, ds string) string {
	return domainKey(z) + " " + strings.ToUpper(strings.Join(strings.Fields(ds), " "))
}

// hosting is what the names in the zone sections stand for.
type hosting struct {
	keys, catalogs map[string]uuid.UUID // by name
	keyNames       map[uuid.UUID]string
	catalogNames   map[uuid.UUID]string
	catalogZones   map[string]uuid.UUID // the zone row of a catalog
	zones          map[string]uuid.UUID
	views          map[uuid.UUID]map[string]uuid.UUID
}

// readHosting adds the zone sections to st. tx is also the transaction of ctx (store.WithTx).
func (h *handlers) readHosting(ctx context.Context, tx pgx.Tx, st *dnsState) error {
	engines := map[uuid.UUID]string{}
	for name, id := range st.engines {
		engines[id] = name
	}
	group := func(id *uuid.UUID) *string {
		if id == nil {
			return nil
		}
		return opt(engines[*id])
	}
	if err := h.readKeys(ctx, tx, st); err != nil {
		return err
	}
	anchors, err := store.ListTrustAnchors(ctx, tx)
	if err != nil {
		return err
	}
	anchorsOut := []DnsConfigTrustAnchor{}
	st.refs[secAnchors] = map[string]ref{}
	for _, a := range anchors {
		anchorsOut = append(anchorsOut, DnsConfigTrustAnchor{Zone: a.Zone, Ds: a.DS})
		st.refs[secAnchors][anchorKey(a.Zone, a.DS)] = ref{id: a.ID}
	}
	st.doc.TrustAnchors = &anchorsOut
	negative, err := store.ListNegativeTrustAnchors(ctx, tx)
	if err != nil {
		return err
	}
	negativeOut := []DnsConfigNegativeTrustAnchor{}
	st.refs[secNegative] = map[string]ref{}
	for _, n := range negative {
		if n.ExpiresAt.After(time.Now()) {
			negativeOut = append(negativeOut, DnsConfigNegativeTrustAnchor{Domain: n.Domain, Reason: opt(n.Reason), ExpiresAt: n.ExpiresAt.UTC()})
		}
		st.refs[secNegative][domainKey(n.Domain)] = ref{id: n.ID}
	}
	st.doc.NegativeTrustAnchors = &negativeOut
	if err := h.readRpz(ctx, tx, st, group); err != nil {
		return err
	}
	if err := h.readZones(ctx, tx, st, group); err != nil {
		return err
	}
	settings, err := odoh.GetSettings(ctx, tx)
	if err != nil {
		return err
	}
	o := DnsConfigOdoh{TargetEnabled: settings.TargetEnabled, ProxyEnabled: settings.ProxyEnabled, ProxyTimeoutMs: int(settings.ProxyTimeoutMS),
		KeyRotationHours: int(settings.KeyRotationHours), ProxyTargets: []OdohProxyTarget{}}
	for _, t := range settings.ProxyTargets {
		o.ProxyTargets = append(o.ProxyTargets, OdohProxyTarget{Host: t.Host, CaPem: t.CAPEM})
	}
	st.doc.Odoh, st.revisions[secOdoh] = &o, settings.Revision
	return nil
}

func (h *handlers) readKeys(ctx context.Context, tx pgx.Tx, st *dnsState) error {
	st.hosting = hosting{keys: map[string]uuid.UUID{}, keyNames: map[uuid.UUID]string{}, catalogs: map[string]uuid.UUID{},
		catalogNames: map[uuid.UUID]string{}, catalogZones: map[string]uuid.UUID{}, zones: map[string]uuid.UUID{}, views: map[uuid.UUID]map[string]uuid.UUID{}}
	st.refs[secTsigKeys] = map[string]ref{}
	keys, err := h.d.TSIGKeys.List(ctx)
	if err != nil {
		return err
	}
	out := []DnsConfigTsigKey{}
	for _, k := range keys {
		_, _, secret, err := h.d.TSIGKeys.Secret(ctx, tx, k.ID)
		if err != nil {
			return err
		}
		st.hosting.keys[k.Name], st.hosting.keyNames[k.ID] = k.ID, k.Name
		st.refs[secTsigKeys][k.Name] = ref{k.ID, k.Revision}
		out = append(out, DnsConfigTsigKey{Name: k.Name, Algorithm: TsigKeyAlgorithm(k.Algorithm), Secret: opt(encodeSecret(secret))})
		clear(secret)
	}
	st.doc.TsigKeys = &out
	return nil
}

func (h *handlers) readRpz(ctx context.Context, tx pgx.Tx, st *dnsState, group func(*uuid.UUID) *string) error {
	zones, err := store.ListRPZZones(ctx, tx)
	if err != nil {
		return err
	}
	out := []DnsConfigRpzZone{}
	st.refs[secRpzZones] = map[string]ref{}
	for _, z := range zones {
		o := DnsConfigRpzZone{Name: z.Name, EngineGroup: group(z.EngineGroupID), SourceType: DnsConfigRpzZoneSourceType(z.SourceType),
			Primary: z.PrimaryAddress, TsigKeyName: z.TSIGKeyName, TsigAlgorithm: z.TSIGAlgorithm, MinRefreshSeconds: int(z.MinRefreshSeconds),
			PolicyOverride: z.PolicyOverride}
		if z.SourceType == "transfer" && z.ZonemdVerify != defaultZonem {
			o.ZonemdVerify = opt(z.ZonemdVerify)
		}
		if z.TSIGSecretEnvelope != nil {
			secret, err := h.d.Secrets.Unseal(rpz.TsigPurpose(z.ID), z.TSIGSecretEnvelope)
			if err != nil {
				return fmt.Errorf("rpz zone %s: %w", z.Name, err)
			}
			o.TsigSecret = opt(encodeSecret(secret))
			clear(secret)
		}
		if z.BlobSHA256 != nil {
			var data []byte
			if err := tx.QueryRow(ctx, "select data from blobs where sha256 = $1", *z.BlobSHA256).Scan(&data); err != nil {
				return store.MapError(err)
			}
			if raw, err := nzf.Decompress(data, 4<<20); err != nil {
				return fmt.Errorf("rpz zone %s: %w", z.Name, err)
			} else if len(raw) <= maxRpzFile {
				o.Content = opt(string(raw))
			}
		}
		st.refs[secRpzZones][z.Name] = ref{z.ID, z.Revision}
		out = append(out, o)
	}
	st.doc.RpzZones = &out
	return nil
}

func (st dnsState) endpoints(eps []zone.Endpoint) *[]DnsConfigEndpoint {
	out := make([]DnsConfigEndpoint, 0, len(eps))
	for _, ep := range eps {
		o := DnsConfigEndpoint{Address: ep.Address, LocalAddress: opt(ep.LocalAddress), LocalAddressNatAck: opt(ep.LocalAddressNATAck)}
		if ep.TSIGKeyID != nil {
			o.TsigKey = opt(st.hosting.keyNames[*ep.TSIGKeyID])
		}
		out = append(out, o)
	}
	return optList(out)
}

func (h *handlers) readZones(ctx context.Context, tx pgx.Tx, st *dnsState, group func(*uuid.UUID) *string) error {
	type catalog struct {
		id   uuid.UUID
		role string
	}
	catalogs := map[uuid.UUID]catalog{}
	var id, zoneID uuid.UUID
	var role string
	rows, err := tx.Query(ctx, "select id, zone_id, role from catalog_zones")
	if err != nil {
		return store.MapError(err)
	}
	if _, err := pgx.ForEachRow(rows, []any{&id, &zoneID, &role}, func() error { catalogs[zoneID] = catalog{id, role}; return nil }); err != nil {
		return store.MapError(err)
	}
	all, err := h.d.Zones.ListZones(ctx)
	if err != nil {
		return err
	}
	catalogsOut, zonesOut := []DnsConfigCatalogZone{}, []DnsConfigZone{}
	for i := range all {
		z := &all[i]
		c, ok := catalogs[z.ID]
		if !ok {
			continue
		}
		st.hosting.catalogs[z.Name], st.hosting.catalogNames[c.id], st.hosting.catalogZones[z.Name] = c.id, z.Name, z.ID
		o := DnsConfigCatalogZone{Name: z.Name, Role: DnsConfigCatalogZoneRole(c.role), EngineGroup: group(z.EngineGroupID), Primaries: st.endpoints(z.Primaries),
			TransferAllowCidrs: optList(prefixesOut(z.TransferAllowCIDRs)), Notify: st.endpoints(z.Notify)}
		if z.TransferTSIGKeyID != nil {
			o.TransferTsigKey = opt(st.hosting.keyNames[*z.TransferTSIGKeyID])
		}
		catalogsOut = append(catalogsOut, o)
	}
	for i := range all {
		z := &all[i]
		if _, ok := catalogs[z.ID]; ok || z.CatalogMemberLabel != "" {
			continue
		}
		st.hosting.zones[z.Name] = z.ID
		o, err := h.zoneDoc(ctx, tx, *st, z)
		if err != nil {
			return err
		}
		o.EngineGroup = group(z.EngineGroupID)
		if z.ViewCount > 0 {
			views, err := h.d.Zones.ListViews(ctx, z.ID)
			if err != nil {
				return err
			}
			st.hosting.views[z.ID] = map[string]uuid.UUID{}
			viewsOut := make([]DnsConfigZone, 0, len(views))
			for j := range views {
				v, err := h.zoneDoc(ctx, tx, *st, &views[j])
				if err != nil {
					return err
				}
				v.Name, v.Cidrs, v.Active = views[j].ViewName, optList(prefixesOut(views[j].MatchCIDRs)), opt(views[j].State == zone.ZoneStateActive)
				st.hosting.views[z.ID][v.Name] = views[j].ID
				viewsOut = append(viewsOut, v)
			}
			o.Views = &viewsOut
		}
		zonesOut = append(zonesOut, o)
	}
	st.doc.CatalogZones, st.doc.Zones = &catalogsOut, &zonesOut
	return nil
}

// zoneDoc describes one zone or view, without what only one of them has.
func (h *handlers) zoneDoc(ctx context.Context, tx pgx.Tx, st dnsState, z *zone.Zone) (DnsConfigZone, error) {
	o := DnsConfigZone{Name: z.Name, Kind: DnsConfigZoneKind(z.Kind), DefaultTtl: opt(int64(z.DefaultTTL)), Primaries: st.endpoints(z.Primaries),
		TransferAllowCidrs: optList(prefixesOut(z.TransferAllowCIDRs)), Notify: st.endpoints(z.Notify), UpdateAllowCidrs: optList(prefixesOut(z.UpdateAllowCIDRs)),
		AllowQueryCidrs: optList(prefixesOut(z.AllowQueryCIDRs)), ZonemdGenerate: opt(z.ZonemdGenerate)}
	if z.ZonemdVerify != defaultZonem {
		o.ZonemdVerify = opt(z.ZonemdVerify)
	}
	if z.CatalogZoneID != nil {
		o.CatalogZone = opt(st.hosting.catalogNames[*z.CatalogZoneID])
	}
	if z.TransferTSIGKeyID != nil {
		o.TransferTsigKey = opt(st.hosting.keyNames[*z.TransferTSIGKeyID])
	}
	var names []string
	for _, id := range z.UpdateTSIGKeyIDs {
		names = append(names, st.hosting.keyNames[id])
	}
	slices.Sort(names)
	o.UpdateTsigKeys = optList(names)
	rows, err := tx.Query(ctx, "select k.name from zone_view_transfer_bindings b join tsig_keys k on k.id = b.tsig_key_id where b.view_id = $1 order by k.name", z.ID)
	if err != nil {
		return o, store.MapError(err)
	}
	bound, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return o, store.MapError(err)
	}
	o.BoundTsigKeys = optList(bound)
	if z.Kind != "primary" {
		return o, nil
	}
	n := func(v uint32) *int64 { w := int64(v); return &w }
	o.Soa = &ZoneSOAInput{Mname: z.SOA.MName, Rname: z.SOA.RName, Refresh: n(z.SOA.Refresh), Retry: n(z.SOA.Retry), Expire: n(z.SOA.Expire), Minimum: n(z.SOA.Minimum), Ttl: n(z.SOA.TTL)}
	if z.DNSSECEnabled {
		v, err := h.d.ZoneDNSSEC.Get(ctx, z.ID)
		if err != nil {
			return o, err
		}
		d, err := recast[DnsConfigZoneDnssec](zoneDnssecOut(v), nil)
		if err != nil {
			return o, err
		}
		o.Dnssec = &d
	}
	if len(z.UpdateTSIGKeyIDs) > 0 {
		return o, nil
	}
	rows, err = tx.Query(ctx, `select owner, rtype, ttl, rdata from zone_records where zone_id = $1
		order by lower(owner) <> lower($3), lower(owner) collate "C", rtype, rdata collate "C" limit $2`, z.ID, maxRecords+1, z.Name)
	if err != nil {
		return o, store.MapError(err)
	}
	records, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (string, error) {
		var owner, data string
		var rtype int32
		var ttl int64
		err := r.Scan(&owner, &rtype, &ttl, &data)
		return fmt.Sprintf("%s %d %s %s", owner, ttl, dns.TypeToString[uint16(rtype)], data), err
	})
	if err != nil {
		return o, store.MapError(err)
	}
	if len(records) <= maxRecords {
		o.Records = &records
	}
	return o, nil
}

// hosted applies the zone sections. Keys and catalogs come before the zones that name them, and
// leave after them.
func (a applier) hosted(ctx context.Context, want DnsConfig) error {
	keys, err := newItems(a.st, secTsigKeys, want.TsigKeys, a.st.doc.TsigKeys, func(k DnsConfigTsigKey) string { return domainKey(k.Name) })
	if err != nil {
		return err
	}
	if err := a.putKeys(ctx, keys); err != nil {
		return err
	}
	if err := a.anchors(ctx, want); err != nil {
		return err
	}
	if err := a.rpz(ctx, want.RpzZones); err != nil {
		return err
	}
	if want.Odoh != nil && !sameJSON(want.Odoh, a.st.doc.Odoh) {
		if a.h.d.ODoH == nil {
			return coded(http.StatusNotImplemented, "not_implemented", "%s is not available", secOdoh)
		}
		_, err := a.h.d.ODoH.Update(ctx, a.actor(ctx), OdohSettingsUpdate{TargetEnabled: want.Odoh.TargetEnabled, ProxyEnabled: want.Odoh.ProxyEnabled,
			ProxyTargets: want.Odoh.ProxyTargets, ProxyTimeoutMs: want.Odoh.ProxyTimeoutMs, KeyRotationHours: want.Odoh.KeyRotationHours, Revision: a.st.revisions[secOdoh]})
		if err != nil {
			return at(secOdoh, "", err)
		}
	}
	if want.Zones != nil || want.CatalogZones != nil {
		if err := a.zones(ctx, want); err != nil {
			return err
		}
	}
	return keys.remove(func(r ref) error { return a.h.d.TSIGKeys.Delete(ctx, a.actor(ctx), r.id, r.revision) })
}

func (a applier) actor(ctx context.Context) auth.Actor { return PrincipalFrom(ctx).Actor() }

func (a applier) putKeys(ctx context.Context, keys items[DnsConfigTsigKey]) error {
	admin := PrincipalFrom(ctx).Role.AtLeast(auth.RoleAdmin)
	denied := coded(http.StatusForbidden, "forbidden", "only an administrator may change %s", secTsigKeys)
	for k := range keys.have {
		if _, ok := keys.want[k]; !ok && !admin {
			return denied
		}
	}
	return keys.put(func(k DnsConfigTsigKey, r ref, stored bool) error {
		if stored && (k.Secret == nil || *k.Secret == *keys.have[domainKey(k.Name)].Secret) {
			k.Secret = keys.have[domainKey(k.Name)].Secret
			if k.Algorithm == keys.have[domainKey(k.Name)].Algorithm {
				return nil
			}
		}
		if !admin {
			return denied
		}
		if stored {
			return a.h.d.TSIGKeys.Replace(ctx, a.actor(ctx), r.id, string(k.Algorithm), *k.Secret)
		}
		secret := ""
		if k.Secret != nil {
			secret = *k.Secret
		}
		_, err := a.h.d.TSIGKeys.Create(ctx, a.actor(ctx), domainKey(k.Name), string(k.Algorithm), secret)
		return err
	})
}

func (a applier) anchors(ctx context.Context, want DnsConfig) error {
	anchors, err := newItems(a.st, secAnchors, want.TrustAnchors, a.st.doc.TrustAnchors, func(t DnsConfigTrustAnchor) string { return anchorKey(t.Zone, t.Ds) })
	if err != nil {
		return err
	}
	// First what is new: the root zone always keeps an anchor.
	if err := anchors.put(func(t DnsConfigTrustAnchor, _ ref, stored bool) error {
		if stored {
			return nil // the same anchor, written differently
		}
		_, err := a.h.CreateTrustAnchor(ctx, CreateTrustAnchorRequestObject{Body: &TrustAnchorInput{Zone: t.Zone, Ds: t.Ds}})
		return err
	}); err != nil {
		return err
	}
	if err := anchors.remove(func(r ref) error {
		_, err := a.h.DeleteTrustAnchor(ctx, DeleteTrustAnchorRequestObject{Id: r.id})
		return err
	}); err != nil {
		return err
	}

	if want.NegativeTrustAnchors == nil {
		return nil
	}
	// One that expired meanwhile is no error: the document may come from a file written earlier.
	live := slices.DeleteFunc(slices.Clone(*want.NegativeTrustAnchors), func(n DnsConfigNegativeTrustAnchor) bool { return !n.ExpiresAt.After(time.Now()) })
	for i := range live {
		live[i].ExpiresAt = live[i].ExpiresAt.UTC()
	}
	negative, err := newItems(a.st, secNegative, &live, a.st.doc.NegativeTrustAnchors, func(n DnsConfigNegativeTrustAnchor) string { return domainKey(n.Domain) })
	if err != nil {
		return err
	}
	del := func(r ref) error {
		_, err := a.h.DeleteNegativeTrustAnchor(ctx, DeleteNegativeTrustAnchorRequestObject{Id: r.id})
		return err
	}
	if err := negative.remove(del); err != nil {
		return err
	}
	return negative.put(func(n DnsConfigNegativeTrustAnchor, r ref, _ bool) error {
		if r.id != uuid.Nil { // also one that expired and is not removed yet
			if err := del(r); err != nil {
				return err
			}
		}
		_, err := a.h.CreateNegativeTrustAnchor(ctx, CreateNegativeTrustAnchorRequestObject{Body: &NegativeTrustAnchorInput{Domain: n.Domain, Reason: n.Reason, ExpiresAt: n.ExpiresAt}})
		return err
	})
}

// rpz applies the RPZ zones. A zone that changed is made again, which also covers what an update of
// it cannot change; only a new file for the same zone is an update.
func (a applier) rpz(ctx context.Context, want *[]DnsConfigRpzZone) error {
	s, err := newItems(a.st, secRpzZones, want, a.st.doc.RpzZones, func(z DnsConfigRpzZone) string { return domainKey(z.Name) })
	if err != nil || want == nil {
		return err
	}
	del := func(r ref) error {
		_, err := a.h.DeleteRpzZone(ctx, DeleteRpzZoneRequestObject{Id: r.id, Params: DeleteRpzZoneParams{Revision: r.revision}})
		return err
	}
	if err := s.remove(del); err != nil {
		return err
	}
	ids := map[string]uuid.UUID{}
	for k, r := range s.refs {
		ids[k] = r.id
	}
	upload := func(z DnsConfigRpzZone, r ref) error {
		if z.Content == nil {
			return nil
		}
		_, err := a.h.UploadRpzZoneFile(ctx, UploadRpzZoneFileRequestObject{Id: r.id, Body: &RpzZoneFile{Content: *z.Content, Revision: r.revision}})
		return err
	}
	if err := s.put(func(z DnsConfigRpzZone, r ref, stored bool) error {
		z.Name = domainKey(z.Name)
		if stored {
			have := s.have[z.Name]
			if z.TsigSecret == nil && z.TsigAlgorithm != nil {
				z.TsigSecret = have.TsigSecret
			}
			bare, old := z, have
			bare.Content, old.Content = nil, nil
			if sameJSON(bare, old) {
				if z.Content == nil || (have.Content != nil && *have.Content == *z.Content) {
					return nil
				}
				return upload(z, r)
			}
			if z.Content == nil && z.SourceType == have.SourceType {
				if z.Content = have.Content; z.Content == nil && z.SourceType == "file" {
					return invalid("send the content too: this zone file is not part of the document because of its size")
				}
			}
			if err := del(r); err != nil {
				return err
			}
		}
		body, err := itemBody[RpzZoneInput](a.st, z, z.EngineGroup, ref{}, nil)
		if err != nil {
			return err
		}
		resp, err := a.h.CreateRpzZone(ctx, CreateRpzZoneRequestObject{Body: body})
		if err != nil {
			return err
		}
		created := RpzZone(resp.(CreateRpzZone201JSONResponse))
		ids[z.Name] = created.Id
		return upload(z, ref{created.Id, created.Revision})
	}); err != nil {
		return err
	}
	order, before := make([]uuid.UUID, 0, len(s.order)), []uuid.UUID{}
	for _, k := range s.order {
		order = append(order, ids[k])
	}
	now, err := store.ListRPZZones(ctx, a.b.tx)
	if err != nil {
		return err
	}
	for _, z := range now {
		before = append(before, z.ID)
	}
	if slices.Equal(order, before) {
		return nil
	}
	_, err = a.h.ReorderRpzZones(ctx, ReorderRpzZonesRequestObject{Body: &RpzZoneOrder{Ids: order}})
	return at(secRpzZones, "", err)
}

// names looks up what the zones refer to.
type names struct{ keys, catalogs map[string]uuid.UUID }

func (n names) key(name *string) (*uuid.UUID, error) {
	if name == nil || *name == "" {
		return nil, nil
	}
	id, ok := n.keys[domainKey(*name)]
	if !ok {
		return nil, coded(http.StatusUnprocessableEntity, "validation_failed", "TSIG key %q does not exist", *name)
	}
	return &id, nil
}

func (n names) keyList(names *[]string) ([]uuid.UUID, error) {
	out := []uuid.UUID{}
	for _, k := range list(names) {
		id, err := n.key(&k)
		if err != nil {
			return nil, err
		}
		if id != nil {
			out = append(out, *id)
		}
	}
	return out, nil
}

func (n names) endpoints(eps *[]DnsConfigEndpoint) ([]zone.Endpoint, error) {
	out := []zone.Endpoint{}
	for _, ep := range list(eps) {
		id, err := n.key(ep.TsigKey)
		if err != nil {
			return nil, err
		}
		o := zone.Endpoint{Address: ep.Address, TSIGKeyID: id}
		if ep.LocalAddress != nil {
			o.LocalAddress = *ep.LocalAddress
		}
		o.LocalAddressNATAck = ep.LocalAddressNatAck != nil && *ep.LocalAddressNatAck
		out = append(out, o)
	}
	return out, nil
}

func (a applier) engineGroup(name *string) (*uuid.UUID, error) {
	if name == nil || *name == "" {
		return nil, nil
	}
	id, ok := a.st.engines[*name]
	if !ok {
		return nil, coded(http.StatusUnprocessableEntity, "engine_group_not_found", "engine group %q does not exist", *name)
	}
	return &id, nil
}

func (a applier) zones(ctx context.Context, want DnsConfig) error {
	zs := a.h.d.Zones
	catalogs, err := newItems(a.st, secCatalogs, want.CatalogZones, a.st.doc.CatalogZones, func(c DnsConfigCatalogZone) string { return domainKey(c.Name) })
	if err != nil {
		return err
	}
	if (len(catalogs.want) > 0 || len(catalogs.have) > 0) && a.h.d.CatalogZones == nil {
		return coded(http.StatusNotImplemented, "not_implemented", "%s are not available", secCatalogs)
	}
	// The zones of a removed consumer catalog stay as ordinary zones, which the document then lists.
	for name, have := range catalogs.have {
		c, ok := catalogs.want[name]
		if ok && c.Role == have.Role && sameJSON(c.EngineGroup, have.EngineGroup) {
			continue
		}
		if err := at(secCatalogs, name, a.h.d.CatalogZones.Delete(ctx, a.actor(ctx), a.st.hosting.catalogs[name])); err != nil {
			return err
		}
	}
	st := a.st
	st.refs = map[string]map[string]ref{}
	reread := func() error {
		if err := a.h.readKeys(ctx, a.b.tx, &st); err != nil {
			return err
		}
		return a.h.readZones(ctx, a.b.tx, &st, a.groupName)
	}
	if err := reread(); err != nil {
		return err
	}
	zones, err := newItems(st, secZones, want.Zones, st.doc.Zones, func(z DnsConfigZone) string { return domainKey(z.Name) })
	if err != nil {
		return err
	}
	del := func(name string) error {
		z, err := zs.GetZone(ctx, st.hosting.zones[name])
		if err != nil {
			return err
		}
		return zs.DeleteZoneCascade(ctx, a.actor(ctx), z.ID, z.Revision, true)
	}
	if want.Zones != nil {
		for name, have := range zones.have {
			if z, ok := zones.want[name]; ok && z.Kind == have.Kind {
				continue
			}
			if err := at(secZones, name, zoneErr(del(name))); err != nil {
				return err
			}
			delete(zones.have, name)
		}
	}

	n := names{keys: st.hosting.keys, catalogs: st.hosting.catalogs}
	for _, name := range catalogs.order {
		if err := at(secCatalogs, name, zoneErr(a.putCatalog(ctx, n, st, catalogs.want[name]))); err != nil {
			return err
		}
	}
	if err := reread(); err != nil {
		return err
	}
	n = names{keys: st.hosting.keys, catalogs: st.hosting.catalogs}
	return zones.put(func(z DnsConfigZone, _ ref, stored bool) error {
		var have *DnsConfigZone
		if stored {
			h := zones.have[domainKey(z.Name)]
			have = &h
		}
		return zoneErr(a.putZone(ctx, n, st, z, have))
	})
}

func (a applier) groupName(id *uuid.UUID) *string {
	for name, g := range a.st.engines {
		if id != nil && g == *id {
			return &name
		}
	}
	return nil
}

func (a applier) putCatalog(ctx context.Context, n names, st dnsState, c DnsConfigCatalogZone) error {
	name := domainKey(c.Name)
	primaries, err := n.endpoints(c.Primaries)
	if err != nil {
		return err
	}
	notify, err := n.endpoints(c.Notify)
	if err != nil {
		return err
	}
	key, err := n.key(c.TransferTsigKey)
	if err != nil {
		return err
	}
	if id, ok := st.hosting.catalogZones[name]; ok {
		i := slices.IndexFunc(*st.doc.CatalogZones, func(have DnsConfigCatalogZone) bool { return have.Name == name })
		if sameJSON(c, (*st.doc.CatalogZones)[i]) {
			return nil
		}
		z, err := a.h.d.Zones.GetZone(ctx, id)
		if err != nil {
			return err
		}
		in := zone.UpdateZoneInput{Revision: z.Revision, Notify: &notify, Transfer: &zone.TransferInput{AllowCIDRs: list(c.TransferAllowCidrs), TSIGKeyID: key}}
		if z.Kind == "secondary" {
			in.Primaries = &primaries
		}
		_, err = a.h.d.Zones.UpdateZone(ctx, a.actor(ctx), id, in)
		return err
	}
	group, err := a.engineGroup(c.EngineGroup)
	if err != nil {
		return err
	}
	in := CatalogZoneCreate{Name: name, Role: CatalogZoneCreateRole(c.Role), EngineGroupId: group, Transfer: &ZoneTransfer{AllowCidrs: list(c.TransferAllowCidrs), TsigKeyId: key}}
	if len(primaries) > 0 {
		in.Primaries = opt2(zoneEndpointsOut(primaries))
	}
	if len(notify) > 0 {
		in.Notify = opt2(zoneEndpointsOut(notify))
	}
	_, err = a.h.d.CatalogZones.Create(ctx, a.actor(ctx), in)
	return err
}

func opt2[T any](v T) *T { return &v }

// nameservers of a primary zone that is made: those in its records, or its SOA's.
func nameservers(name string, z DnsConfigZone) []string {
	var out []string
	for _, r := range list(z.Records) {
		if f := strings.Fields(r); len(f) == 4 && domainKey(f[0]) == name && strings.EqualFold(f[2], "NS") {
			out = append(out, f[3])
		}
	}
	if len(out) == 0 && z.Soa != nil {
		out = append(out, z.Soa.Mname)
	}
	return out
}

func (a applier) putZone(ctx context.Context, n names, st dnsState, z DnsConfigZone, have *DnsConfigZone) error {
	zs, name := a.h.d.Zones, domainKey(z.Name)
	group, err := a.engineGroup(z.EngineGroup)
	if err != nil {
		return err
	}
	if z.Kind == "primary" && z.Soa == nil {
		return invalid("soa is required for primary zones")
	}
	id := st.hosting.zones[name]
	if have == nil {
		in := zone.CreateZoneInput{Name: name, Kind: string(z.Kind), DefaultTTL: 3600, EngineGroupID: group}
		if z.Kind == "primary" {
			in.Nameservers = nameservers(name, z)
			if in.SOA, err = soaIn(*z.Soa, zone.SOA{}); err != nil {
				return err
			}
		} else if in.Primaries, err = n.endpoints(z.Primaries); err != nil {
			return err
		}
		created, err := zs.CreateZone(ctx, a.actor(ctx), in)
		if err != nil {
			return err
		}
		id, have = created.ID, &DnsConfigZone{}
	} else if !sameJSON(z.EngineGroup, have.EngineGroup) {
		cur, err := zs.GetZone(ctx, id)
		if err != nil {
			return err
		}
		if _, err := zs.SetEngineGroup(ctx, a.actor(ctx), id, cur.Revision, group); err != nil {
			return err
		}
	}
	// Keys that a view gives up are free before another view claims them.
	views, stored := map[string]DnsConfigZone{}, map[string]DnsConfigZone{}
	for _, v := range list(have.Views) {
		stored[v.Name] = v
	}
	for _, v := range list(z.Views) {
		if _, dup := views[v.Name]; dup {
			return invalid("view %q is listed twice", v.Name)
		}
		if v.Kind == "primary" && v.Soa == nil {
			v.Soa = z.Soa
		}
		views[v.Name] = v
	}
	ids := st.hosting.views[id]
	for vname, old := range stored {
		v, ok := views[vname]
		if ok && v.Kind == old.Kind && (old.Active == nil || v.Active != nil && *v.Active) {
			if err := a.unbind(ctx, n, ids[vname], v, old); err != nil {
				return err
			}
			continue
		}
		cur, err := zs.GetZone(ctx, ids[vname])
		if err != nil {
			return err
		}
		if err := zs.DeleteView(ctx, a.actor(ctx), cur.ID, cur.Revision); err != nil {
			return fmt.Errorf("view %s: %w", vname, err)
		}
		delete(stored, vname)
	}
	if err := a.unbind(ctx, n, id, z, *have); err != nil {
		return err
	}
	if err := a.zoneContent(ctx, n, id, z, *have); err != nil {
		return err
	}
	for _, v := range list(z.Views) {
		v = views[v.Name]
		old, ok := stored[v.Name]
		vid := ids[v.Name]
		if !ok {
			in := zone.CreateViewInput{Name: v.Name, CIDRs: list(v.Cidrs), Kind: string(v.Kind)}
			if v.Kind == "primary" {
				in.Nameservers = nameservers(name, v)
			} else if in.Primaries, err = n.endpoints(v.Primaries); err != nil {
				return err
			}
			created, err := zs.CreateView(ctx, a.actor(ctx), id, in)
			if err != nil {
				return fmt.Errorf("view %s: %w", v.Name, err)
			}
			vid = created.ID
		} else if !sameJSON(v.Cidrs, old.Cidrs) {
			cur, err := zs.GetZone(ctx, vid)
			if err != nil {
				return err
			}
			cidrs := list(v.Cidrs)
			if _, err := zs.UpdateView(ctx, a.actor(ctx), vid, zone.UpdateViewInput{Revision: cur.Revision, CIDRs: &cidrs}); err != nil {
				return fmt.Errorf("view %s: %w", v.Name, err)
			}
		}
		if err := a.zoneContent(ctx, n, vid, v, old); err != nil {
			return fmt.Errorf("view %s: %w", v.Name, err)
		}
		if v.Active != nil && *v.Active && old.Active == nil {
			if err := a.activate(ctx, vid); err != nil {
				return fmt.Errorf("view %s: %w", v.Name, err)
			}
		}
	}
	return nil
}

// activate activates a view, or leaves it staged when that has to wait: for the first transfer, for
// the engines to connect, or for the parent zone to know the keys.
func (a applier) activate(ctx context.Context, id uuid.UUID) error {
	part, err := a.b.tx.Begin(ctx) // a savepoint: a refused activation has already written
	if err != nil {
		return err
	}
	ctxPart := store.WithTx(ctx, part)
	cur, err := a.h.d.Zones.GetZone(ctxPart, id)
	if err == nil {
		_, err = a.h.d.Zones.ActivateView(ctxPart, a.actor(ctx), id, cur.Revision)
	}
	if err == nil {
		return part.Commit(ctx)
	}
	if rollback := part.Rollback(ctx); rollback != nil {
		return rollback
	}
	if errors.Is(err, zone.ErrViewNotReady) || errors.Is(err, zone.ErrSplitDNSIncompatible) || errors.Is(err, zone.ErrDNSSECTrust) {
		return nil
	}
	return err
}

func (a applier) unbind(ctx context.Context, n names, id uuid.UUID, z, have DnsConfigZone) error {
	for _, k := range list(have.BoundTsigKeys) {
		if slices.ContainsFunc(list(z.BoundTsigKeys), func(w string) bool { return domainKey(w) == k }) {
			continue
		}
		cur, err := a.h.d.Zones.GetZone(ctx, id)
		if err != nil {
			return err
		}
		if _, err := a.h.d.Zones.UnbindTransferKey(ctx, a.actor(ctx), id, cur.Revision, n.keys[k]); err != nil {
			return err
		}
	}
	return nil
}

// zoneContent brings the settings, records and signing of one zone or view from have to z.
func (a applier) zoneContent(ctx context.Context, n names, id uuid.UUID, z, have DnsConfigZone) error {
	zs, actor := a.h.d.Zones, a.actor(ctx)
	revision := func() (*zone.Zone, error) { return zs.GetZone(ctx, id) }
	settings := func(z DnsConfigZone) DnsConfigZone {
		z.Name, z.Kind, z.EngineGroup, z.Records, z.Dnssec, z.Views, z.Cidrs, z.Active, z.BoundTsigKeys = "", "", nil, nil, nil, nil, nil, nil, nil
		return z
	}
	if !sameJSON(settings(z), settings(have)) {
		cur, err := revision()
		if err != nil {
			return err
		}
		in := zone.UpdateZoneInput{Revision: cur.Revision, UpdateAllowCIDRs: opt2(list(z.UpdateAllowCidrs))}
		ttl, err := u32("default_ttl", cmp.Or(deref64(z.DefaultTtl), 3600))
		if err != nil {
			return err
		}
		in.DefaultTTL = &ttl
		if z.Kind == "primary" {
			soa, err := soaIn(*z.Soa, cur.SOA)
			if err != nil {
				return err
			}
			in.SOA = &soa
			in.ZonemdGenerate = opt2(z.ZonemdGenerate != nil && *z.ZonemdGenerate)
		} else {
			eps, err := n.endpoints(z.Primaries)
			if err != nil {
				return err
			}
			in.Primaries = &eps
		}
		notify, err := n.endpoints(z.Notify)
		if err != nil {
			return err
		}
		in.Notify = &notify
		key, err := n.key(z.TransferTsigKey)
		if err != nil {
			return err
		}
		in.Transfer = &zone.TransferInput{AllowCIDRs: list(z.TransferAllowCidrs), TSIGKeyID: key}
		updaters, err := n.keyList(z.UpdateTsigKeys)
		if err != nil {
			return err
		}
		in.UpdateTSIGKeyIDs = &updaters
		cidrs, err := maskedCIDRs("allow_query_cidrs", list(z.AllowQueryCidrs))
		if err != nil {
			return err
		}
		in.AllowQueryCIDRs = &cidrs
		verify := defaultZonem
		if z.ZonemdVerify != nil && *z.ZonemdVerify != "" {
			verify = *z.ZonemdVerify
		}
		in.ZonemdVerify = &verify
		if !sameJSON(z.CatalogZone, have.CatalogZone) {
			var catalog *uuid.UUID
			if z.CatalogZone != nil && *z.CatalogZone != "" {
				c, ok := n.catalogs[domainKey(*z.CatalogZone)]
				if !ok {
					return coded(http.StatusUnprocessableEntity, "validation_failed", "catalog zone %q does not exist", *z.CatalogZone)
				}
				catalog = &c
			}
			in.CatalogZoneID = &catalog
		}
		if _, err := zs.UpdateZone(ctx, actor, id, in); err != nil {
			return err
		}
	}
	for _, k := range list(z.BoundTsigKeys) {
		if slices.Contains(list(have.BoundTsigKeys), domainKey(k)) {
			continue
		}
		key, err := n.key(&k)
		if err != nil {
			return err
		}
		cur, err := revision()
		if err != nil {
			return err
		}
		if _, err := zs.BindTransferKey(ctx, actor, id, cur.Revision, *key); err != nil {
			return err
		}
	}
	if z.Kind != "primary" {
		if z.Records != nil || z.Dnssec != nil {
			return invalid("a secondary zone gets its records and signatures from its primary")
		}
		return nil
	}
	if z.Records != nil && !sameJSON(z.Records, have.Records) {
		cur, err := revision()
		if err != nil {
			return err
		}
		content, err := zoneFile(cur, *z.Records)
		if err != nil {
			return err
		}
		if _, err := zs.Import(ctx, actor, id, cur.Revision, content); err != nil {
			return err
		}
	}
	if sameJSON(z.Dnssec, have.Dnssec) {
		return nil
	}
	cur, err := revision()
	if err != nil {
		return err
	}
	body := UpdateZoneDnssecJSONRequestBody{}
	if z.Dnssec != nil {
		if body, err = recast[UpdateZoneDnssecJSONRequestBody](*z.Dnssec, nil); err != nil {
			return err
		}
	}
	body.Enabled, body.Revision = z.Dnssec != nil, cur.Revision
	_, err = a.h.UpdateZoneDnssec(ctx, UpdateZoneDnssecRequestObject{ZoneId: id, Body: &body})
	return err
}

func deref64(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}

// zoneFile is the zone file of z with records in place of its own.
func zoneFile(z *zone.Zone, records []string) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "$TTL %d\n%s %d IN SOA %s %s %d %d %d %d %d\n", z.DefaultTTL, z.Name, z.SOA.TTL, z.SOA.MName, z.SOA.RName,
		z.Serial, z.SOA.Refresh, z.SOA.Retry, z.SOA.Expire, z.SOA.Minimum)
	for _, r := range records {
		if r = strings.TrimSpace(r); r == "" || strings.HasPrefix(r, "$") || strings.ContainsAny(r, "\r\n") {
			return "", invalid("record %q must be one line: name ttl type data", r)
		}
		b.WriteString(r + "\n")
	}
	return b.String(), nil
}

// withoutSecrets returns the document as everybody may read it.
func withoutSecrets(c DnsConfig) DnsConfig {
	if c.TsigKeys != nil {
		keys := slices.Clone(*c.TsigKeys)
		for i := range keys {
			keys[i].Secret = nil
		}
		c.TsigKeys = &keys
	}
	if c.RpzZones != nil {
		zones := slices.Clone(*c.RpzZones)
		for i := range zones {
			zones[i].TsigSecret = nil
		}
		c.RpzZones = &zones
	}
	return c
}
