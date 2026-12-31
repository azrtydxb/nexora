package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/piwi3910/nexora/mgmt/internal/auth"
	"github.com/piwi3910/nexora/mgmt/internal/catalog"
	"github.com/piwi3910/nexora/mgmt/internal/dnssecconf"
	"github.com/piwi3910/nexora/mgmt/internal/fleet"
	"github.com/piwi3910/nexora/mgmt/internal/snapshot"
	"github.com/piwi3910/nexora/mgmt/internal/store"
)

// The DNS config document is the resolver, filtering and zone settings by name, for a system that keeps them
// in its own configuration. Applying one runs the handlers of the single resources in one transaction
// (a batch), so validation, license checks and defaults are exactly those of the separate operations.

// batch is the transaction that mutate joins instead of opening its own.
type batch struct {
	tx       pgx.Tx
	newLists []uuid.UUID // downloaded once the batch is committed
}

type batchKey struct{}

func batchFrom(ctx context.Context) *batch {
	b, _ := ctx.Value(batchKey{}).(*batch)
	return b
}

// UnmarshalJSON refuses unknown fields: a misspelt section would otherwise count as "unchanged".
func (a *DnsConfigApply) UnmarshalJSON(raw []byte) error {
	type plain DnsConfigApply
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode((*plain)(a))
}

// Section names of the document.
const (
	secResolver     = "resolver"
	secResolution   = "resolution"
	secDnssec       = "dnssec"
	secAccess       = "access_control"
	secSafeSearch   = "safe_search"
	secAllowlist    = "allowlist"
	secUpstreams    = "upstreams"
	secForwardZones = "forward_zones"
	secFilterLists  = "filter_lists"
	secCategories   = "filter_categories"
	secGroups       = "policy_groups"
	secRewrites     = "rewrites"
)

// ref locates the stored row of a document item.
type ref struct {
	id       uuid.UUID
	revision int64
}

// dnsState is the stored document with what an update of it needs.
type dnsState struct {
	doc       DnsConfig
	version   int64
	revisions map[string]int64          // of the sections without items
	refs      map[string]map[string]ref // section -> item key
	engines   map[string]uuid.UUID      // engine groups by name
	hosting   hosting
}

// recast copies the fields that from and T share, through their common JSON names. extra adds or
// replaces fields. Empty strings and nulls are dropped, so optional fields of T stay unset.
func recast[T any](from any, extra map[string]any) (T, error) {
	var out T
	raw, err := json.Marshal(from)
	if err != nil {
		return out, err
	}
	fields := map[string]any{}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&fields); err != nil {
		return out, err
	}
	for k, v := range extra {
		fields[k] = v
	}
	for k, v := range fields {
		if v == nil || v == "" {
			delete(fields, k)
		}
	}
	if raw, err = json.Marshal(fields); err != nil {
		return out, err
	}
	return out, json.Unmarshal(raw, &out)
}

func rewriteItemKey(group *string, name, typ, value string) string {
	key := name + " " + typ + " " + value
	if group != nil {
		key = *group + ": " + key
	}
	return key
}

