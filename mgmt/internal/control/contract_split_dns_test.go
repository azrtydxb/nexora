package control_test

import (
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	controlv1 "github.com/piwi3910/nexora/gen/go/nexora/control/v1"
)

// Split DNS fields use 1400-1499 and survive a round trip; a renumbering or a missing field fails here.
func TestContractSplitDNSFieldsRoundTrip(t *testing.T) {
	hello := &controlv1.Hello{EngineId: "e", Capabilities: []string{"split_dns.v1"}}
	snap := &controlv1.ConfigSnapshot{
		Version:              7,
		RequiredCapabilities: []string{"split_dns.v1"},
		AuthZones: []*controlv1.AuthZone{{
			Name:             "corp.example.",
			ZoneId:           "11111111-1111-1111-1111-111111111111",
			FamilyId:         "22222222-2222-2222-2222-222222222222",
			ViewName:         "internal",
			MatchCidrs:       []string{"10.0.0.0/8", "fd00::/8"},
			ConfigRevision:   42,
			TransferBindKeys: []string{"k1.example."},
			State:            controlv1.AuthViewState_AUTH_VIEW_STATE_UNAVAILABLE,
		}},
	}
	notify := &controlv1.NotifyReceived{Zone: "corp.example.", ZoneId: "z", TsigKey: "k1.example.", ConfigRevision: 9}
	update := &controlv1.UpdateRequest{RequestId: "r", ZoneId: "z", ConfigRevision: 9}
	for _, m := range []proto.Message{hello, snap, notify, update} {
		b, err := proto.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		back := m.ProtoReflect().New().Interface()
		if err := proto.Unmarshal(b, back); err != nil || !proto.Equal(m, back) {
			t.Fatalf("round trip of %T: %v", m, err)
		}
	}

	for _, c := range []struct {
		msg   proto.Message
		field string
		num   protoreflect.FieldNumber
		kind  protoreflect.Kind
		list  bool
	}{
		{hello, "capabilities", 1400, protoreflect.StringKind, true},
		{snap, "required_capabilities", 1400, protoreflect.StringKind, true},
		{&controlv1.AuthZone{}, "zone_id", 1400, protoreflect.StringKind, false},
		{&controlv1.AuthZone{}, "family_id", 1401, protoreflect.StringKind, false},
		{&controlv1.AuthZone{}, "view_name", 1402, protoreflect.StringKind, false},
		{&controlv1.AuthZone{}, "match_cidrs", 1403, protoreflect.StringKind, true},
		{&controlv1.AuthZone{}, "config_revision", 1404, protoreflect.Uint64Kind, false},
		{&controlv1.AuthZone{}, "transfer_bind_keys", 1405, protoreflect.StringKind, true},
		{&controlv1.AuthZone{}, "state", 1406, protoreflect.EnumKind, false},
		{notify, "zone_id", 1400, protoreflect.StringKind, false},
		{notify, "tsig_key", 1401, protoreflect.StringKind, false},
		{notify, "config_revision", 1402, protoreflect.Uint64Kind, false},
		{update, "zone_id", 1400, protoreflect.StringKind, false},
		{update, "config_revision", 1401, protoreflect.Uint64Kind, false},
	} {
		name := c.msg.ProtoReflect().Descriptor().Name()
		f := c.msg.ProtoReflect().Descriptor().Fields().ByName(protoreflect.Name(c.field))
		if f == nil || f.Number() != c.num {
			t.Fatalf("%s.%s must be field %d", name, c.field, c.num)
		}
		if f.Kind() != c.kind || f.IsList() != c.list {
			t.Fatalf("%s.%s must be kind %v (repeated=%v)", name, c.field, c.kind, c.list)
		}
	}
}

// The view state enum numbers are wire contract; UNSPECIFIED must stay 0 and mean active.
func TestContractSplitDNSAuthViewStateValues(t *testing.T) {
	for name, want := range map[string]int32{
		"AUTH_VIEW_STATE_UNSPECIFIED": 0, "AUTH_VIEW_STATE_ACTIVE": 1, "AUTH_VIEW_STATE_UNAVAILABLE": 2,
	} {
		if got, ok := controlv1.AuthViewState_value[name]; !ok || got != want {
			t.Fatalf("AuthViewState %s must be %d (got %d, present=%v)", name, want, got, ok)
		}
	}
}
