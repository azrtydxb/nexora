package zone

import (
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/piwi3910/nexora/mgmt/internal/store"
)

// ErrNotFound and ErrConflict are the store sentinels, wrapped with detail.
var (
	ErrNotFound = store.ErrNotFound
	ErrConflict = store.ErrConflict
)

// ErrReadOnly refuses record changes on secondary zones.
var ErrReadOnly = errors.New("zone is a secondary zone and read-only")

// ErrUnknownEngineGroup is returned when a zone names an engine group that does not exist.
var ErrUnknownEngineGroup = errors.New("engine group does not exist")

// LineError locates a problem in submitted zone data.
type LineError struct {
	Line    int    `json:"line"`
	Message string `json:"message"`
}

// ValidationError is invalid zone input; Code is the API error code.
type ValidationError struct {
	Code, Message string
	Details       []LineError
}

func (e *ValidationError) Error() string { return e.Code + ": " + e.Message }

// Is lets errors.Is match a ValidationError against a sentinel of the same Code.
func (e *ValidationError) Is(target error) bool {
	t, ok := target.(*ValidationError)
	return ok && t != e && t.Code == e.Code
}

func invalid(code, message string) error { return &ValidationError{Code: code, Message: message} }

// ConflictError is a request that conflicts with the current state (API 409). It matches
// store.ErrConflict and any sentinel of the same Code with errors.Is.
type ConflictError struct {
	Code, Message string
	// Cause is the structured error behind the refusal (a *dnssec.TrustError for dnssec_trust);
	// errors.As reaches it so the API can answer with its detail.
	Cause error
}

func (e *ConflictError) Error() string { return e.Code + ": " + e.Message }

// Unwrap returns the structured cause, if any.
func (e *ConflictError) Unwrap() error { return e.Cause }

// Is matches ErrConflict and sentinels with the same Code.
func (e *ConflictError) Is(target error) bool {
	if target == ErrConflict {
		return true
	}
	t, ok := target.(*ConflictError)
	return ok && t != e && t.Code == e.Code
}

func conflict(code, message string) error { return &ConflictError{Code: code, Message: message} }

// Sentinels for the split-horizon rules. The errors the service returns carry the same Code and
// a detailed message, so errors.Is(err, ErrX) matches and errors.As yields the detail.
var (
	// 400-class (ValidationError).
	ErrViewNesting       = &ValidationError{Code: "view_nesting", Message: "a view cannot be nested under another view"}
	ErrViewNameMismatch  = &ValidationError{Code: "view_name_mismatch", Message: "a view must have the name of its default zone"}
	ErrViewEngineGroup   = &ValidationError{Code: "view_engine_group", Message: "a view must share the engine group of its default zone"}
	ErrViewCatalog       = &ValidationError{Code: "view_catalog", Message: "a view cannot belong to a catalog"}
	ErrViewNeedsCIDR     = &ValidationError{Code: "view_needs_cidr", Message: "a named view needs at least one client CIDR"}
	ErrTooManyCIDRs      = &ValidationError{Code: "too_many_cidrs", Message: "a view has too many client CIDRs"}
	ErrInvalidViewName   = &ValidationError{Code: "invalid_view_name", Message: "invalid view name"}
	ErrMappedCIDR        = &ValidationError{Code: "mapped_v6_cidr", Message: "IPv4-mapped IPv6 prefixes are not allowed; use IPv4 notation"}
	ErrSplitSettings     = &ValidationError{Code: "split_settings", Message: "a split zone family needs explicit transfer settings"}
	ErrUpdateKeyBound    = &ValidationError{Code: "update_key_bound", Message: "a transfer-bound key cannot be an UPDATE key of another view"}
	ErrNATAckRequired    = &ValidationError{Code: "nat_ack_required", Message: "a source address needs the NAT acknowledgement"}
	ErrUpstreamKeyNeeded = &ValidationError{Code: "split_upstream_key_required", Message: "a split secondary view needs a TSIG key per upstream"}
	ErrNotAView          = &ValidationError{Code: "not_a_view", Message: "the zone is not a named view"}
	ErrNotAFamily        = &ValidationError{Code: "not_a_family", Message: "the zone is a named view, not a default zone"}
	ErrNothingToClone    = &ValidationError{Code: "nothing_to_clone", Message: "only a primary default zone can be cloned"}
	ErrNameserversNeeded = &ValidationError{Code: "nameservers_needed", Message: "a new primary view needs nameservers or clone_default"}

	// 409-class (ConflictError, matches ErrConflict).
	ErrTooManyViews         = &ConflictError{Code: "too_many_views", Message: "a zone family has at most 31 named views"}
	ErrViewNameTaken        = &ConflictError{Code: "view_name_taken", Message: "a view with this name already exists"}
	ErrDuplicatePrefix      = &ConflictError{Code: "duplicate_prefix", Message: "the prefix is already assigned to another view"}
	ErrFamilyHasViews       = &ConflictError{Code: "family_has_views", Message: "the zone has named views; delete them or request a cascade"}
	ErrKeyBoundElsewhere    = &ConflictError{Code: "tsig_key_bound", Message: "the TSIG key is bound to another view of this family"}
	ErrNotifyAmbiguous      = &ConflictError{Code: "notify_ambiguous", Message: "two views of a family notify the same address with the same key"}
	ErrUpstreamAmbiguous    = &ConflictError{Code: "upstream_ambiguous", Message: "two views of a family use the same upstream, key and source address"}
	ErrViewNotReady         = &ConflictError{Code: "view_not_ready", Message: "the view is not ready to be activated"}
	ErrViewState            = &ConflictError{Code: "view_state", Message: "the view is in the wrong state for this operation"}
	ErrDNSSECTrust          = &ConflictError{Code: "dnssec_trust", Message: "activating the view would break DNSSEC validation for some clients"}
	ErrSplitDNSIncompatible = &ConflictError{Code: "split_dns_incompatible", Message: "an engine or management instance does not support split DNS"}
)

