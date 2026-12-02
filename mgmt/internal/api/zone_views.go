package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"strings"

	"github.com/google/uuid"

	"github.com/piwi3910/nexora/mgmt/internal/store"
	"github.com/piwi3910/nexora/mgmt/internal/zone"
)

// zoneViewOut renders one concrete view of a family.
func zoneViewOut(z *zone.Zone) ZoneView {
	family := z.ID
	if z.ViewOf != nil {
		family = *z.ViewOf
	}
	name := "default"
	if z.ViewOf != nil {
		name = z.ViewName
	}
	return ZoneView{
		Id: z.ID, FamilyId: family, Name: name, IsDefault: z.ViewOf == nil, Kind: ZoneViewKind(z.Kind),
		State: ZoneViewState(z.State), MatchCidrs: prefixesOut(z.MatchCIDRs), Revision: z.Revision,
		ConfigRevision: z.ConfigRevision, Serial: int64(z.Serial), Loaded: z.Loaded, EngineGroupId: z.EngineGroupID,
	}
}

func zoneViewListOut(f *zone.Family) ZoneViewList {
	out := ZoneViewList{Items: make([]ZoneView, 0, 1+len(f.Views))}
	for _, z := range f.All() {
		out.Items = append(out.Items, zoneViewOut(z))
	}
	return out
}

// splitBlockersOut renders capability blockers.
func splitBlockersOut(bs []zone.Blocker) []SplitDNSBlocker {
	out := make([]SplitDNSBlocker, 0, len(bs))
	for _, b := range bs {
		missing := b.Missing
		if missing == nil {
			missing = []string{}
		}
		var reason *string
		if b.Reason != "" {
			r := b.Reason
			reason = &r
		}
		out = append(out, SplitDNSBlocker{Kind: SplitDNSBlockerKind(b.Kind), Id: b.ID, Name: b.Name, Missing: missing, Reason: reason})
	}
	return out
}

// incompatibleBody returns the 409 split_dns_incompatible body when err is a refused capability
// gate, else nil.
func incompatibleBody(err error) *ViewConflictError {
	var ie *zone.IncompatibleError
	if !errors.As(err, &ie) {
		return nil
	}
	blockers := splitBlockersOut(ie.Blockers)
	return &ViewConflictError{Code: "split_dns_incompatible", Message: fmt.Sprintf("%d engine or management instance(s) cannot serve split DNS", len(blockers)), Blockers: &blockers}
}

// viewErr maps the errors of the zone family service: ValidationError to 400 with its code,
// ConflictError to 409 with its code, an unknown engine group to 422; the rest passes through.
// An IncompatibleError is answered by the handlers with a typed 409 (incompatibleBody).
func viewErr(err error) error {
	var zve *zone.ValidationError
	if errors.As(err, &zve) {
		return coded(http.StatusBadRequest, zve.Code, "%s", zve.Message)
	}
	if errors.Is(err, zone.ErrUnknownEngineGroup) {
		return coded(http.StatusUnprocessableEntity, "engine_group_not_found", "%s", err.Error())
	}
	return conflictErr(err)
}

// conflictErr maps a zone.ConflictError to 409 with its code; other errors pass through.
func conflictErr(err error) error {
	// A DNSSEC trust refusal keeps its structured body (cells); mapError writes it.
	if dnssecConflict(err) != nil {
		return err
	}
	var ce *zone.ConflictError
	if errors.As(err, &ce) {
		return coded(http.StatusConflict, ce.Code, "%s", ce.Message)
	}
	var ie *zone.IncompatibleError
	if errors.As(err, &ie) {
		return coded(http.StatusConflict, "split_dns_incompatible", "%s", ie.Error())
	}
	return err
}

// family loads the family of default zone zoneID. A named view's ID is refused: views hang off
// their default.
func (h *handlers) family(ctx context.Context, zoneID uuid.UUID) (*zone.Family, error) {
	f, err := h.d.Zones.GetFamily(ctx, zoneID)
	if err != nil {
		return nil, err
	}
	if f.Default.ID != zoneID {
		return nil, coded(http.StatusBadRequest, "not_a_family", "zone %s is a named view; use the ID of its default zone %s", zoneID, f.Default.ID)
	}
	return f, nil
}

