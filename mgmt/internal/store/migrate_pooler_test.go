package store_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/url"
	"testing"
	"time"

	"github.com/piwi3910/nexora/e2e/harness"
	"github.com/piwi3910/nexora/mgmt/internal/store"
)

// Catches: kw 2026-12-02, where management reaches Postgres through PgBouncer and every migration
// connection failed with "FATAL: unsupported startup parameter: lock_timeout" (SQLSTATE 08P01),
// because lock_timeout travelled as a startup parameter. The proxy below plays PgBouncer's part:
// it refuses any startup packet that carries lock_timeout and passes everything else through.
func TestMigrateWorksBehindAPoolerThatRejectsStartupParameters(t *testing.T) {
	pg := harness.New(t).StartPostgres()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	u, err := url.Parse(pg.URL)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	rejected := make(chan struct{}, 64)
	upstream := u.Host
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go poolerConn(c, upstream, rejected)
		}
	}()
	q := u.Query()
	q.Set("sslmode", "disable")
	u.RawQuery = q.Encode()
	u.Host = ln.Addr().String()

	st, err := store.Open(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate behind the pooler: %v", err)
	}
	select {
	case <-rejected:
		t.Fatal("a connection sent lock_timeout as a startup parameter")
	default:
	}
}

// poolerConn proxies one client connection, refusing a startup packet that names lock_timeout the
// way PgBouncer does (ErrorResponse, SQLSTATE 08P01). SSL requests are declined.
func poolerConn(c net.Conn, upstream string, rejected chan<- struct{}) {
	defer c.Close()
	for {
		var hdr [8]byte
		if _, err := io.ReadFull(c, hdr[:]); err != nil {
			return
		}
		n := binary.BigEndian.Uint32(hdr[:4])
		body := make([]byte, n-8)
		if _, err := io.ReadFull(c, body); err != nil {
			return
		}
		if binary.BigEndian.Uint32(hdr[4:]) == 80877103 { // SSLRequest
			if _, err := c.Write([]byte{'N'}); err != nil {
				return
			}
			continue
		}
		if bytes.Contains(body, []byte("lock_timeout\x00")) {
			rejected <- struct{}{}
			msg := "SFATAL\x00C08P01\x00Munsupported startup parameter: lock_timeout\x00\x00"
			var out []byte
			out = append(out, 'E')
			out = binary.BigEndian.AppendUint32(out, uint32(4+len(msg)))
			_, _ = c.Write(append(out, msg...))
			return
		}
		up, err := net.Dial("tcp", upstream)
		if err != nil {
			return
		}
		defer up.Close()
		if _, err := up.Write(append(hdr[:], body...)); err != nil {
			return
		}
		go func() { _, _ = io.Copy(up, c) }()
		_, _ = io.Copy(c, up)
		return
	}
}
