package harness

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// Split-horizon DNS helpers (issue #107). A "family" is the default zone plus its named views; a
// view is addressed by its concrete zone ID. The tests tell clients apart by binding their
// sockets to different 127.0.0.0/8 source addresses: the whole block is local on Linux, and the
// engine sees the bound address as the transport peer it selects the view by.

// ViewInfo is one concrete view of a zone family (api ZoneView).
type ViewInfo struct {
	ID             string   `json:"id"`
	FamilyID       string   `json:"family_id"`
	Name           string   `json:"name"`
	IsDefault      bool     `json:"is_default"`
	Kind           string   `json:"kind"`
	State          string   `json:"state"`
	MatchCIDRs     []string `json:"match_cidrs"`
	Revision       int64    `json:"revision"`
	ConfigRevision int64    `json:"config_revision"`
	Serial         int64    `json:"serial"`
	Loaded         bool     `json:"loaded"`
}

// ViewPreview is the read-only source-selection preview of a family.
type ViewPreview struct {
	Address     string   `json:"address"`
	MatchedCIDR *string  `json:"matched_cidr"`
	View        ViewInfo `json:"view"`
	QueryACL    struct {
		Allowed bool   `json:"allowed"`
		Source  string `json:"source"`
	} `json:"query_acl"`
}

// SplitBlocker is one reason a capability gate refused activation.
type SplitBlocker struct {
	ID      string   `json:"id"`
	Kind    string   `json:"kind"`
	Name    string   `json:"name"`
	Missing []string `json:"missing"`
}

// ViewConflict is the 409 body of a refused view activation.
type ViewConflict struct {
	Code     string         `json:"code"`
	Message  string         `json:"message"`
	Blockers []SplitBlocker `json:"blockers"`
}

// FamilyDS is the DS summary of a whole family.
type FamilyDS struct {
	FamilyID string   `json:"family_id"`
	Desired  []string `json:"desired"`
	Count    int      `json:"count"`
	Views    []struct {
		ViewID   string `json:"view_id"`
		ViewName string `json:"view_name"`
		Signed   bool   `json:"signed"`
		Active   []any  `json:"active"`
		Pending  []any  `json:"pending"`
	} `json:"views"`
}

