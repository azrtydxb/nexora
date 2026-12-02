package querylog_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/piwi3910/nexora/mgmt/internal/config"
	"github.com/piwi3910/nexora/mgmt/internal/querylog"
)

var viewQuery = querylog.Query{
	ZoneIDs: []string{"z-int"}, FamilyIDs: []string{"f1"}, ViewNames: []string{"internal", querylog.DefaultViewName}, Limit: 5,
}

func wantView(t *testing.T, page querylog.Page, err error) {
	t.Helper()
	if err != nil || len(page.Records) != 1 {
		t.Fatalf("search: %+v %v", page, err)
	}
	r := page.Records[0]
	if r.ZoneID != "z-int" || r.ZoneFamilyID != "f1" || r.ViewName != "internal" || r.ConfigRevision != 3 {
		t.Errorf("view fields: %+v", r)
	}
}

func TestOpenSearchZoneViewFilterAndDecode(t *testing.T) {
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"hits":{"hits":[{"_source":{"@timestamp":"2026-12-02T10:00:00Z","attributes":{"client.address":"10.0.0.9","dns.question.name":"q.example.","dns.question.type":"A","dns.response.code":"NOERROR","nexora.cache":"auth","nexora.zone.id":"z-int","nexora.zone.family_id":"f1","nexora.zone.view":"internal","nexora.zone.config_revision":3}},"sort":[1]},{"_source":{"@timestamp":"2026-12-02T09:00:00Z","attributes":{"dns.question.name":"old.example."}},"sort":[0]}]}}`)
	}))
	defer srv.Close()
	os, err := querylog.NewOpenSearch(config.OpenSearchConfig{URL: srv.URL, Index: "nexora-querylog-*"})
	if err != nil {
		t.Fatal(err)
	}
	q := viewQuery
	q.Limit = 1
	page, err := os.Search(context.Background(), q)
	wantView(t, page, err)
	for _, want := range []string{
		`"attributes.nexora.zone.id.keyword":["z-int"]`,
		`"attributes.nexora.zone.family_id.keyword":["f1"]`,
		`"attributes.nexora.zone.view.keyword":["internal","default"]`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("query lacks %s: %s", want, body)
		}
	}
	// A document from before views existed decodes without attribution.
	q.Limit = 5
	page, err = os.Search(context.Background(), q)
	if err != nil || len(page.Records) != 2 || page.Records[1].ViewName != "" || page.Records[1].ZoneID != "" || page.Records[1].ConfigRevision != 0 {
		t.Fatalf("old document: %+v %v", page, err)
	}
}

func TestClickHouseZoneViewFilterAndDecode(t *testing.T) {
	srv, reqs, _ := fakeClickHouse(t, func(w http.ResponseWriter, _ chRequest) {
		w.Header().Set("X-ClickHouse-Format", "JSONEachRow")
		_, _ = fmt.Fprintln(w, `{"t":"1757844000123456789","rowid":"0b0c6f1e-3d2a-4c5b-9e8f-7a6b5c4d3e2f","name":"a.test.","client":"10.0.0.1","qtype":"A","rcode":"NOERROR","cache":"auth","filter":"none","upstreams_raced":0,"upstream":"","transport":"udp","engine_id":"e1","duration_us":7,"zone_id":"z-int","zone_family_id":"f1","view_name":"internal","config_revision":"3"}`)
		_, _ = fmt.Fprintln(w, chRow(1757844000123456788, "1b0c6f1e-3d2a-4c5b-9e8f-7a6b5c4d3e2f"))
	})
	ch := newTestClickHouse(t, srv.URL)
	page, err := ch.Search(context.Background(), viewQuery)
	if err == nil && len(page.Records) == 2 {
		if old := page.Records[1]; old.ViewName != "" || old.ZoneID != "" || old.ConfigRevision != 0 {
			t.Errorf("row without view columns: %+v", old)
		}
		page.Records = page.Records[:1]
	}
	wantView(t, page, err)
	r := (*reqs)[0]
	for _, want := range []string{"ZoneID IN {zone_ids:Array(String)}", "ZoneFamilyID IN {zone_family_ids:Array(String)}", "ViewName IN {view_names:Array(String)}"} {
		if !strings.Contains(r.sql, want) {
			t.Errorf("sql lacks %q:\n%s", want, r.sql)
		}
	}
	if strings.Contains(r.sql, "z-int") || strings.Contains(r.sql, "internal") {
		t.Errorf("a user value reached the SQL text:\n%s", r.sql)
	}
	if got := r.query.Get("param_view_names"); got != "['internal','default']" {
		t.Errorf("param_view_names %q", got)
	}
}

func TestLokiZoneViewFilterAndDecode(t *testing.T) {
	to := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	f := newFakeLoki(t, func(w http.ResponseWriter, _ lokiReq) {
		_, _ = fmt.Fprint(w, streamsJSON([]lokiEntry{
			{ns: to.UnixNano(), line: "a", md: map[string]string{
				"dns_question_name": "a.test.", "nexora_zone_id": "z-int", "nexora_zone_family_id": "f1",
				"nexora_zone_view": "internal", "nexora_zone_config_revision": "3",
			}},
			{ns: to.UnixNano() - 1, line: "b", md: map[string]string{"dns_question_name": "old.test."}},
		}))
	})
	l := newLoki(t, config.LokiConfig{URL: f.URL, Selector: engineSelector, Lookback: time.Hour})
	q0 := viewQuery
	q0.From, q0.To = to.Add(-time.Hour), to
	page, err := l.Search(context.Background(), q0)
	if err == nil && len(page.Records) == 2 {
		if old := page.Records[1]; old.ViewName != "" || old.ZoneID != "" || old.ConfigRevision != 0 {
			t.Errorf("entry without view metadata: %+v", old)
		}
		page.Records = page.Records[:1]
	}
	wantView(t, page, err)
	q := f.requests()[0].Query
	for _, want := range []string{
		`nexora_zone_id=~"^(?:z-int)$"`, `nexora_zone_family_id=~"^(?:f1)$"`, `nexora_zone_view=~"^(?:internal|default)$"`,
	} {
		if !strings.Contains(q, want) {
			t.Errorf("query %s lacks %s", q, want)
		}
	}
}
