package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/piwi3910/nexora/mgmt/internal/dnssec"
)

// Split-DNS DNSSEC across the views of one zone family. The family endpoints take the default
// zone's ID; the per-view endpoints in dnssec_zone.go take the ID of one concrete view (a
// default's ID included), since keys, DS and rollovers belong to a single view.

func viewNameOut(name string) string {
	if name == "" {
		return "default"
	}
	return name
}

func familyDSEntriesOut(es []dnssec.FamilyDSEntry) []FamilyDSEntry {
	out := make([]FamilyDSEntry, 0, len(es))
	for _, e := range es {
		out = append(out, FamilyDSEntry{ViewId: e.ViewID, ViewName: viewNameOut(e.ViewName), KeyId: e.KeyID, KeyTag: int(e.KeyTag),
			Algorithm: int(e.Algorithm), Status: FamilyDSEntryStatus(e.Status), Ds: e.DS})
	}
	return out
}

func familyDSOut(s *dnssec.FamilyDSSummary) FamilyDS {
	out := FamilyDS{FamilyId: s.FamilyID, Name: s.Name, Algorithm: int(s.Algorithm), Views: make([]FamilyDSView, 0, len(s.Views)),
		Desired: s.Desired, Count: s.Count, CountWithRetiring: s.CountWithRetiring, Threshold: s.Threshold, Warn: s.Warn, WarnTransition: s.WarnTransition}
	if out.Desired == nil {
		out.Desired = []string{}
	}
	for _, v := range s.Views {
		out.Views = append(out.Views, FamilyDSView{ViewId: v.ViewID, ViewName: viewNameOut(v.ViewName), State: FamilyDSViewState(v.State), Signed: v.Signed,
			Pending: familyDSEntriesOut(v.Pending), Active: familyDSEntriesOut(v.Active), Retiring: familyDSEntriesOut(v.Retiring)})
	}
	return out
}

func trustCellsOut(cs []dnssec.TrustCell) []DnssecTrustCell {
	out := make([]DnssecTrustCell, 0, len(cs))
	for _, c := range cs {
		out = append(out, DnssecTrustCell{ParentFamilyId: c.ParentFamilyID, ChildFamilyId: c.ChildFamilyID, ParentName: c.ParentName, ChildName: c.ChildName,
			ParentViewId: c.ParentViewID, ChildViewId: c.ChildViewID, ParentView: c.ParentView, ChildView: c.ChildView, Class: DnssecTrustCellClass(c.Class),
			Reason: c.Reason, ExampleCidrs: prefixesOut(c.CIDRs), CidrCount: c.CIDRCount})
	}
	return out
}

func trustOut(r *dnssec.TrustReport) DnssecTrust {
	p := DnssecParentTrust{Kind: DnssecParentTrustKind(r.Parent.Kind), Acknowledged: r.Parent.Acknowledged, AckRevision: r.Parent.AckRevision, AcknowledgedAt: r.Parent.AcknowledgedAt}
	if p.Kind == "" {
		p.Kind = "none"
	}
	if r.Parent.ZoneID != uuid.Nil {
		id := r.Parent.ZoneID
		p.ZoneId = &id
	}
	if r.Parent.Name != "" {
		n := r.Parent.Name
		p.Name = &n
	}
	if r.Parent.AcknowledgedBy != "" {
		by := r.Parent.AcknowledgedBy
		p.AcknowledgedBy = &by
	}
	return DnssecTrust{FamilyId: r.FamilyID, Name: r.Name, Parent: p, Mixed: r.Mixed, Status: DnssecTrustStatus(r.Status),
		Cells: trustCellsOut(r.Cells), Blocking: trustCellsOut(r.Blocking)}
}

