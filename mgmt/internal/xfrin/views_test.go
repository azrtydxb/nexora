package xfrin_test

import (
	"context"
	"encoding/base64"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/miekg/dns"

	"github.com/piwi3910/nexora/mgmt/internal/store"
	"github.com/piwi3910/nexora/mgmt/internal/store/storetest"
	"github.com/piwi3910/nexora/mgmt/internal/tsigkey"
	"github.com/piwi3910/nexora/mgmt/internal/xfrin"
	"github.com/piwi3910/nexora/mgmt/internal/zone"
)

// remoteRecorder records the remote address of every query a handler sees.
type remoteRecorder struct {
	dns.Handler
	mu      sync.Mutex
	remotes []string
}

func (r *remoteRecorder) ServeDNS(w dns.ResponseWriter, req *dns.Msg) {
	r.mu.Lock()
	r.remotes = append(r.remotes, w.RemoteAddr().String())
	r.mu.Unlock()
	r.Handler.ServeDNS(w, req)
}

// hookPrimary runs before once, before the first AXFR/IXFR of the wrapped primary is answered.
type hookPrimary struct {
	*fakePrimary
	once   sync.Once
	before func()
}

func (h *hookPrimary) ServeDNS(w dns.ResponseWriter, req *dns.Msg) {
	if t := req.Question[0].Qtype; t == dns.TypeAXFR || t == dns.TypeIXFR {
		h.once.Do(h.before)
	}
	h.fakePrimary.ServeDNS(w, req)
}

// splitEnv is one secondary family up.test. with two secondary views, each pulling from its own
// primary with its own TSIG key. Both primaries listen on 127.0.0.1, so only the key and the port
// tell the upstreams apart.
type splitEnv struct {
	st         *store.Store
	zones      *zone.Service
	refresher  *xfrin.Refresher
	sched      *xfrin.Scheduler
	def, a, b  *zone.Zone
	pa, pb     *fakePrimary
	addrA      string
	addrB      string
	keyA, keyB uuid.UUID
}

const (
	secretA = "view-a-secret-0123456789abcdef-aa"
	secretB = "view-b-secret-0123456789abcdef-bb"
)

func newSplitEnv(t *testing.T, serialA, serialB uint32, recordsA, recordsB []string) *splitEnv {
	t.Helper()
	ctx := context.Background()
	st := storetest.New(t)
	keys := &tsigkey.Service{Store: st, Box: kekBox(t)}
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	ka, err := keys.Create(ctx, actor, "view-a.", "hmac-sha256", b64(secretA))
	if err != nil {
		t.Fatal(err)
	}
	kb, err := keys.Create(ctx, actor, "view-b.", "hmac-sha256", b64(secretB))
	if err != nil {
		t.Fatal(err)
	}
	e := &splitEnv{st: st, keyA: ka.ID, keyB: kb.ID}
	e.pa = &fakePrimary{serial: serialA, records: recordsA, history: map[uint32][2][]string{}, signed: true}
	e.pb = &fakePrimary{serial: serialB, records: recordsB, history: map[uint32][2][]string{}, signed: true}
	e.addrA = startPrimaryWithKeys(t, e.pa, map[string]string{"view-a.": b64(secretA)})
	e.addrB = startPrimaryWithKeys(t, e.pb, map[string]string{"view-b.": b64(secretB)})
	e.zones = &zone.Service{Store: st, Now: time.Now}
	e.zones.SplitDNSGate = func(context.Context, pgx.Tx, *uuid.UUID) ([]zone.Blocker, error) { return nil, nil }
	e.def, err = e.zones.CreateZone(ctx, actor, zone.CreateZoneInput{Name: "up.test.", Kind: "secondary", Primaries: []zone.Endpoint{{Address: deadAddr(t)}}})
	if err != nil {
		t.Fatal(err)
	}
	e.a = e.view(t, "a", "10.1.0.0/16", zone.Endpoint{Address: e.addrA, TSIGKeyID: &e.keyA})
	e.b = e.view(t, "b", "10.2.0.0/16", zone.Endpoint{Address: e.addrB, TSIGKeyID: &e.keyB})
	e.refresher = &xfrin.Refresher{Store: st, Zones: e.zones, TSIG: keys, Now: time.Now, Dial: 2 * time.Second}
	e.sched = &xfrin.Scheduler{Store: st, Refresher: e.refresher, Tick: time.Hour}
	return e
}

