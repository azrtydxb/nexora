package control_test

import (
	"testing"

	controlv1 "github.com/piwi3910/nexora/gen/go/nexora/control/v1"
)

func TestHelloPersistsCapabilities(t *testing.T) {
	f := setup(t, 1)
	caps := func(id string) string {
		var s string
		if err := f.st.Pool.QueryRow(f.ctx, "select array_to_string(capabilities, ',') from engines where id=$1", id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	hello := func(id string, caps ...string) *controlv1.EngineMessage {
		return &controlv1.EngineMessage{Msg: &controlv1.EngineMessage_Hello{Hello: &controlv1.Hello{EngineId: id, NodeName: "e1", Capabilities: caps}}}
	}
	client, id := f.enroll(t, f.addr[0])
	if got := caps(id); got != "" {
		t.Fatalf("enrolled engine capabilities = %q, want none", got)
	}
	stream, err := client.Connect(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = stream.Send(hello(id, "split_dns.v1"))
	recvSnapshot(t, stream)
	if got := caps(id); got != "split_dns.v1" {
		t.Fatalf("capabilities after Hello = %q", got)
	}
	// A reconnect without capabilities (a downgraded binary) clears them.
	stream2, err := client.Connect(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = stream2.Send(hello(id))
	recvSnapshot(t, stream2)
	if got := caps(id); got != "" {
		t.Fatalf("capabilities after downgrade Hello = %q, want none", got)
	}
}
