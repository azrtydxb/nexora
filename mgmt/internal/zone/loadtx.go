package zone

import (
	"context"
	"fmt"
	"net/netip"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/piwi3910/nexora/mgmt/internal/store"
)

// LoadZoneTx returns zone id read inside tx, locking its row when forUpdate (store.ErrNotFound
// when it does not exist). Callers that rebuild a zone in their own transaction use it.
func LoadZoneTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, forUpdate bool) (*Zone, error) {
	return loadZone(ctx, tx, id, forUpdate)
}

// LockFamilyTx takes the family lock of the family zone id belongs to (the default row, FOR NO KEY
// UPDATE) and returns the default zone ID. Mutations that span views take it first, then their
// own rows ordered by ID.
func LockFamilyTx(ctx context.Context, tx pgx.Tx, id uuid.UUID) (uuid.UUID, error) {
	return lockFamilyRoot(ctx, tx, id)
}

// LoadFamilyTx returns the family zone id (a default or one of its views) belongs to, read inside
// tx; with forUpdate every row is locked.
func LoadFamilyTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, forUpdate bool) (*Family, error) {
	var root uuid.UUID
	if err := tx.QueryRow(ctx, "SELECT COALESCE(view_of, id) FROM zones WHERE id = $1", id).Scan(&root); err != nil {
		return nil, fmt.Errorf("zone %s: %w", id, store.MapError(err))
	}
	return loadFamilyTx(ctx, tx, root, forUpdate)
}

// SelectViewTx returns the view of the family of zone id that serves client addr, read inside tx:
// the active named view with the longest matching prefix, else the default. UPDATE and NOTIFY
// rechecks use it in the transaction that applies the change.
func SelectViewTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, addr netip.Addr) (*Zone, netip.Prefix, error) {
	f, err := LoadFamilyTx(ctx, tx, id, false)
	if err != nil {
		return nil, netip.Prefix{}, err
	}
	return f.Select(addr)
}