// readDNSConfig reads the document through q, with the secrets in it.
func (h *handlers) readDNSConfig(ctx context.Context, q pgx.Tx) (dnsState, error) {
	ctx = store.WithTx(ctx, q)
	st := dnsState{revisions: map[string]int64{}, refs: map[string]map[string]ref{}, engines: map[string]uuid.UUID{}}
	fail := func(err error) (dnsState, error) { return dnsState{}, store.MapError(err) }
	if err := q.QueryRow(ctx, "select coalesce(max(version), 0) from config_versions").Scan(&st.version); err != nil {
		return fail(err)
	}
	engineGroups, err := fleet.ListEngineGroups(ctx, q)
	if err != nil {
		return fail(err)
	}
	engineNames := map[uuid.UUID]string{}
	for _, g := range engineGroups {
		engineNames[g.ID], st.engines[g.Name] = g.Name, g.ID
	}
	engineName := func(id *uuid.UUID) map[string]any {
		if id == nil {
			return nil
		}
		return map[string]any{"engine_group": engineNames[*id]}
	}

	resolver, err := scanResolver(q.QueryRow(ctx, "select "+resolverColumns+" from resolver_settings"))
	if err != nil {
		return fail(err)
	}
	if err := readSingleton(&st, secResolver, &st.doc.Resolver, resolver, resolver.Revision); err != nil {
		return fail(err)
	}
	resolution, err := store.GetResolutionSettings(ctx, q)
	if err != nil {
		return fail(err)
	}
	if err := readSingleton(&st, secResolution, &st.doc.Resolution, resolutionOut(resolution), resolution.Revision); err != nil {
		return fail(err)
	}
	dnssec, err := store.GetDnssecSettings(ctx, q)
	if err != nil {
		return fail(err)
	}
	if err := readSingleton(&st, secDnssec, &st.doc.Dnssec, dnssecOut(dnssec), dnssec.Revision); err != nil {
		return fail(err)
	}
	access, err := scanAccessControl(q.QueryRow(ctx, accessControlSelect))
	if err != nil {
		return fail(err)
	}
	if err := readSingleton(&st, secAccess, &st.doc.AccessControl, access, access.Revision); err != nil {
		return fail(err)
	}
	safeSearch, err := store.GetGlobalSafeSearch(ctx, q)
	if err != nil {
		return fail(err)
	}
	if err := readSingleton(&st, secSafeSearch, &st.doc.SafeSearch, globalSafeSearchOut(safeSearch), safeSearch.Revision); err != nil {
		return fail(err)
	}
	allowlist, err := scanAllowlist(q.QueryRow(ctx, "select domains, revision from allowlist"))
	if err != nil {
		return fail(err)
	}
	st.doc.Allowlist, st.revisions[secAllowlist] = &allowlist.Domains, allowlist.Revision

	rows, err := q.Query(ctx, "select "+upstreamColumns+" from upstreams order by position, name")
	if err != nil {
		return fail(err)
	}
	upstreams, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Upstream, error) { return scanUpstream(r) })
	if err != nil {
		return fail(err)
	}
	if st.doc.Upstreams, err = readItems[DnsConfigUpstream](&st, secUpstreams, upstreams, func(u Upstream) (string, ref, map[string]any) {
		return u.Name, ref{u.Id, u.Revision}, engineName(u.EngineGroupId)
	}); err != nil {
		return fail(err)
	}

	zones, err := store.ListForwardZones(ctx, q)
	if err != nil {
		return fail(err)
	}
	zonesOut := make([]ForwardZone, 0, len(zones))
	for _, z := range zones {
		zonesOut = append(zonesOut, forwardZoneOut(z))
	}
	if st.doc.ForwardZones, err = readItems[DnsConfigForwardZone](&st, secForwardZones, zonesOut, func(z ForwardZone) (string, ref, map[string]any) {
		return z.Domain, ref{z.Id, z.Revision}, engineName(z.EngineGroupId)
	}); err != nil {
		return fail(err)
	}

	rows, err = q.Query(ctx, "select "+filterListColumns+" from filter_lists where not managed_by_catalog order by name")
	if err != nil {
		return fail(err)
	}
	lists, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (FilterList, error) { return scanFilterList(r) })
	if err != nil {
		return fail(err)
	}
	listNames := map[uuid.UUID]string{}
	for _, l := range lists {
		listNames[l.Id] = l.Name
	}
	if st.doc.FilterLists, err = readItems[DnsConfigFilterList](&st, secFilterLists, lists, func(l FilterList) (string, ref, map[string]any) {
		return l.Name, ref{l.Id, l.Revision}, engineName(l.EngineGroupId)
	}); err != nil {
		return fail(err)
	}

	catalogState, err := loadCatalogState(ctx, q)
	if err != nil {
		return fail(err)
	}
	categories := make([]FilterCategory, 0, len(h.d.Catalog.Categories))
	for _, cat := range h.d.Catalog.Categories {
		c, err := catalogState.categoryOut(cat)
		if err != nil {
			return fail(err)
		}
		categories = append(categories, c)
	}
	if st.doc.FilterCategories, err = readItems[DnsConfigCategory](&st, secCategories, categories, func(c FilterCategory) (string, ref, map[string]any) {
		return c.Key, ref{revision: c.Revision}, nil
	}); err != nil {
		return fail(err)
	}
	for i, c := range *st.doc.FilterCategories {
		cat, _ := h.d.Catalog.Category(c.Key)
		if slices.Equal(*c.Sources, categorySources(cat, nil)) {
			(*st.doc.FilterCategories)[i].Sources = nil
		}
	}

	groups, err := store.ListPolicyGroups(ctx, q)
	if err != nil {
		return fail(err)
	}
	groupNames := map[uuid.UUID]string{}
	groupsOut := make([]PolicyGroup, 0, len(groups))
	for _, g := range groups {
		groupNames[g.ID] = g.Name
		groupsOut = append(groupsOut, policyGroupOut(g))
	}
	if st.doc.PolicyGroups, err = readItems[DnsConfigPolicyGroup](&st, secGroups, groupsOut, func(g PolicyGroup) (string, ref, map[string]any) {
		names := make([]string, 0, len(g.FilterListIds))
		for _, id := range g.FilterListIds {
			names = append(names, listNames[id])
		}
		slices.Sort(names) // the stored order is that of the ids, which a rebuild changes
		extra := map[string]any{"filter_lists": names}
		if g.EngineGroupId != nil {
			extra["engine_group"] = engineNames[*g.EngineGroupId]
		}
		return g.Name, ref{g.Id, g.Revision}, extra
	}); err != nil {
		return fail(err)
	}

	rewrites, err := store.ListRewrites(ctx, q, nil, true)
	if err != nil {
		return fail(err)
	}
	groupOf := func(r store.Rewrite) string {
		if r.GroupID == nil {
			return ""
		}
		return groupNames[*r.GroupID]
	}
	slices.SortStableFunc(rewrites, func(a, b store.Rewrite) int { return strings.Compare(groupOf(a), groupOf(b)) })
	rewritesOut := make([]Rewrite, 0, len(rewrites))
	for _, r := range rewrites {
		rewritesOut = append(rewritesOut, rewriteOut(r))
	}
	if st.doc.Rewrites, err = readItems[DnsConfigRewrite](&st, secRewrites, rewritesOut, func(r Rewrite) (string, ref, map[string]any) {
		var group *string
		extra := map[string]any{}
		if r.GroupId != nil {
			name := groupNames[*r.GroupId]
			group, extra["policy_group"] = &name, name
		}
		if r.EngineGroupId != nil {
			extra["engine_group"] = engineNames[*r.EngineGroupId]
		}
		return rewriteItemKey(group, r.Name, string(r.Type), r.Value), ref{r.Id, r.Revision}, extra
	}); err != nil {
		return fail(err)
	}
	if err := h.readHosting(ctx, q, &st); err != nil {
		return fail(err)
	}
	return st, nil
}