// ErrSplitFamily is returned by the legacy name-based getter for a family with named views: a
// name no longer identifies one zone. Use GetFamilyByName and pick a concrete view.
var ErrSplitFamily = errors.New("zone family has named views; the name does not identify one zone")

// Blocker is one reason split DNS cannot be activated: an engine or management instance that
// lacks the capability, including ones whose capability is unknown.
type Blocker struct {
	Kind    string   `json:"kind"` // "engine", "instance" or "gate"
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Missing []string `json:"missing,omitempty"` // capabilities the blocker lacks
	Reason  string   `json:"reason"`
}

// IncompatibleError is the ErrSplitDNSIncompatible a refused activation returns, listing the
// blockers (API 409 split_dns_incompatible).
type IncompatibleError struct{ Blockers []Blocker }

func (e *IncompatibleError) Error() string {
	return fmt.Sprintf("split_dns_incompatible: %d blocker(s)", len(e.Blockers))
}

// Is matches ErrSplitDNSIncompatible and store.ErrConflict.
func (e *IncompatibleError) Is(target error) bool {
	return target == ErrConflict || target == ErrSplitDNSIncompatible
}

// mapViewError turns the constraint violations of the split-horizon schema (01400, 01402) into the
// typed errors above. Other errors pass through unchanged.
func mapViewError(err error) error {
	var pe *pgconn.PgError
	if err == nil || !errors.As(err, &pe) {
		return err
	}
	switch pe.ConstraintName {
	case "zone_views_no_nesting":
		return withMessage(ErrViewNesting, pe.Message)
	case "zone_views_same_name":
		return withMessage(ErrViewNameMismatch, pe.Message)
	case "zone_views_same_engine_group":
		return withMessage(ErrViewEngineGroup, pe.Message)
	case "zone_views_no_catalog":
		return withMessage(ErrViewCatalog, pe.Message)
	case "zone_views_need_cidr":
		return withMessage(ErrViewNeedsCIDR, pe.Message)
	case "zone_views_max_cidrs":
		return withMessage(ErrTooManyCIDRs, pe.Message)
	case "zone_views_max_views":
		return withMessage(ErrTooManyViews, pe.Message)
	case "zones_view_label":
		return withMessage(ErrInvalidViewName, "view names are 1-63 lowercase letters, digits or hyphens and not \"default\"")
	case "zones_view_unique":
		return withMessage(ErrViewNameTaken, pe.Message)
	case "zone_view_cidrs_pkey":
		return withMessage(ErrDuplicatePrefix, "a prefix is already assigned to another view of this zone")
	case "zone_view_transfer_key_unique":
		return withMessage(ErrKeyBoundElsewhere, pe.Message)
	case "zone_view_notify_unique":
		return withMessage(ErrNotifyAmbiguous, "another view of this zone already notifies this address with the same key")
	case "zone_view_upstream_unique":
		return withMessage(ErrUpstreamAmbiguous, "another view of this zone already uses this upstream with the same key and source address")
	case "zone_view_binding_family":
		return withMessage(ErrNotAView, pe.Message)
	case "zones_view_of_fkey":
		return withMessage(ErrFamilyHasViews, "the zone still has named views")
	}
	return err
}

func withMessage(sentinel error, msg string) error {
	switch s := sentinel.(type) {
	case *ValidationError:
		c := *s
		c.Message = msg
		return &c
	case *ConflictError:
		c := *s
		c.Message = msg
		return &c
	}
	return sentinel
}