// DoRaw sends body as JSON to /api/v1<path> and returns the status and raw body of any response.
func (a *API) DoRaw(method, path string, body any) (int, []byte) {
	a.T.Helper()
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			a.T.Fatal(err)
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, a.Base+"/api/v1"+path, rd)
	if err != nil {
		a.T.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if a.Bearer != "" {
		req.Header.Set("Authorization", "Bearer "+a.Bearer)
	}
	resp, err := a.HC.Do(req)
	if err != nil {
		a.T.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

// ZoneRevision returns the current revision of concrete zone (or view) id.
func (a *API) ZoneRevision(id string) int64 {
	a.T.Helper()
	var z struct {
		Revision int64 `json:"revision"`
	}
	a.Must(http.MethodGet, "/zones/"+id, nil, &z, http.StatusOK)
	return z.Revision
}

// PatchZone applies fields (without revision) to concrete zone or view id at its current revision.
// A background refresh of a secondary view can move the revision between the read and the write,
// so a 409 is retried with a fresh revision.
func (a *API) PatchZone(id string, fields map[string]any) {
	a.T.Helper()
	var status int
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		body := map[string]any{"revision": a.ZoneRevision(id)}
		for k, v := range fields {
			body[k] = v
		}
		if status, err = a.Do(http.MethodPatch, "/zones/"+id, body, nil); status == http.StatusOK {
			return
		} else if status != http.StatusConflict {
			break
		}
	}
	a.T.Fatalf("PATCH /zones/%s: status %d, want 200 (%v)", id, status, err)
}

// CreateView creates a named view of family familyID; body is the ZoneViewCreate document.
func (a *API) CreateView(familyID string, body map[string]any) ViewInfo {
	a.T.Helper()
	var v ViewInfo
	a.Must(http.MethodPost, "/zones/"+familyID+"/views", body, &v, http.StatusCreated)
	return v
}

// Views lists the family: the default first, then the named views.
func (a *API) Views(familyID string) []ViewInfo {
	a.T.Helper()
	var l struct {
		Items []ViewInfo `json:"items"`
	}
	a.Must(http.MethodGet, "/zones/"+familyID+"/views", nil, &l, http.StatusOK)
	return l.Items
}

// View returns one view of the family.
func (a *API) View(familyID, viewID string) ViewInfo {
	a.T.Helper()
	var v ViewInfo
	a.Must(http.MethodGet, "/zones/"+familyID+"/views/"+viewID, nil, &v, http.StatusOK)
	return v
}

// ActivateView activates a staged view at its current revision and requires 200.
func (a *API) ActivateView(familyID, viewID string) ViewInfo {
	a.T.Helper()
	var v ViewInfo
	a.Must(http.MethodPost, "/zones/"+familyID+"/views/"+viewID+"/activate", map[string]any{"revision": a.ZoneRevision(viewID)}, &v, http.StatusOK)
	return v
}

// TryActivateView activates a staged view and returns the status with the decoded conflict body
// (zero unless the response carries one).
func (a *API) TryActivateView(familyID, viewID string) (int, ViewConflict) {
	a.T.Helper()
	status, raw := a.DoRaw(http.MethodPost, "/zones/"+familyID+"/views/"+viewID+"/activate", map[string]any{"revision": a.ZoneRevision(viewID)})
	var c ViewConflict
	_ = json.Unmarshal(raw, &c)
	return status, c
}

// SetViewCIDRs replaces a view's match prefixes at revision rev and returns the status.
func (a *API) SetViewCIDRs(familyID, viewID string, rev int64, cidrs []string) int {
	a.T.Helper()
	status, _ := a.DoRaw(http.MethodPatch, "/zones/"+familyID+"/views/"+viewID, map[string]any{"revision": rev, "cidrs": cidrs})
	return status
}

// DeleteView removes a named view at its current revision.
func (a *API) DeleteView(familyID, viewID string) {
	a.T.Helper()
	a.Must(http.MethodDelete, fmt.Sprintf("/zones/%s/views/%s?revision=%d", familyID, viewID, a.ZoneRevision(viewID)), nil, nil, http.StatusNoContent)
}

// PreviewView evaluates which view of the family serves address.
func (a *API) PreviewView(familyID, address string) ViewPreview {
	a.T.Helper()
	var p ViewPreview
	a.Must(http.MethodPost, "/zones/"+familyID+"/views/preview", map[string]any{"address": address}, &p, http.StatusOK)
	return p
}

// BindTransferKey binds TSIG key keyID to view viewID for transfers of the family.
func (a *API) BindTransferKey(familyID, viewID, keyID string) {
	a.T.Helper()
	a.Must(http.MethodPut, "/zones/"+familyID+"/views/"+viewID+"/transfer-keys/"+keyID, map[string]any{"revision": a.ZoneRevision(viewID)}, nil, http.StatusOK)
}

// FamilyDS returns the DS summary of the family of default zone familyID.
func (a *API) FamilyDS(familyID string) FamilyDS {
	a.T.Helper()
	var ds FamilyDS
	a.Must(http.MethodGet, "/zones/"+familyID+"/dnssec/family-ds", nil, &ds, http.StatusOK)
	return ds
}

// StripEngineCapabilities clears the capabilities every engine row advertises, as an engine that
// predates split DNS (or has never reported) would look to management.
func StripEngineCapabilities(t *testing.T, pgURL string) {
	t.Helper()
	PGExec(t, pgURL, `UPDATE engines SET capabilities = '{}'`)
}

// RestoreEngineCapabilities makes every engine row advertise split_dns.v1 again.
func RestoreEngineCapabilities(t *testing.T, pgURL string) {
	t.Helper()
	PGExec(t, pgURL, `UPDATE engines SET capabilities = ARRAY['split_dns.v1']`)
}

// QueryFrom sends one query for name/qtype to server with the client socket bound to the local
// address src (so the engine sees src as the peer). It never calls t.Fatal and is safe from
// goroutines. RD is cleared: the tests ask for authoritative data only.
func QueryFrom(src, server, name string, qtype uint16, o QueryOpts) (*dns.Msg, error) {
	m := new(dns.Msg)
	m.SetQuestion(dns.Fqdn(name), qtype)
	m.RecursionDesired = false
	if o.EDNSSize > 0 || o.DO {
		size := o.EDNSSize
		if size == 0 {
			size = 4096
		}
		m.SetEdns0(size, o.DO)
	}
	timeout := o.Timeout
	if timeout == 0 {
		timeout = 3 * time.Second
	}
	c := &dns.Client{Net: "udp", Timeout: timeout}
	if o.TCP {
		c.Net = "tcp"
		c.Dialer = &net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(src)}, Timeout: timeout}
	} else {
		c.Dialer = &net.Dialer{LocalAddr: &net.UDPAddr{IP: net.ParseIP(src)}, Timeout: timeout}
	}
	r, _, err := c.Exchange(m, server)
	return r, err
}

