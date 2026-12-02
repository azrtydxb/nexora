package kwrollout

import (
	"context"
	"errors"
	"net/netip"
	"testing"
)

// The rollout's DNS monitor trusts remoteDNSWith. Success must require complete, error-free
// per-query evidence for the whole probe set: non-empty (or merely parseable) helper output is
// not success.
func TestRemoteDNSSuccessRequiresCompleteEvidence(t *testing.T) {
	probes := []DNSProbe{{Address: "192.168.10.136:53", Name: "www.nexora-demo.kw.", Expected: netip.MustParseAddr("192.0.2.80")}}
	ok := `{"Attempts":2,"Samples":[{"Address":"192.168.10.136:53","Transport":"udp"},{"Address":"192.168.10.136:53","Transport":"tcp"}]}`
	for name, tc := range map[string]struct {
		out     string
		execErr error
		pass    bool
	}{
		"complete evidence":             {ok, nil, true},
		"empty output":                  {``, nil, false},
		"empty object":                  {`{}`, nil, false},
		"zero attempts":                 {`{"Attempts":0}`, nil, false},
		"attempts without samples":      {`{"Attempts":2}`, nil, false},
		"one transport only":            {`{"Attempts":1,"Samples":[{"Address":"192.168.10.136:53","Transport":"udp"}]}`, nil, false},
		"sample error without summary":  {`{"Attempts":2,"Samples":[{"Address":"192.168.10.136:53","Transport":"udp","Error":"no answer"},{"Address":"192.168.10.136:53","Transport":"tcp"}]}`, nil, false},
		"summary error":                 {`{"Attempts":2,"Error":"DNS no A record","Samples":[{"Address":"192.168.10.136:53","Transport":"udp"},{"Address":"192.168.10.136:53","Transport":"tcp"}]}`, nil, false},
		"helper exit with clean output": {ok, errors.New("exit status 1"), false},
		"evidence for another address":  {`{"Attempts":2,"Samples":[{"Address":"192.168.10.139:53","Transport":"udp"},{"Address":"192.168.10.139:53","Transport":"tcp"}]}`, nil, false},
		"transports out of order":       {`{"Attempts":2,"Samples":[{"Address":"192.168.10.136:53","Transport":"tcp"},{"Address":"192.168.10.136:53","Transport":"udp"}]}`, nil, false},
		"not json":                      {`ok`, nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			execute := func(context.Context, []byte, ...string) ([]byte, error) { return []byte(tc.out), tc.execErr }
			err := remoteDNSWith(context.Background(), execute, "/tmp/nexora-kw-probe-test", probes, nil)
			if (err == nil) != tc.pass {
				t.Fatalf("err = %v, want pass=%t", err, tc.pass)
			}
		})
	}
}