// familyView returns the view viewID of the family of default zone zoneID (the default itself
// included).
func (h *handlers) familyView(ctx context.Context, zoneID, viewID uuid.UUID) (*zone.Zone, error) {
	f, err := h.family(ctx, zoneID)
	if err != nil {
		return nil, err
	}
	for _, z := range f.All() {
		if z.ID == viewID {
			return z, nil
		}
	}
	return nil, fmt.Errorf("view %s of zone %s: %w", viewID, zoneID, store.ErrNotFound)
}

func (h *handlers) ListZoneViews(ctx context.Context, req ListZoneViewsRequestObject) (ListZoneViewsResponseObject, error) {
	f, err := h.family(ctx, req.ZoneId)
	if err != nil {
		return nil, viewErr(err)
	}
	return ListZoneViews200JSONResponse(zoneViewListOut(f)), nil
}

func (h *handlers) GetZoneView(ctx context.Context, req GetZoneViewRequestObject) (GetZoneViewResponseObject, error) {
	z, err := h.familyView(ctx, req.ZoneId, req.ViewId)
	if err != nil {
		return nil, viewErr(err)
	}
	return GetZoneView200JSONResponse(zoneViewOut(z)), nil
}

func (h *handlers) CreateZoneView(ctx context.Context, req CreateZoneViewRequestObject) (CreateZoneViewResponseObject, error) {
	b := req.Body
	in := zone.CreateViewInput{Name: b.Name, CIDRs: b.Cidrs}
	if b.Kind != nil {
		in.Kind = string(*b.Kind)
	}
	if b.CloneDefault != nil {
		in.CloneFromDefault = *b.CloneDefault
	}
	if b.Nameservers != nil {
		in.Nameservers = *b.Nameservers
	}
	if b.Primaries != nil {
		in.Primaries = zoneEndpointsIn(*b.Primaries)
	}
	if _, err := h.family(ctx, req.ZoneId); err != nil {
		return nil, viewErr(err)
	}
	z, err := h.d.Zones.CreateView(ctx, PrincipalFrom(ctx).Actor(), req.ZoneId, in)
	if err != nil {
		return nil, viewErr(err)
	}
	return CreateZoneView201JSONResponse(zoneViewOut(z)), nil
}

func (h *handlers) UpdateZoneView(ctx context.Context, req UpdateZoneViewRequestObject) (UpdateZoneViewResponseObject, error) {
	if _, err := h.familyView(ctx, req.ZoneId, req.ViewId); err != nil {
		return nil, viewErr(err)
	}
	b := req.Body
	in := zone.UpdateViewInput{Revision: b.Revision, Name: b.Name, CIDRs: b.Cidrs}
	z, err := h.d.Zones.UpdateView(ctx, PrincipalFrom(ctx).Actor(), req.ViewId, in)
	if err != nil {
		return nil, viewErr(err)
	}
	return UpdateZoneView200JSONResponse(zoneViewOut(z)), nil
}

func (h *handlers) DeleteZoneView(ctx context.Context, req DeleteZoneViewRequestObject) (DeleteZoneViewResponseObject, error) {
	if _, err := h.familyView(ctx, req.ZoneId, req.ViewId); err != nil {
		return nil, viewErr(err)
	}
	if err := h.d.Zones.DeleteView(ctx, PrincipalFrom(ctx).Actor(), req.ViewId, req.Params.Revision); err != nil {
		return nil, viewErr(err)
	}
	return DeleteZoneView204Response{}, nil
}

func (h *handlers) ActivateZoneView(ctx context.Context, req ActivateZoneViewRequestObject) (ActivateZoneViewResponseObject, error) {
	if _, err := h.familyView(ctx, req.ZoneId, req.ViewId); err != nil {
		return nil, viewErr(err)
	}
	z, err := h.d.Zones.ActivateView(ctx, PrincipalFrom(ctx).Actor(), req.ViewId, req.Body.Revision)
	if body := incompatibleBody(err); body != nil {
		var resp ActivateZoneView409JSONResponse
		if err := resp.FromViewConflictError(*body); err != nil {
			return nil, err
		}
		return resp, nil
	}
	if err != nil {
		return nil, viewErr(err)
	}
	return ActivateZoneView200JSONResponse(zoneViewOut(z)), nil
}

func (h *handlers) SetZoneEngineGroup(ctx context.Context, req SetZoneEngineGroupRequestObject) (SetZoneEngineGroupResponseObject, error) {
	if _, err := h.family(ctx, req.ZoneId); err != nil {
		return nil, viewErr(err)
	}
	f, err := h.d.Zones.SetEngineGroup(ctx, PrincipalFrom(ctx).Actor(), req.ZoneId, req.Body.Revision, req.Body.EngineGroupId)
	if body := incompatibleBody(err); body != nil {
		return SetZoneEngineGroup409JSONResponse(*body), nil
	}
	if errors.Is(err, zone.ErrCatalogManaged) {
		return nil, zoneErr(err)
	}
	if err != nil {
		return nil, viewErr(err)
	}
	return SetZoneEngineGroup200JSONResponse(zoneViewListOut(f)), nil
}

