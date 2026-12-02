package api_test

import "testing"

// A zone endpoint's source binding (spec S-13) round-trips through the API, and a source
// address without the NAT acknowledgement is a 400 with its own code.
func TestZoneEndpointSourceBinding(t *testing.T) {
	s := zmdNewServer(t)
	z := s.admin.createZone(t, `{"name":"bind.test.","kind":"secondary","primaries":[{"address":"192.0.2.9:53","local_address":"192.0.2.200","local_address_nat_ack":true},{"address":"192.0.2.10:53"}]}`)
	check := func(z map[string]any) {
		t.Helper()
		eps, _ := z["primaries"].([]any)
		if len(eps) != 2 {
			t.Fatalf("primaries: %v", z["primaries"])
		}
		bound, plain := eps[0].(map[string]any), eps[1].(map[string]any)
		if bound["local_address"] != "192.0.2.200" || bound["local_address_nat_ack"] != true {
			t.Fatalf("bound endpoint: %v", bound)
		}
		if _, ok := plain["local_address"]; ok {
			t.Fatalf("plain endpoint grew a source: %v", plain)
		}
	}
	check(z)
	id := z["id"].(string)
	var got map[string]any
	if code := s.admin.raw(t, "GET", "/zones/"+id, "", &got); code != 200 {
		t.Fatalf("get: %d", code)
	}
	check(got)

	var e struct{ Code string }
	if code := s.admin.raw(t, "POST", "/zones", `{"name":"noack.test.","kind":"secondary","primaries":[{"address":"192.0.2.9:53","local_address":"192.0.2.200"}]}`, &e); code != 400 || e.Code != "nat_ack_required" {
		t.Fatalf("create without ack: %d %q", code, e.Code)
	}
	if code := s.admin.raw(t, "PATCH", "/zones/"+id, `{"revision":1,"primaries":[{"address":"192.0.2.9:53","local_address":"192.0.2.200"}]}`, &e); code != 400 || e.Code != "nat_ack_required" {
		t.Fatalf("update without ack: %d %q", code, e.Code)
	}
	if code := s.admin.raw(t, "POST", "/zones", `{"name":"badip.test.","kind":"secondary","primaries":[{"address":"192.0.2.9:53","local_address":"not-an-ip","local_address_nat_ack":true}]}`, &e); code != 400 || e.Code != "invalid_endpoint" {
		t.Fatalf("bad source: %d %q", code, e.Code)
	}
}
