package xfrin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/miekg/dns"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/piwi3910/nexora/mgmt/internal/store"
	"github.com/piwi3910/nexora/mgmt/internal/zone"
)

const (
	dueBatch             = 20
	maxParallelRefreshes = 8
	reconnectDelay       = time.Second
)

// NotifyIgnored counts forwarded NOTIFY messages that named no secondary zone or did not come
// from one of its primaries.
var NotifyIgnored = prometheus.NewCounter(prometheus.CounterOpts{
	Name: "nexora_mgmt_notify_ignored_total",
	Help: "NOTIFY messages forwarded by engines that were ignored (unknown zone or source not a primary).",
})

// Scheduler runs due secondary-zone refreshes. Each refresh holds the session advisory lock
// zone_refresh:<id>, so one management plane instance at a time refreshes a zone.
type Scheduler struct {
	Store     *store.Store
	Refresher *Refresher
	Tick      time.Duration
	// AfterRefresh, when set, runs after each successful refresh of a zone (catalog consumers).
	AfterRefresh func(ctx context.Context, zoneID uuid.UUID)

	once     sync.Once
	slots    chan struct{}
	mu       sync.Mutex
	inflight map[uuid.UUID]bool
	wg       sync.WaitGroup
}

func (s *Scheduler) init() {
	s.once.Do(func() {
		s.slots = make(chan struct{}, maxParallelRefreshes)
		s.inflight = map[uuid.UUID]bool{}
	})
}

// Run refreshes due zones every Tick and on each zone.RefreshChannel notification until ctx ends.
func (s *Scheduler) Run(ctx context.Context) error {
	s.init()
	defer s.wg.Wait()
	for {
		err := s.listen(ctx)
		if ctx.Err() != nil {
			return nil
		}
		slog.Warn("zone refresh listener disconnected", "err", err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(reconnectDelay):
		}
	}
}

