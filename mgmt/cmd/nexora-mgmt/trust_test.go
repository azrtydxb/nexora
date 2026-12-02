package main

import (
	"errors"
	"testing"

	"github.com/piwi3910/nexora/mgmt/internal/dnssec"
	"github.com/piwi3910/nexora/mgmt/internal/zone"
)

func TestTrustConflictKeepsCells(t *testing.T) {
	cause := &dnssec.TrustError{Kind: dnssec.ErrTrustCells, Cells: []dnssec.TrustCell{{ChildView: "lan"}}}
	err := trustConflict(cause)
	if !errors.Is(err, zone.ErrDNSSECTrust) {
		t.Fatalf("%v must match zone.ErrDNSSECTrust", err)
	}
	var te *dnssec.TrustError
	if !errors.As(err, &te) || te != cause || len(te.Cells) != 1 {
		t.Fatalf("errors.As lost the trust error: %v", err)
	}
	other := errors.New("db down")
	if got := trustConflict(other); got != other {
		t.Fatalf("other errors must pass through, got %v", got)
	}
	if trustConflict(nil) != nil {
		t.Fatal("nil must stay nil")
	}
}
