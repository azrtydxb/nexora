package xfrin

import (
	"net"
	"testing"
	"time"

	"github.com/piwi3910/nexora/mgmt/internal/zone"
)

// The outgoing source address of a view's primary endpoint binds the dialer of every protocol
// the refresh uses: UDP for the SOA query, TCP for AXFR/IXFR and for the truncated-SOA retry.
func TestDialerBindsEndpointLocalAddress(t *testing.T) {
	r := &Refresher{Dial: 3 * time.Second}
	ep := zone.Endpoint{Address: "192.0.2.1:53", LocalAddress: "198.51.100.7", LocalAddressNATAck: true}

	tcp, err := r.dialer("tcp", ep)
	if err != nil {
		t.Fatal(err)
	}
	if a, ok := tcp.LocalAddr.(*net.TCPAddr); !ok || !a.IP.Equal(net.ParseIP("198.51.100.7")) || a.Port != 0 {
		t.Fatalf("tcp dialer local address = %v", tcp.LocalAddr)
	}
	udp, err := r.dialer("udp", ep)
	if err != nil {
		t.Fatal(err)
	}
	if a, ok := udp.LocalAddr.(*net.UDPAddr); !ok || !a.IP.Equal(net.ParseIP("198.51.100.7")) {
		t.Fatalf("udp dialer local address = %v", udp.LocalAddr)
	}
	if tcp.Timeout != 3*time.Second {
		t.Fatalf("dial timeout lost: %v", tcp.Timeout)
	}

	plain, err := r.dialer("tcp", zone.Endpoint{Address: "192.0.2.1:53"})
	if err != nil || plain.LocalAddr != nil {
		t.Fatalf("an endpoint without local_address must not bind: %v %v", plain.LocalAddr, err)
	}
	if _, err := r.dialer("tcp", zone.Endpoint{Address: "192.0.2.1:53", LocalAddress: "not-an-ip"}); err == nil {
		t.Fatal("an unparsable local address was accepted")
	}
}