func (e *splitEnv) view(t *testing.T, name, cidr string, eps ...zone.Endpoint) *zone.Zone {
	t.Helper()
	v, err := e.zones.CreateView(context.Background(), actor, e.def.ID, zone.CreateViewInput{Name: name, CIDRs: []string{cidr}, Kind: "secondary", Primaries: eps})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func (e *splitEnv) get(t *testing.T, id uuid.UUID) *zone.Zone {
	t.Helper()
	z, err := e.zones.GetZone(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return z
}

func (e *splitEnv) records(t *testing.T, id uuid.UUID) string {
	t.Helper()
	var rows string
	if err := e.st.Pool.QueryRow(context.Background(), `SELECT coalesce(string_agg(owner || ' ' || rtype::text || ' ' || rdata, E'\n' ORDER BY owner, rtype, rdata), '')
		FROM zone_records WHERE zone_id = $1`, id).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	return rows
}

func (e *splitEnv) requests(t *testing.T, id uuid.UUID) int64 {
	t.Helper()
	var n int64
	if err := e.st.Pool.QueryRow(context.Background(), "SELECT refresh_requests FROM zones WHERE id = $1", id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (e *splitEnv) journal(t *testing.T, id uuid.UUID) string {
	t.Helper()
	var out string
	if err := e.st.Pool.QueryRow(context.Background(), `SELECT coalesce(string_agg(from_serial || '->' || to_serial, ',' ORDER BY seq), '') FROM zone_journal WHERE zone_id = $1`, id).Scan(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func (e *splitEnv) revision(t *testing.T, id uuid.UUID) uint64 {
	t.Helper()
	var n int64
	if err := e.st.Pool.QueryRow(context.Background(), "SELECT config_revision FROM zones WHERE id = $1", id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return uint64(n)
}

func (e *splitEnv) notify(n xfrin.Notification) error {
	return e.sched.NotifyEvent(context.Background(), n)
}

var baseRecords = []string{"up.test. 300 IN NS ns.up.test.", "ns.up.test. 300 IN A 192.0.2.53"}

func with(extra ...string) []string { return append(append([]string{}, baseRecords...), extra...) }

// Two secondary views of one family pull from their own primaries (own key, own address) and keep
// their own serial, image and journal. Equal serials with different content never share deltas.
func TestSecondaryViewsRefreshFromTheirOwnPrimaries(t *testing.T) {
	ctx := context.Background()
	e := newSplitEnv(t, 10, 10, with("a.up.test. 300 IN A 192.0.2.1"), with("a.up.test. 300 IN A 10.9.9.1"))
	if err := e.refresher.Refresh(ctx, e.a.ID, "create"); err != nil {
		t.Fatalf("view a: %v", err)
	}
	e.pb.mu.Lock()
	bQueries := len(e.pb.queries)
	e.pb.mu.Unlock()
	if bQueries != 0 {
		t.Fatalf("refreshing view a queried view b's primary: %d queries", bQueries)
	}
	if got := e.get(t, e.b.ID); got.Loaded {
		t.Fatal("view b loaded by view a's refresh")
	}
	if err := e.refresher.Refresh(ctx, e.b.ID, "create"); err != nil {
		t.Fatalf("view b: %v", err)
	}
	if !strings.Contains(e.records(t, e.a.ID), "192.0.2.1") || strings.Contains(e.records(t, e.a.ID), "10.9.9.1") {
		t.Fatalf("view a image: %s", e.records(t, e.a.ID))
	}
	if !strings.Contains(e.records(t, e.b.ID), "10.9.9.1") || strings.Contains(e.records(t, e.b.ID), "192.0.2.1") {
		t.Fatalf("view b image: %s", e.records(t, e.b.ID))
	}
	if e.records(t, e.def.ID) != "" || e.get(t, e.def.ID).Loaded {
		t.Fatal("the default family member was written by a view refresh")
	}

	// Both upstreams move to serial 11 with different deltas: each view applies only its own.
	e.pa.mu.Lock()
	e.pa.history[10] = [2][]string{{"a.up.test. 300 IN A 192.0.2.1"}, {"only-a.up.test. 300 IN A 192.0.2.2"}}
	e.pa.records = with("only-a.up.test. 300 IN A 192.0.2.2")
	e.pa.serial = 11
	e.pa.mu.Unlock()
	if err := e.refresher.Refresh(ctx, e.a.ID, "timer"); err != nil {
		t.Fatalf("view a ixfr: %v", err)
	}
	if got := e.get(t, e.b.ID); got.Serial != 10 || e.journal(t, e.b.ID) != "" {
		t.Fatalf("view a's IXFR touched view b: serial %d journal %q", got.Serial, e.journal(t, e.b.ID))
	}
	e.pb.mu.Lock()
	e.pb.history[10] = [2][]string{{"a.up.test. 300 IN A 10.9.9.1"}, {"only-b.up.test. 300 IN A 10.9.9.2"}}
	e.pb.records = with("only-b.up.test. 300 IN A 10.9.9.2")
	e.pb.serial = 11
	e.pb.queries = nil
	e.pb.mu.Unlock()
	if err := e.refresher.Refresh(ctx, e.b.ID, "timer"); err != nil {
		t.Fatalf("view b ixfr: %v", err)
	}
	e.pb.mu.Lock()
	last := e.pb.queries[len(e.pb.queries)-1]
	e.pb.mu.Unlock()
	if last != dns.TypeIXFR {
		t.Fatalf("view b did not use IXFR: last query type %d", last)
	}
	ra, rb := e.records(t, e.a.ID), e.records(t, e.b.ID)
	if !strings.Contains(ra, "only-a") || strings.Contains(ra, "only-b") || !strings.Contains(rb, "only-b") || strings.Contains(rb, "only-a") {
		t.Fatalf("deltas crossed views:\na: %s\nb: %s", ra, rb)
	}
	if e.get(t, e.a.ID).Serial != 11 || e.get(t, e.b.ID).Serial != 11 || e.journal(t, e.a.ID) != "10->11" || e.journal(t, e.b.ID) != "10->11" {
		t.Fatalf("serials/journals: a %d %q, b %d %q", e.get(t, e.a.ID).Serial, e.journal(t, e.a.ID), e.get(t, e.b.ID).Serial, e.journal(t, e.b.ID))
	}
}

// A view whose primary list has a dead first entry fails over inside its own list only.
func TestSecondaryViewFailoverStaysInTheView(t *testing.T) {
	ctx := context.Background()
	e := newSplitEnv(t, 5, 5, with("a.up.test. 300 IN A 192.0.2.1"), with("a.up.test. 300 IN A 10.9.9.1"))
	if _, err := e.st.Pool.Exec(ctx, `UPDATE zones SET primaries = jsonb_build_array(jsonb_build_object('address', $2::text, 'tsig_key_id', NULL),
		jsonb_build_object('address', $3::text, 'tsig_key_id', $4::text)) WHERE id = $1`, e.a.ID, deadAddr(t), e.addrA, e.keyA); err != nil {
		t.Fatal(err)
	}
	if err := e.refresher.Refresh(ctx, e.a.ID, "timer"); err != nil {
		t.Fatalf("failover: %v", err)
	}
	e.pb.mu.Lock()
	defer e.pb.mu.Unlock()
	if len(e.pb.queries) != 0 {
		t.Fatalf("failover of view a reached view b's primary: %v", e.pb.queries)
	}
}

// A NOTIFY refreshes exactly the view its (zone id, source, key) names.
func TestNotifyRoutesToOneView(t *testing.T) {
	e := newSplitEnv(t, 1, 1, baseRecords, baseRecords)
	src := "127.0.0.1:40000"
	rev := func(z *zone.Zone) uint64 { return e.revision(t, z.ID) }
	count := func() (int64, int64, int64) {
		return e.requests(t, e.def.ID), e.requests(t, e.a.ID), e.requests(t, e.b.ID)
	}
	d0, a0, b0 := count()

	if err := e.notify(xfrin.Notification{Zone: "UP.test.", Source: src, ZoneID: e.a.ID.String(), TSIGKey: "view-a.", ConfigRevision: rev(e.a)}); err != nil {
		t.Fatalf("notify for view a: %v", err)
	}
	if d, a, b := count(); d != d0 || a != a0+1 || b != b0 {
		t.Fatalf("a NOTIFY for view a changed requests def/a/b %d/%d/%d -> %d/%d/%d", d0, a0, b0, d, a, b)
	}
	d0, a0, b0 = count()

	// Same source IP, key bound to view b's endpoint, and b's id: only b.
	if err := e.notify(xfrin.Notification{Zone: "up.test.", Source: src, ZoneID: e.b.ID.String(), TSIGKey: "view-b.", ConfigRevision: rev(e.b)}); err != nil {
		t.Fatalf("notify for view b: %v", err)
	}
	if d, a, b := count(); d != d0 || a != a0 || b != b0+1 {
		t.Fatalf("a NOTIFY signed with b's key changed requests def/a/b %d/%d/%d -> %d/%d/%d", d0, a0, b0, d, a, b)
	}
	d0, a0, b0 = count()

	refused := map[string]xfrin.Notification{
		"key of the other view":     {Zone: "up.test.", Source: src, ZoneID: e.a.ID.String(), TSIGKey: "view-b.", ConfigRevision: rev(e.a)},
		"unknown key":               {Zone: "up.test.", Source: src, ZoneID: e.a.ID.String(), TSIGKey: "nobody.", ConfigRevision: rev(e.a)},
		"unsigned":                  {Zone: "up.test.", Source: src, ZoneID: e.a.ID.String(), ConfigRevision: rev(e.a)},
		"unknown source":            {Zone: "up.test.", Source: "198.51.100.1:53", ZoneID: e.a.ID.String(), TSIGKey: "view-a.", ConfigRevision: rev(e.a)},
		"stale config revision":     {Zone: "up.test.", Source: src, ZoneID: e.a.ID.String(), TSIGKey: "view-a.", ConfigRevision: rev(e.a) - 1},
		"future config revision":    {Zone: "up.test.", Source: src, ZoneID: e.a.ID.String(), TSIGKey: "view-a.", ConfigRevision: rev(e.a) + 1},
		"other zone name":           {Zone: "other.test.", Source: src, ZoneID: e.a.ID.String(), TSIGKey: "view-a.", ConfigRevision: rev(e.a)},
		"unknown zone id":           {Zone: "up.test.", Source: src, ZoneID: uuid.NewString(), TSIGKey: "view-a.", ConfigRevision: 1},
		"malformed zone id":         {Zone: "up.test.", Source: src, ZoneID: "not-a-uuid", TSIGKey: "view-a."},
		"by name in a split family": {Zone: "up.test.", Source: src},
		"by name with a view key":   {Zone: "up.test.", Source: src, TSIGKey: "view-a."},
		"malformed source":          {Zone: "up.test.", Source: "garbage", ZoneID: e.a.ID.String(), TSIGKey: "view-a.", ConfigRevision: rev(e.a)},
	}
	for name, n := range refused {
		t.Run("refuses "+name, func(t *testing.T) {
			if err := e.notify(n); err == nil {
				t.Fatal("NOTIFY accepted")
			}
			if d, a, b := count(); d != d0 || a != a0 || b != b0 {
				t.Fatalf("a refused NOTIFY changed requests def/a/b %d/%d/%d -> %d/%d/%d", d0, a0, b0, d, a, b)
			}
		})
	}
}

// A configuration change makes the engine's revision stale; a view that is no longer a secondary
// is not woken.
func TestNotifyRefusesRevisionChangeAndNonSecondary(t *testing.T) {
	ctx := context.Background()
	e := newSplitEnv(t, 1, 1, baseRecords, baseRecords)
	src := "127.0.0.1:40000"
	rev := e.revision(t, e.a.ID)
	if _, err := e.st.Pool.Exec(ctx, "UPDATE zones SET config_revision = config_revision + 1 WHERE id = $1", e.a.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.notify(xfrin.Notification{Zone: "up.test.", Source: src, ZoneID: e.a.ID.String(), TSIGKey: "view-a.", ConfigRevision: rev}); err == nil {
		t.Fatal("a NOTIFY at the old configuration revision was accepted")
	}
	if err := e.notify(xfrin.Notification{Zone: "up.test.", Source: src, ZoneID: e.a.ID.String(), TSIGKey: "view-a.", ConfigRevision: rev + 1}); err != nil {
		t.Fatalf("a NOTIFY at the current revision: %v", err)
	}
	if _, err := e.st.Pool.Exec(ctx, "UPDATE zones SET kind = 'primary' WHERE id = $1", e.b.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.notify(xfrin.Notification{Zone: "up.test.", Source: src, ZoneID: e.b.ID.String(), TSIGKey: "view-b.", ConfigRevision: e.revision(t, e.b.ID)}); err == nil {
		t.Fatal("a NOTIFY for a primary view was accepted")
	}
}

// A default-only secondary still takes a by-name NOTIFY (no zone id, no key).
func TestNotifyDefaultOnlyByName(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t)
	zs := &zone.Service{Store: st, Now: time.Now}
	s := &xfrin.Scheduler{Store: st}
	z, err := zs.CreateZone(ctx, actor, zone.CreateZoneInput{Name: "up.test.", Kind: "secondary", Primaries: []zone.Endpoint{{Address: "127.0.0.1:5353"}}})
	if err != nil {
		t.Fatal(err)
	}
	requests := func() int64 {
		var n int64
		if err := st.Pool.QueryRow(ctx, "SELECT refresh_requests FROM zones WHERE id = $1", z.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := requests()
	if err := s.NotifyEvent(ctx, xfrin.Notification{Zone: "UP.test.", Source: "[::ffff:127.0.0.1]:9"}); err != nil {
		t.Fatal(err)
	}
	if after := requests(); after != before+1 {
		t.Fatalf("refresh requests %d -> %d", before, after)
	}
	if err := s.NotifyEvent(ctx, xfrin.Notification{Zone: "up.test.", Source: "198.51.100.1:9"}); err == nil {
		t.Fatal("NOTIFY from a non-primary accepted")
	}
}

// A refresh binds its sockets to the endpoint's local_address: an address the host does not own
// fails the refresh, and where the host owns 127.0.0.2 the primary sees exactly that source.
func TestRefreshUsesEndpointLocalAddress(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t)
	zs := &zone.Service{Store: st, Now: time.Now}
	r := &xfrin.Refresher{Store: st, Zones: zs, Now: time.Now, Dial: 500 * time.Millisecond}
	p := &remoteRecorder{Handler: &fakePrimary{serial: 3, records: baseRecords, history: map[uint32][2][]string{}}}
	addr := startPrimaryWithKeys(t, p, nil)

	create := func(local string) *zone.Zone {
		z, err := zs.CreateZone(ctx, actor, zone.CreateZoneInput{Name: "up.test.", Kind: "secondary",
			Primaries: []zone.Endpoint{{Address: addr, LocalAddress: local, LocalAddressNATAck: true}}})
		if err != nil {
			t.Fatal(err)
		}
		return z
	}
	t.Run("unowned source address fails", func(t *testing.T) {
		z := create("192.0.2.77")
		if err := r.Refresh(ctx, z.ID, "timer"); err == nil {
			t.Fatal("refresh succeeded although its source address is not on this host")
		}
		if got, _ := zs.GetZone(ctx, z.ID); got.Loaded {
			t.Fatal("zone loaded through a source address that cannot be bound")
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if len(p.remotes) != 0 {
			t.Fatalf("the primary saw %v", p.remotes)
		}
		if _, err := st.Pool.Exec(ctx, "DELETE FROM zones"); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("source address is what the primary sees", func(t *testing.T) {
		probe, err := net.ListenPacket("udp", "127.0.0.2:0")
		if err != nil {
			t.Skipf("this host cannot bind 127.0.0.2: %v", err)
		}
		_ = probe.Close()
		z := create("127.0.0.2")
		if err := r.Refresh(ctx, z.ID, "timer"); err != nil {
			t.Fatal(err)
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if len(p.remotes) < 2 {
			t.Fatalf("expected an SOA query and a transfer, saw %v", p.remotes)
		}
		for _, remote := range p.remotes {
			if host, _, _ := net.SplitHostPort(remote); host != "127.0.0.2" {
				t.Fatalf("primary saw source %s, want 127.0.0.2 (all: %v)", remote, p.remotes)
			}
		}
	})
}

// A rebind of the view while its transfer is in flight rejects the fetched image.
func TestRefreshRejectsImageAfterRebind(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t)
	zs := &zone.Service{Store: st, Now: time.Now}
	hp := &hookPrimary{fakePrimary: &fakePrimary{serial: 4, records: baseRecords, history: map[uint32][2][]string{}}}
	addr := startPrimaryWithKeys(t, hp, nil)
	z, err := zs.CreateZone(ctx, actor, zone.CreateZoneInput{Name: "up.test.", Kind: "secondary", Primaries: []zone.Endpoint{{Address: addr}}})
	if err != nil {
		t.Fatal(err)
	}
	hp.before = func() {
		// The operator re-points the zone while the transfer is on the wire.
		if _, err := st.Pool.Exec(ctx, `UPDATE zones SET primaries = jsonb_build_array(jsonb_build_object('address', '127.0.0.1:1')) WHERE id = $1`, z.ID); err != nil {
			t.Error(err)
		}
	}
	r := &xfrin.Refresher{Store: st, Zones: zs, Now: time.Now, Dial: time.Second}
	err = r.Refresh(ctx, z.ID, "timer")
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("refresh across a rebind: %v, want a conflict", err)
	}
	got, _ := zs.GetZone(ctx, z.ID)
	if got.Loaded || got.Serial == 4 {
		t.Fatalf("an image fetched from the old binding was written: loaded=%v serial=%d", got.Loaded, got.Serial)
	}
	var rows int
	_ = st.Pool.QueryRow(ctx, "SELECT count(*) FROM zone_records WHERE zone_id = $1", z.ID).Scan(&rows)
	if rows != 0 {
		t.Fatalf("%d records written", rows)
	}
}