// MustQueryFrom is QueryFrom that fails the test on a transport error.
func MustQueryFrom(t *testing.T, src, server, name string, qtype uint16, o QueryOpts) *dns.Msg {
	t.Helper()
	r, err := QueryFrom(src, server, name, qtype, o)
	if err != nil {
		t.Fatalf("query %s %s from %s via %s (tcp=%v): %v", name, dns.TypeToString[qtype], src, server, o.TCP, err)
	}
	return r
}

// FirstA returns the first A record's address in m's answer section, or "".
func FirstA(m *dns.Msg) string {
	for _, rr := range m.Answer {
		if a, ok := rr.(*dns.A); ok {
			return a.A.String()
		}
	}
	return ""
}

// WaitAFrom waits until name resolves from src (over UDP) to address want, then requires TCP to
// agree.
func WaitAFrom(t *testing.T, src, server, name, want string) {
	t.Helper()
	Eventually(t, 20*time.Second, func() error {
		r, err := QueryFrom(src, server, name, dns.TypeA, QueryOpts{})
		if err != nil {
			return err
		}
		if r.Rcode != dns.RcodeSuccess || FirstA(r) != want {
			return fmt.Errorf("%s from %s: rcode %s, A %q, want %s", name, src, dns.RcodeToString[r.Rcode], FirstA(r), want)
		}
		return nil
	})
	r := MustQueryFrom(t, src, server, name, dns.TypeA, QueryOpts{TCP: true})
	if r.Rcode != dns.RcodeSuccess || FirstA(r) != want {
		t.Fatalf("%s from %s over tcp: rcode %s A %q, want %s", name, src, dns.RcodeToString[r.Rcode], FirstA(r), want)
	}
}

// AXFRFrom transfers zone over TCP from server with the socket bound to src. keyName/secretB64
// sign the request; empty keyName sends it unsigned. An error from a refused transfer (for
// example "bad xfr rcode: 5") is returned with whatever records arrived before it.
func AXFRFrom(src, server, zone, keyName, secretB64 string) ([]dns.RR, error) {
	conn, err := (&net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(src)}, Timeout: 3 * time.Second}).Dial("tcp", server)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	m := new(dns.Msg)
	m.SetAxfr(dns.Fqdn(zone))
	tr := &dns.Transfer{Conn: &dns.Conn{Conn: conn}, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second}
	if keyName != "" {
		m.SetTsig(keyName, dns.HmacSHA256, 300, time.Now().Unix())
		tr.TsigSecret = map[string]string{keyName: secretB64}
	}
	ch, err := tr.In(m, server)
	if err != nil {
		return nil, err
	}
	var out []dns.RR
	var first error
	for env := range ch {
		if env.Error != nil {
			if first == nil {
				first = env.Error
			}
			continue
		}
		out = append(out, env.RR...)
	}
	return out, first
}

// DelvFrom is Delv with the query bound to the local source address src, so a split-view engine
// answers it from the view src selects.
func DelvFrom(t *testing.T, src, server, anchorFile, root, name, qtype string) string {
	t.Helper()
	host, port, err := net.SplitHostPort(server)
	if err != nil {
		t.Fatal(err)
	}
	// delv comes from $PATH and every argument is built by the calling test.
	out, err := exec.Command("delv", "-4", "-b", src, "@"+host, "-p", port, "-a", anchorFile, "+root="+root, name, qtype).CombinedOutput() // nosemgrep: dangerous-exec-command // #nosec G204 //nolint:gosec
	if err != nil && len(out) == 0 {
		t.Fatalf("delv: %v", err)
	}
	return string(out)
}

// DelvValidated reports whether a delv transcript shows a validated answer (positive, or a
// validated denial); "resolution failed: ncache" above a validated denial is not a failure.
func DelvValidated(out string) bool {
	failed := strings.Contains(out, "resolution failed") && !strings.Contains(out, "resolution failed: ncache")
	return !failed && (strings.Contains("\n"+out, "\n; fully validated\n") || strings.Contains("\n"+out, "\n; negative response, fully validated\n"))
}