func (h *handlers) ListZoneTransferKeys(ctx context.Context, req ListZoneTransferKeysRequestObject) (ListZoneTransferKeysResponseObject, error) {
	if _, err := h.family(ctx, req.ZoneId); err != nil {
		return nil, viewErr(err)
	}
	bs, err := h.d.Zones.ListTransferBindings(ctx, req.ZoneId)
	if err != nil {
		return nil, viewErr(err)
	}
	out := ZoneTransferBindingList{Items: make([]ZoneTransferBinding, 0, len(bs))}
	for _, b := range bs {
		out.Items = append(out.Items, ZoneTransferBinding{ViewId: b.ViewID, KeyId: b.KeyID})
	}
	return ListZoneTransferKeys200JSONResponse(out), nil
}

func (h *handlers) BindZoneTransferKey(ctx context.Context, req BindZoneTransferKeyRequestObject) (BindZoneTransferKeyResponseObject, error) {
	if _, err := h.familyView(ctx, req.ZoneId, req.ViewId); err != nil {
		return nil, viewErr(err)
	}
	z, err := h.d.Zones.BindTransferKey(ctx, PrincipalFrom(ctx).Actor(), req.ViewId, req.Body.Revision, req.KeyId)
	if err != nil {
		return nil, viewErr(err)
	}
	return BindZoneTransferKey200JSONResponse(zoneViewOut(z)), nil
}

func (h *handlers) UnbindZoneTransferKey(ctx context.Context, req UnbindZoneTransferKeyRequestObject) (UnbindZoneTransferKeyResponseObject, error) {
	if _, err := h.familyView(ctx, req.ZoneId, req.ViewId); err != nil {
		return nil, viewErr(err)
	}
	z, err := h.d.Zones.UnbindTransferKey(ctx, PrincipalFrom(ctx).Actor(), req.ViewId, req.Params.Revision, req.KeyId)
	if err != nil {
		return nil, viewErr(err)
	}
	return UnbindZoneTransferKey200JSONResponse(zoneViewOut(z)), nil
}

// PreviewZoneView reports which view serves a client address and whether that view's query ACL
// admits it. It reads the stored family only; nothing is resolved and no DNS request is made.
func (h *handlers) PreviewZoneView(ctx context.Context, req PreviewZoneViewRequestObject) (PreviewZoneViewResponseObject, error) {
	addr, err := netip.ParseAddr(strings.TrimSpace(req.Body.Address))
	if err != nil {
		return nil, coded(http.StatusBadRequest, "invalid_address", "%q is not an IP address", req.Body.Address)
	}
	addr = addr.Unmap().WithZone("")
	f, err := h.family(ctx, req.ZoneId)
	if err != nil {
		return nil, viewErr(err)
	}
	z, matched, err := f.Select(addr)
	if err != nil {
		return nil, err
	}
	out := ZoneViewPreview{Address: addr.String(), View: zoneViewOut(z)}
	if matched.IsValid() {
		m := matched.String()
		out.MatchedCidr = &m
	}
	cidrs := prefixesOut(z.AllowQueryCIDRs)
	allow := z.AllowQueryCIDRs
	out.QueryAcl.Source = ZoneViewPreviewQueryAclSourceZone
	if len(allow) == 0 {
		ac, err := scanAccessControl(h.d.Store.Pool.QueryRow(ctx, accessControlSelect))
		if err != nil {
			return nil, err
		}
		out.QueryAcl.Source = ZoneViewPreviewQueryAclSourceAccessControl
		cidrs = []string{}
		if ac.AuthoritativeAllowCidrs != nil {
			cidrs = *ac.AuthoritativeAllowCidrs
		}
		for _, c := range cidrs {
			if p, err := netip.ParsePrefix(c); err == nil {
				allow = append(allow, p)
			}
		}
	}
	out.QueryAcl.Cidrs = cidrs
	for _, p := range allow {
		if p.Contains(addr) {
			out.QueryAcl.Allowed = true
			break
		}
	}
	return PreviewZoneView200JSONResponse(out), nil
}