func readSingleton[T any](st *dnsState, section string, into **T, from any, revision int64) error {
	v, err := recast[T](from, nil)
	*into, st.revisions[section] = &v, revision
	return err
}

func readItems[T, From any](st *dnsState, section string, from []From, describe func(From) (string, ref, map[string]any)) (*[]T, error) {
	out := make([]T, 0, len(from))
	st.refs[section] = map[string]ref{}
	for _, f := range from {
		key, r, extra := describe(f)
		item, err := recast[T](f, extra)
		if err != nil {
			return nil, err
		}
		st.refs[section][key] = r
		out = append(out, item)
	}
	return &out, nil
}

func (st dnsState) digest() (string, error) {
	raw, err := json.Marshal(st.doc)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func (h *handlers) GetDnsConfig(ctx context.Context, req GetDnsConfigRequestObject) (GetDnsConfigResponseObject, error) {
	secrets := req.Params.IncludeSecrets != nil && *req.Params.IncludeSecrets
	if secrets && !PrincipalFrom(ctx).Role.AtLeast(auth.RoleAdmin) {
		return nil, coded(http.StatusForbidden, "forbidden", "only an administrator may read secrets")
	}
	var st dnsState
	// One transaction that excludes publishing, so the sections belong together.
	err := h.d.Store.InTx(ctx, func(tx pgx.Tx) error {
		if err := snapshot.Lock(ctx, tx); err != nil {
			return err
		}
		var err error
		st, err = h.readDNSConfig(ctx, tx)
		return err
	})
	if err != nil {
		return nil, err
	}
	digest, err := st.digest()
	if err != nil {
		return nil, err
	}
	if !secrets {
		st.doc = withoutSecrets(st.doc)
	}
	return GetDnsConfig200JSONResponse{Digest: digest, Version: st.version, Config: st.doc}, nil
}

// errUnchanged rolls back a batch whose settings were already in place.
var errUnchanged = errors.New("settings unchanged")

func (h *handlers) ApplyDnsConfig(ctx context.Context, req ApplyDnsConfigRequestObject) (ApplyDnsConfigResponseObject, error) {
	var b *batch
	var out DnsConfigResult
	fn := func(tx pgx.Tx) (auth.Change, error) {
		b, out = &batch{tx: tx}, DnsConfigResult{} // a retried transaction starts over
		if err := snapshot.Lock(ctx, tx); err != nil {
			return auth.Change{}, err
		}
		before, err := h.readDNSConfig(ctx, tx)
		if err != nil {
			return auth.Change{}, err
		}
		if out.Digest, err = before.digest(); err != nil {
			return auth.Change{}, err
		}
		if want := req.Body.IfDigest; want != nil && *want != out.Digest {
			return auth.Change{}, coded(http.StatusConflict, "config_changed", "the settings changed: their digest is %s, not %s", out.Digest, *want)
		}
		a := applier{h: h, b: b, st: before, ack: req.Body.AcknowledgeLicense != nil && *req.Body.AcknowledgeLicense}
		if err := a.apply(store.WithTx(context.WithValue(ctx, batchKey{}, b), tx), req.Body.Config); err != nil {
			return auth.Change{}, err
		}
		after, err := h.readDNSConfig(ctx, tx)
		if err != nil {
			return auth.Change{}, err
		}
		if out.Digest, err = after.digest(); err != nil {
			return auth.Change{}, err
		}
		out.Version = before.version
		var was, is map[string]any
		if out.Changes, was, is, err = diffDNSConfig(before.doc, after.doc); err != nil {
			return auth.Change{}, err
		}
		if len(out.Changes) == 0 {
			return auth.Change{}, errUnchanged
		}
		if a.ack {
			is["acknowledge_license"] = true // who accepted the terms belongs in the audit log
		}
		return auth.Change{Action: "applyDnsConfig", TargetType: "dns_config", TargetID: "global", Before: was, After: is}, nil
	}
	actor := PrincipalFrom(ctx).Actor()
	if req.Body.DryRun != nil && *req.Body.DryRun {
		if err := snapshot.DryRun(ctx, h.d.Store, h.d.Build, actor, fn); err != nil && !errors.Is(err, errUnchanged) {
			return nil, err
		}
		return ApplyDnsConfig200JSONResponse(out), nil
	}
	version, err := snapshot.Mutate(ctx, h.d.Store, h.d.Build, actor, fn)
	if errors.Is(err, errUnchanged) {
		return ApplyDnsConfig200JSONResponse(out), nil
	}
	if err != nil {
		return nil, err
	}
	for _, id := range b.newLists {
		h.refreshNewList(ctx, id)
	}
	out.Version, out.Applied = int64(version), true
	return ApplyDnsConfig200JSONResponse(out), nil
}

// applier turns a document into the operations of the single resources.
type applier struct {
	h   *handlers
	b   *batch
	st  dnsState
	ack bool
}

// at names the section and item an error belongs to, keeping its status and code.
func at(section, item string, err error) error {
	if err == nil {
		return nil
	}
	where := section
	if item != "" {
		where += " " + item
	}
	var a apiError
	var v validationError
	if status, body, ok := policyFailure(err); ok {
		return coded(status, body.Code, "%s: %s", where, body.Message)
	}
	switch {
	case errors.As(err, &a):
		a.msg = where + ": " + a.msg
		return a
	case errors.As(err, &v):
		return invalid("%s: %s", where, v.msg)
	}
	return fmt.Errorf("%s: %w", where, err)
}

// refused returns the error of the policy and rewrite operations, which answer some with a response.
func refused(resp any, err error) error {
	if err != nil {
		return err
	}
	var status int
	var e Error
	switch r := resp.(type) {
	case CreatePolicyGroup409JSONResponse:
		status, e = http.StatusConflict, Error(r.ErrorJSONResponse)
	case CreatePolicyGroup422JSONResponse:
		status, e = http.StatusUnprocessableEntity, Error(r)
	case UpdatePolicyGroup409JSONResponse:
		status, e = http.StatusConflict, Error(r)
	case UpdatePolicyGroup422JSONResponse:
		status, e = http.StatusUnprocessableEntity, Error(r)
	case CreateRewrite409JSONResponse:
		status, e = http.StatusConflict, Error(r.ErrorJSONResponse)
	case CreateRewrite422JSONResponse:
		status, e = http.StatusUnprocessableEntity, Error(r)
	case UpdateRewrite409JSONResponse:
		status, e = http.StatusConflict, Error(r)
	case UpdateRewrite422JSONResponse:
		status, e = http.StatusUnprocessableEntity, Error(r)
	default:
		return nil
	}
	return coded(status, e.Code, "%s", e.Message)
}

func sameJSON(a, b any) bool {
	x, errX := json.Marshal(a)
	y, errY := json.Marshal(b)
	return errX == nil && errY == nil && bytes.Equal(x, y)
}

// putSingleton updates a section without items when want differs from have.
func putSingleton[Body, T any](st dnsState, section string, want, have *T, update func(*Body) error) error {
	if want == nil || sameJSON(want, have) {
		return nil
	}
	body, err := recast[Body](want, map[string]any{"revision": st.revisions[section]})
	if err != nil {
		return err
	}
	return at(section, "", update(&body))
}

// items is one section of named items on its way into the database.
type items[T any] struct {
	section    string
	want, have map[string]T
	order      []string // of want
	refs       map[string]ref
}

// newItems indexes a section. A nil want leaves the section alone.
func newItems[T any](st dnsState, section string, want, have *[]T, key func(T) string) (items[T], error) {
	s := items[T]{section: section, want: map[string]T{}, have: map[string]T{}, refs: st.refs[section]}
	if want == nil {
		return s, nil
	}
	for _, i := range *have {
		s.have[key(i)] = i
	}
	for _, i := range *want {
		k := key(i)
		if _, dup := s.want[k]; dup {
			return s, invalid("%s: %q is listed twice", section, k)
		}
		s.want[k] = i
		s.order = append(s.order, k)
	}
	return s, nil
}

// remove deletes the stored items that are not wanted.
func (s items[T]) remove(del func(ref) error) error {
	for k := range s.have {
		if _, ok := s.want[k]; !ok {
			if err := at(s.section, k, del(s.refs[k])); err != nil {
				return err
			}
		}
	}
	return nil
}

// put creates the new items (stored false) and updates those that differ.
func (s items[T]) put(put func(item T, r ref, stored bool) error) error {
	for _, k := range s.order {
		have, stored := s.have[k]
		if stored && sameJSON(have, s.want[k]) {
			continue
		}
		if err := at(s.section, k, put(s.want[k], s.refs[k], stored)); err != nil {
			return err
		}
	}
	return nil
}

// itemBody is the request body of an item, with its engine group's name resolved.
func itemBody[Body any](st dnsState, item any, engineGroup *string, r ref, extra map[string]any) (*Body, error) {
	fields := map[string]any{"revision": r.revision}
	for k, v := range extra {
		fields[k] = v
	}
	if engineGroup != nil {
		id, ok := st.engines[*engineGroup]
		if !ok {
			return nil, coded(http.StatusUnprocessableEntity, "engine_group_not_found", "engine group %q does not exist", *engineGroup)
		}
		fields["engine_group_id"] = id
	}
	body, err := recast[Body](item, fields)
	return &body, err
}

func (a applier) apply(ctx context.Context, want DnsConfig) error {
	h, st, have := a.h, a.st, a.st.doc
	if err := putSingleton(st, secResolver, want.Resolver, have.Resolver, func(b *ResolverSettings) error {
		_, err := h.UpdateResolverSettings(ctx, UpdateResolverSettingsRequestObject{Body: b})
		return err
	}); err != nil {
		return err
	}
	if err := putSingleton(st, secResolution, want.Resolution, have.Resolution, func(b *ResolutionSettings) error {
		_, err := h.UpdateResolutionSettings(ctx, UpdateResolutionSettingsRequestObject{Body: b})
		return err
	}); err != nil {
		return err
	}
	if err := putSingleton(st, secDnssec, want.Dnssec, have.Dnssec, func(b *DnssecSettings) error {
		_, err := h.UpdateDnssecSettings(ctx, UpdateDnssecSettingsRequestObject{Body: b})
		return err
	}); err != nil {
		return err
	}
	if err := putSingleton(st, secAccess, want.AccessControl, have.AccessControl, func(b *AccessControl) error {
		_, err := h.UpdateAccessControl(ctx, UpdateAccessControlRequestObject{Body: b})
		return err
	}); err != nil {
		return err
	}
	if err := putSingleton(st, secSafeSearch, want.SafeSearch, have.SafeSearch, func(b *GlobalSafeSearch) error {
		_, err := h.UpdateGlobalSafeSearch(ctx, UpdateGlobalSafeSearchRequestObject{Body: b})
		return err
	}); err != nil {
		return err
	}
	if want.Allowlist != nil && !sameJSON(want.Allowlist, have.Allowlist) {
		_, err := h.UpdateAllowlist(ctx, UpdateAllowlistRequestObject{Body: &Allowlist{Domains: *want.Allowlist, Revision: st.revisions[secAllowlist]}})
		if err != nil {
			return at(secAllowlist, "", err)
		}
	}
	if err := a.upstreams(ctx, want.Upstreams); err != nil {
		return err
	}
	if err := a.forwardZones(ctx, want.ForwardZones); err != nil {
		return err
	}
	if err := a.filtering(ctx, want); err != nil {
		return err
	}
	return a.hosted(ctx, want)
}

func (a applier) upstreams(ctx context.Context, want *[]DnsConfigUpstream) error {
	s, err := newItems(a.st, secUpstreams, want, a.st.doc.Upstreams, func(u DnsConfigUpstream) string { return strings.TrimSpace(u.Name) })
	if err != nil {
		return err
	}
	if err := s.remove(func(r ref) error {
		_, err := a.h.DeleteUpstream(ctx, DeleteUpstreamRequestObject{Id: r.id, Params: DeleteUpstreamParams{Revision: r.revision}})
		return err
	}); err != nil {
		return err
	}
	return s.put(func(u DnsConfigUpstream, r ref, stored bool) error {
		body, err := itemBody[UpstreamInput](a.st, u, u.EngineGroup, r, nil)
		if err != nil {
			return err
		}
		if stored {
			_, err = a.h.UpdateUpstream(ctx, UpdateUpstreamRequestObject{Id: r.id, Body: body})
		} else {
			_, err = a.h.CreateUpstream(ctx, CreateUpstreamRequestObject{Body: body})
		}
		return err
	})
}

func (a applier) forwardZones(ctx context.Context, want *[]DnsConfigForwardZone) error {
	s, err := newItems(a.st, secForwardZones, want, a.st.doc.ForwardZones, func(z DnsConfigForwardZone) string {
		if d, err := dnssecconf.ValidateDomain(z.Domain); err == nil {
			return d
		}
		return z.Domain
	})
	if err != nil {
		return err
	}
	if err := s.remove(func(r ref) error {
		_, err := a.h.DeleteForwardZone(ctx, DeleteForwardZoneRequestObject{Id: r.id, Params: DeleteForwardZoneParams{Revision: r.revision}})
		return err
	}); err != nil {
		return err
	}
	return s.put(func(z DnsConfigForwardZone, r ref, stored bool) error {
		if stored {
			body, err := itemBody[UpdateForwardZoneJSONRequestBody](a.st, z, z.EngineGroup, r, nil)
			if err == nil {
				_, err = a.h.UpdateForwardZone(ctx, UpdateForwardZoneRequestObject{Id: r.id, Body: body})
			}
			return err
		}
		body, err := itemBody[CreateForwardZoneJSONRequestBody](a.st, z, z.EngineGroup, r, nil)
		if err == nil {
			_, err = a.h.CreateForwardZone(ctx, CreateForwardZoneRequestObject{Body: body})
		}
		return err
	})
}

// filtering applies lists, categories, policy groups and rewrites, which refer to each other: what is
// no longer wanted goes first, then each section after the ones it refers to.
func (a applier) filtering(ctx context.Context, want DnsConfig) error {
	h, st := a.h, a.st
	lists, err := newItems(st, secFilterLists, want.FilterLists, st.doc.FilterLists, func(l DnsConfigFilterList) string { return strings.TrimSpace(l.Name) })
	if err != nil {
		return err
	}
	groups, err := newItems(st, secGroups, want.PolicyGroups, st.doc.PolicyGroups, func(g DnsConfigPolicyGroup) string { return g.Name })
	if err != nil {
		return err
	}
	rewrites, err := newItems(st, secRewrites, want.Rewrites, st.doc.Rewrites, func(r DnsConfigRewrite) string {
		if v, err := validateRewrite(RewriteInput{Name: r.Name, Type: RewriteInputType(r.Type), Value: r.Value}); err == nil {
			return rewriteItemKey(r.PolicyGroup, v.Name, v.Type, v.Value)
		}
		return rewriteItemKey(r.PolicyGroup, r.Name, string(r.Type), r.Value)
	})
	if err != nil {
		return err
	}
	if err := rewrites.remove(func(r ref) error {
		_, err := h.DeleteRewrite(ctx, DeleteRewriteRequestObject{Id: r.id, Params: DeleteRewriteParams{Revision: r.revision}})
		return err
	}); err != nil {
		return err
	}
	if err := groups.remove(func(r ref) error {
		_, err := h.DeletePolicyGroup(ctx, DeletePolicyGroupRequestObject{Id: r.id, Params: DeletePolicyGroupParams{Revision: r.revision}})
		return err
	}); err != nil {
		return err
	}
	if err := lists.remove(func(r ref) error {
		_, err := h.DeleteFilterList(ctx, DeleteFilterListRequestObject{Id: r.id, Params: DeleteFilterListParams{Revision: r.revision}})
		return err
	}); err != nil {
		return err
	}

	if err := lists.put(func(l DnsConfigFilterList, r ref, stored bool) error {
		body, err := itemBody[FilterListInput](st, l, l.EngineGroup, r, nil)
		if err != nil {
			return err
		}
		if stored {
			_, err = h.UpdateFilterList(ctx, UpdateFilterListRequestObject{Id: r.id, Body: body})
		} else {
			_, err = h.CreateFilterList(ctx, CreateFilterListRequestObject{Body: body})
		}
		return err
	}); err != nil {
		return err
	}
	if err := a.categories(ctx, want.FilterCategories); err != nil {
		return err
	}

	// A network may move between groups: free what each group gives up before any group claims it.
	for k, g := range groups.want {
		old, ok := groups.have[k]
		if !ok {
			continue
		}
		gone := slices.DeleteFunc(slices.Clone(old.Cidrs), func(c string) bool { return slices.Contains(g.Cidrs, c) })
		if _, err := a.b.tx.Exec(ctx, "delete from policy_group_cidrs where group_id = $1 and cidr = any($2::cidr[])", groups.refs[k].id, gone); err != nil {
			return err
		}
	}
	listIDs, err := idsByName(ctx, a.b.tx, "select name, id from filter_lists where not managed_by_catalog")
	if err != nil {
		return err
	}
	if err := groups.put(func(g DnsConfigPolicyGroup, r ref, stored bool) error {
		ids := []uuid.UUID{}
		if g.FilterLists != nil {
			for _, name := range *g.FilterLists {
				id, ok := listIDs[name]
				if !ok {
					return coded(http.StatusUnprocessableEntity, "validation_failed", "filter list %q does not exist", name)
				}
				ids = append(ids, id)
			}
		}
		extra := map[string]any{"filter_list_ids": ids, "acknowledge_license": a.ack}
		if stored {
			body, err := itemBody[UpdatePolicyGroupJSONRequestBody](st, g, g.EngineGroup, r, extra)
			if err != nil {
				return err
			}
			return refused(h.UpdatePolicyGroup(ctx, UpdatePolicyGroupRequestObject{Id: r.id, Body: body}))
		}
		body, err := itemBody[CreatePolicyGroupJSONRequestBody](st, g, g.EngineGroup, r, extra)
		if err != nil {
			return err
		}
		return refused(h.CreatePolicyGroup(ctx, CreatePolicyGroupRequestObject{Body: body}))
	}); err != nil {
		return err
	}

	groupIDs, err := idsByName(ctx, a.b.tx, "select name, id from policy_groups")
	if err != nil {
		return err
	}
	return rewrites.put(func(w DnsConfigRewrite, r ref, stored bool) error {
		extra := map[string]any{}
		if w.PolicyGroup != nil {
			id, ok := groupIDs[*w.PolicyGroup]
			if !ok {
				return coded(http.StatusUnprocessableEntity, "validation_failed", "policy group %q does not exist", *w.PolicyGroup)
			}
			extra["group_id"] = id
		}
		if stored {
			body, err := itemBody[UpdateRewriteJSONRequestBody](st, w, w.EngineGroup, r, extra)
			if err != nil {
				return err
			}
			return refused(h.UpdateRewrite(ctx, UpdateRewriteRequestObject{Id: r.id, Body: body}))
		}
		body, err := itemBody[CreateRewriteJSONRequestBody](st, w, w.EngineGroup, r, extra)
		if err != nil {
			return err
		}
		return refused(h.CreateRewrite(ctx, CreateRewriteRequestObject{Body: body}))
	})
}

// categorySources is the state of every source of cat, in the order of the catalog: as chosen, or
// without a choice as the catalog has it.
func categorySources(cat catalog.Category, chosen *[]DnsConfigCategorySource) []DnsConfigCategorySource {
	out := make([]DnsConfigCategorySource, 0, len(cat.Sources))
	for _, s := range cat.Sources {
		on := s.DefaultEnabled
		if chosen != nil {
			on = slices.Contains(*chosen, DnsConfigCategorySource{Key: s.Key, Enabled: true})
		}
		out = append(out, DnsConfigCategorySource{Key: s.Key, Enabled: on})
	}
	return out
}

// categories sets the catalog categories; the catalog fixes which exist, so one left out is off.
func (a applier) categories(ctx context.Context, want *[]DnsConfigCategory) error {
	if want == nil {
		return nil
	}
	s, err := newItems(a.st, secCategories, want, a.st.doc.FilterCategories, func(c DnsConfigCategory) string { return c.Key })
	if err != nil {
		return err
	}
	for _, k := range s.order {
		if _, ok := s.have[k]; !ok {
			return coded(http.StatusUnprocessableEntity, "unknown_category", "%s: unknown category %s", secCategories, k)
		}
	}
	for _, have := range *a.st.doc.FilterCategories {
		c, ok := s.want[have.Key]
		if !ok {
			c = DnsConfigCategory{Key: have.Key, Mode: DnsConfigCategoryMode(store.CategoryOff)}
		}
		cat, _ := a.h.d.Catalog.Category(have.Key)
		if c.Sources != nil {
			for _, src := range *c.Sources {
				if _, ok := a.h.d.Catalog.Source(have.Key, src.Key); !ok {
					return coded(http.StatusUnprocessableEntity, "unknown_source", "%s: category %s has no source %s", secCategories, have.Key, src.Key)
				}
			}
		}
		sources := categorySources(cat, c.Sources)
		if c.Mode == have.Mode && slices.Equal(sources, categorySources(cat, have.Sources)) {
			continue
		}
		c.Sources = &sources
		body, err := recast[FilterCategoryUpdate](c, map[string]any{"revision": s.refs[have.Key].revision, "acknowledge_license": a.ack})
		if err != nil {
			return err
		}
		if _, err := a.h.UpdateFilterCategory(ctx, UpdateFilterCategoryRequestObject{Key: have.Key, Body: &body}); err != nil {
			return at(secCategories, have.Key, err)
		}
	}
	return nil
}

func idsByName(ctx context.Context, tx pgx.Tx, query string) (map[string]uuid.UUID, error) {
	rows, err := tx.Query(ctx, query)
	if err != nil {
		return nil, err
	}
	out := map[string]uuid.UUID{}
	var name string
	var id uuid.UUID
	_, err = pgx.ForEachRow(rows, []any{&name, &id}, func() error { out[name] = id; return nil })
	return out, err
}

// diffDNSConfig lists what differs between two documents, and returns both reduced to that for the
// audit log.
func diffDNSConfig(before, after DnsConfig) ([]DnsConfigChange, map[string]any, map[string]any, error) {
	type section struct {
		name          string
		before, after any
	}
	changes := []DnsConfigChange{}
	was, is := map[string]any{}, map[string]any{}
	for _, s := range []section{
		{secResolver, before.Resolver, after.Resolver}, {secResolution, before.Resolution, after.Resolution},
		{secDnssec, before.Dnssec, after.Dnssec}, {secAccess, before.AccessControl, after.AccessControl},
		{secSafeSearch, before.SafeSearch, after.SafeSearch}, {secAllowlist, before.Allowlist, after.Allowlist}, {secOdoh, before.Odoh, after.Odoh},
	} {
		if !sameJSON(s.before, s.after) {
			changes = append(changes, DnsConfigChange{Section: s.name, Action: "updated"})
			was[s.name], is[s.name] = s.before, s.after
		}
	}
	diffItems := func(name string, x, y any) error {
		a, orderA, err := byKey(name, x)
		if err != nil {
			return err
		}
		b, orderB, err := byKey(name, y)
		if err != nil {
			return err
		}
		var gone, now []any
		for _, k := range orderA {
			if _, ok := b[k]; !ok {
				changes = append(changes, DnsConfigChange{Section: name, Action: "deleted", Name: k})
				gone = append(gone, a[k])
			}
		}
		for _, k := range orderB {
			old, ok := a[k]
			switch {
			case !ok:
				changes = append(changes, DnsConfigChange{Section: name, Action: "created", Name: k})
			case !sameJSON(old, b[k]):
				changes = append(changes, DnsConfigChange{Section: name, Action: "updated", Name: k})
				gone = append(gone, old)
			default:
				continue
			}
			now = append(now, b[k])
		}
		if len(gone) > 0 {
			was[name] = gone
		}
		if len(now) > 0 {
			is[name] = now
		}
		return nil
	}
	for _, s := range []section{
		{secUpstreams, before.Upstreams, after.Upstreams}, {secForwardZones, before.ForwardZones, after.ForwardZones},
		{secFilterLists, before.FilterLists, after.FilterLists}, {secCategories, before.FilterCategories, after.FilterCategories},
		{secGroups, before.PolicyGroups, after.PolicyGroups}, {secRewrites, before.Rewrites, after.Rewrites},
		{secTsigKeys, before.TsigKeys, after.TsigKeys}, {secAnchors, before.TrustAnchors, after.TrustAnchors},
		{secNegative, before.NegativeTrustAnchors, after.NegativeTrustAnchors}, {secRpzZones, before.RpzZones, after.RpzZones},
		{secCatalogs, before.CatalogZones, after.CatalogZones}, {secZones, before.Zones, after.Zones},
	} {
		if err := diffItems(s.name, s.before, s.after); err != nil {
			return nil, nil, nil, err
		}
	}
	for _, m := range []map[string]any{was, is} { // the audit log shows that a secret changed, not the secret
		for _, section := range []string{secTsigKeys, secRpzZones} {
			items, _ := m[section].([]any)
			for _, i := range items {
				fields, _ := i.(map[string]any)
				for _, k := range []string{"secret", "tsig_secret"} {
					if s, ok := fields[k].(string); ok {
						sum := sha256.Sum256([]byte(s))
						fields[k] = "sha256:" + hex.EncodeToString(sum[:8])
					}
				}
			}
		}
	}
	return changes, was, is, nil
}

// byKey indexes the items of a section by the key a change names them with.
func byKey(section string, list any) (map[string]any, []string, error) {
	raw, err := json.Marshal(list)
	if err != nil {
		return nil, nil, err
	}
	var parsed []map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, nil, err
	}
	out, order := map[string]any{}, []string{}
	for _, i := range parsed {
		str := func(k string) string { s, _ := i[k].(string); return s }
		key := str("name")
		switch section {
		case secForwardZones, secNegative:
			key = str("domain")
		case secAnchors:
			key = anchorKey(str("zone"), str("ds"))
		case secCategories:
			key = str("key")
		case secRewrites:
			var group *string
			if g := str("policy_group"); g != "" {
				group = &g
			}
			key = rewriteItemKey(group, key, str("type"), str("value"))
		}
		out[key], order = i, append(order, key)
	}
	return out, order, nil
}