func (s *Scheduler) listen(ctx context.Context) error {
	// A dedicated connection outside the pool: LISTEN holds it for the scheduler's lifetime.
	conn, err := pgx.ConnectConfig(ctx, s.Store.Pool.Config().ConnConfig)
	if err != nil {
		return store.MapError(err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	// Static SQL identifier matching zone.RefreshChannel; LISTEN has no value parameters.
	if _, err := conn.Exec(ctx, "LISTEN nexora_zone_refresh"); err != nil {
		return store.MapError(err)
	}
	for {
		if err := s.runDue(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("list due secondary zones", "err", err)
		}
		wctx, cancel := context.WithTimeout(ctx, s.Tick)
		_, err := conn.WaitForNotification(wctx)
		cancel()
		switch {
		case ctx.Err() != nil:
			return nil
		case err == nil, errors.Is(wctx.Err(), context.DeadlineExceeded):
		default:
			return store.MapError(err)
		}
	}
}

func (s *Scheduler) runDue(ctx context.Context) error {
	rows, err := s.Store.Pool.Query(ctx, `SELECT id FROM zones WHERE kind = 'secondary' AND (next_refresh_at IS NULL OR next_refresh_at <= now())
		ORDER BY next_refresh_at NULLS FIRST LIMIT $1`, dueBatch)
	if err != nil {
		return store.MapError(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return store.MapError(err)
	}
	for _, id := range ids {
		s.mu.Lock()
		busy := s.inflight[id]
		s.mu.Unlock()
		if busy {
			continue
		}
		select {
		case s.slots <- struct{}{}:
		default:
			return nil // every slot busy: the rest waits for the next tick
		}
		s.mu.Lock()
		s.inflight[id] = true
		s.mu.Unlock()
		s.wg.Add(1)
		go func() {
			defer func() {
				s.mu.Lock()
				delete(s.inflight, id)
				s.mu.Unlock()
				<-s.slots
				s.wg.Done()
			}()
			if err := s.refreshLocked(ctx, id); err != nil && ctx.Err() == nil {
				slog.Warn("secondary zone refresh", "zone", id, "err", err)
			}
		}()
	}
	return nil
}

// refreshLocked refreshes zone id under its advisory lock when it is still due.
func (s *Scheduler) refreshLocked(ctx context.Context, id uuid.UUID) error {
	conn, err := s.Store.Pool.Acquire(ctx)
	if err != nil {
		return store.MapError(err)
	}
	defer conn.Release()
	key := "zone_refresh:" + id.String()
	var locked bool
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock(hashtext($1))", key).Scan(&locked); err != nil {
		return store.MapError(err)
	}
	if !locked {
		return nil
	}
	// If the connection broke, the session (and with it the lock) is already gone.
	defer func() { _, _ = conn.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock(hashtext($1))", key) }()
	var due bool
	var trigger string
	err = conn.QueryRow(ctx, `SELECT next_refresh_at IS NULL OR next_refresh_at <= now(), refresh_trigger FROM zones
		WHERE id = $1 AND kind = 'secondary'`, id).Scan(&due, &trigger)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !due) {
		return nil // deleted, or refreshed by another instance meanwhile
	}
	if err != nil {
		return store.MapError(err)
	}
	if trigger == "" {
		trigger = "timer"
	}
	if err := s.Refresher.Refresh(ctx, id, trigger); err != nil {
		return err
	}
	if s.AfterRefresh != nil {
		s.AfterRefresh(ctx, id)
	}
	return nil
}

// Notification is a NOTIFY an engine forwarded. ZoneID, TSIGKey and ConfigRevision are what the
// engine resolved for a split family (proto NotifyReceived 1400-1402); all three are empty for a
// legacy default-only zone, which is then found by name.
type Notification struct {
	Zone           string // wire zone name
	Source         string // "ip:port" of the NOTIFY sender
	ZoneID         string // concrete view the engine matched; empty: by name
	TSIGKey        string // name of the TSIG key that verified the NOTIFY; empty: unsigned
	ConfigRevision uint64 // zones.config_revision the engine held for ZoneID
}

// Notify handles a legacy by-name NOTIFY for zoneName forwarded by an engine from source
// ("ip:port"): when source is one of the secondary zone's primaries, the zone is refreshed now.
func (s *Scheduler) Notify(ctx context.Context, zoneName, source string) error {
	return s.NotifyEvent(ctx, Notification{Zone: zoneName, Source: source})
}

// NotifyEvent routes n in its own transaction; see NotifyEventTx.
func (s *Scheduler) NotifyEvent(ctx context.Context, n Notification) error {
	return s.Store.InTx(ctx, func(tx pgx.Tx) error { return s.NotifyEventTx(ctx, tx, n) })
}

// NotifyTx is the by-name NOTIFY of a default-only zone using the caller's transaction.
func (s *Scheduler) NotifyTx(ctx context.Context, tx pgx.Tx, zoneName, source string) error {
	return s.NotifyEventTx(ctx, tx, Notification{Zone: zoneName, Source: source})
}

// NotifyEventTx schedules a refresh using the caller's transaction. No transfer IO is performed
// here; the scheduler observes the notification only after commit.
//
// With a ZoneID the row is locked and must be a secondary in an active or staged state whose name
// is the NOTIFY zone and whose config_revision is the one the engine held (older: refused as
// stale); (source IP, TSIGKey) must then be one of that view's own primary endpoints. Only that
// one view is refreshed; siblings are never refreshed as a guess. Without a ZoneID only a family
// without named views is found, by name; a split family cannot be woken by name.
func (s *Scheduler) NotifyEventTx(ctx context.Context, tx pgx.Tx, n Notification) error {
	ignored := func(format string, args ...any) error {
		NotifyIgnored.Inc()
		return fmt.Errorf(format, args...)
	}
	host, _, err := net.SplitHostPort(n.Source)
	if err != nil {
		return ignored("NOTIFY source %q is not ip:port", n.Source)
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return ignored("NOTIFY source %q is not ip:port", n.Source)
	}
	name := dns.CanonicalName(n.Zone)
	var (
		id       uuid.UUID
		raw      []byte
		split    bool
		revision int64
	)
	if n.ZoneID == "" {
		err = tx.QueryRow(ctx, `SELECT z.id, z.primaries, EXISTS (SELECT 1 FROM zones v WHERE v.view_of = z.id), z.config_revision
			FROM zones z WHERE z.name = $1 AND z.kind = 'secondary' AND z.view_of IS NULL FOR UPDATE OF z`, name).Scan(&id, &raw, &split, &revision)
		if errors.Is(err, pgx.ErrNoRows) {
			return ignored("NOTIFY for %q: no such secondary zone", n.Zone)
		}
		if err != nil {
			return store.MapError(err)
		}
		if split {
			return ignored("NOTIFY for %q without a view id: the zone has named views", n.Zone)
		}
	} else {
		if id, err = uuid.Parse(n.ZoneID); err != nil {
			return ignored("NOTIFY zone id %q is not a UUID", n.ZoneID)
		}
		var kind, state, rowName string
		err = tx.QueryRow(ctx, `SELECT z.name, z.kind, z.state, z.primaries, z.config_revision,
				EXISTS (SELECT 1 FROM zones v WHERE v.view_of = COALESCE(z.view_of, z.id))
			FROM zones z WHERE z.id = $1 FOR UPDATE OF z`, id).Scan(&rowName, &kind, &state, &raw, &revision, &split)
		if errors.Is(err, pgx.ErrNoRows) {
			return ignored("NOTIFY for %q: zone %s does not exist", n.Zone, id)
		}
		if err != nil {
			return store.MapError(err)
		}
		switch {
		case kind != "secondary":
			return ignored("NOTIFY for %s: view %s is %s, not a secondary", n.Zone, id, kind)
		case state != zone.ZoneStateActive && state != zone.ZoneStateStaged:
			return ignored("NOTIFY for %s: view %s is in state %q", n.Zone, id, state)
		case dns.CanonicalName(rowName) != name:
			return ignored("NOTIFY for %q names view %s of zone %s", n.Zone, id, rowName)
		case revision < 0 || uint64(revision) != n.ConfigRevision:
			return ignored("NOTIFY for %s view %s: stale configuration revision %d (current %d)", n.Zone, id, n.ConfigRevision, revision)
		case split && n.TSIGKey == "":
			return ignored("NOTIFY for %s view %s: unsigned NOTIFY for a split family", n.Zone, id)
		}
	}
	var primaries []zone.Endpoint
	if err := json.Unmarshal(raw, &primaries); err != nil {
		return fmt.Errorf("zone %s primaries: %w", n.Zone, err)
	}
	for _, p := range primaries {
		ap, err := netip.ParseAddrPort(p.Address)
		if err != nil || ap.Addr().Unmap() != ip.Unmap() {
			continue
		}
		if n.ZoneID == "" {
			// Legacy default-only NOTIFY: the source address alone selects, as before.
			return zone.RequestRefresh(ctx, tx, id, "notify")
		}
		var keyName string
		if p.TSIGKeyID != nil {
			err := tx.QueryRow(ctx, "SELECT name FROM tsig_keys WHERE id = $1", *p.TSIGKeyID).Scan(&keyName)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return store.MapError(err)
			}
		}
		if dns.CanonicalName(keyName) == dns.CanonicalName(n.TSIGKey) && (keyName == "") == (n.TSIGKey == "") {
			return zone.RequestRefresh(ctx, tx, id, "notify")
		}
	}
	return ignored("NOTIFY for %s view %s from %s key %q: not one of the view's primary endpoints", n.Zone, id, n.Source, n.TSIGKey)
}