// dnssecConflict maps the family-level DNSSEC refusals to their 409 body, or nil for other errors.
func dnssecConflict(err error) *DnssecConflictError {
	var am *dnssec.AlgorithmMismatchError
	var te *dnssec.TrustError
	switch {
	case errors.As(err, &am):
		conflicts := make([]DnssecAlgorithmConflict, 0, len(am.Conflicts))
		for v, a := range am.Conflicts {
			conflicts = append(conflicts, DnssecAlgorithmConflict{View: v, Algorithm: int(a)})
		}
		slices.SortFunc(conflicts, func(a, b DnssecAlgorithmConflict) int { return strings.Compare(a.View, b.View) })
		req := int(am.Requested)
		return &DnssecConflictError{Code: "dnssec_algorithm_mismatch", Message: am.Error(), RequestedAlgorithm: &req, Conflicts: &conflicts}
	case errors.As(err, &te):
		body := &DnssecConflictError{Message: te.Error()}
		if errors.Is(te.Kind, dnssec.ErrMixedUnacknowledged) {
			body.Code = "dnssec_external_parent_unacknowledged"
			return body
		}
		body.Code = "dnssec_trust"
		cells := trustCellsOut(te.Cells)
		body.Cells = &cells
		return body
	case errors.Is(err, dnssec.ErrAlgorithmMismatch):
		return &DnssecConflictError{Code: "dnssec_algorithm_mismatch", Message: err.Error()}
	case errors.Is(err, dnssec.ErrMixedUnacknowledged):
		return &DnssecConflictError{Code: "dnssec_external_parent_unacknowledged", Message: err.Error()}
	case errors.Is(err, dnssec.ErrTrustCells):
		return &DnssecConflictError{Code: "dnssec_trust", Message: err.Error(), Cells: &[]DnssecTrustCell{}}
	case errors.Is(err, dnssec.ErrParentHosted):
		return &DnssecConflictError{Code: "parent_hosted", Message: err.Error()}
	}
	return nil
}

// writeDnssecConflict answers 409 with the structured body when err is a family DNSSEC refusal.
func writeDnssecConflict(w http.ResponseWriter, err error) bool {
	body := dnssecConflict(err)
	if body == nil {
		return false
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusConflict)
	_ = json.NewEncoder(w).Encode(body)
	return true
}

func (h *handlers) GetZoneFamilyDs(ctx context.Context, req GetZoneFamilyDsRequestObject) (GetZoneFamilyDsResponseObject, error) {
	if _, err := h.family(ctx, req.ZoneId); err != nil {
		return nil, viewErr(err)
	}
	s, err := h.d.ZoneDNSSEC.FamilyDS(ctx, req.ZoneId)
	if err != nil {
		return nil, err
	}
	return GetZoneFamilyDs200JSONResponse(familyDSOut(s)), nil
}

func (h *handlers) GetZoneDnssecTrust(ctx context.Context, req GetZoneDnssecTrustRequestObject) (GetZoneDnssecTrustResponseObject, error) {
	if _, err := h.family(ctx, req.ZoneId); err != nil {
		return nil, viewErr(err)
	}
	r, err := h.d.ZoneDNSSEC.FamilyTrust(ctx, req.ZoneId)
	if err != nil {
		return nil, err
	}
	return GetZoneDnssecTrust200JSONResponse(trustOut(r)), nil
}

func (h *handlers) AcknowledgeZoneExternalParent(ctx context.Context, req AcknowledgeZoneExternalParentRequestObject) (AcknowledgeZoneExternalParentResponseObject, error) {
	if _, err := h.family(ctx, req.ZoneId); err != nil {
		return nil, viewErr(err)
	}
	if err := h.d.ZoneDNSSEC.AcknowledgeExternalParent(ctx, PrincipalFrom(ctx).Actor(), req.ZoneId, req.Body.Revision); err != nil {
		return nil, err
	}
	r, err := h.d.ZoneDNSSEC.FamilyTrust(ctx, req.ZoneId)
	if err != nil {
		return nil, err
	}
	return AcknowledgeZoneExternalParent200JSONResponse(trustOut(r)), nil
}
