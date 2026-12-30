package api_test

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/piwi3910/nexora/mgmt/internal/api"
)

func TestBasePath(t *testing.T) {
	e := newAPIWith(t, func(d *api.Deps) {
		d.BasePath = "/dns-filter"
		d.Auth.CookiePath = "/dns-filter"
	})
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for path, want := range map[string]int{
		"/dns-filter":                   http.StatusPermanentRedirect,
		"/dns-filter/":                  http.StatusOK,
		"/dns-filter/zones/x":           http.StatusOK,
		"/dns-filter/api/v1/health":     http.StatusOK,
		"/api/v1/health":                http.StatusOK, // probes and in-cluster clients
		"/dns-filter/api/v1/nope":       http.StatusNotFound,
		"/dns-filter/api/v1/upstreams":  http.StatusUnauthorized,
		"/dns-filterx/api/v1/upstreams": http.StatusOK, // not below the prefix: a GUI route
	} {
		resp, err := noRedirect.Get(e.srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("GET %s = %d, want %d", path, resp.StatusCode, want)
		}
	}

	c := e.client(t)
	c.base = e.srv.URL + "/dns-filter/api/v1"
	setup := map[string]any{"token": e.setup, "username": "admin", "email": "a@example.net", "password": "correct horse battery"}
	if code := c.do(http.MethodPost, "/setup", setup, nil); code != http.StatusCreated {
		t.Fatalf("setup below the prefix = %d", code)
	}
	if code := c.do(http.MethodGet, "/auth/me", nil, nil); code != http.StatusOK {
		t.Fatalf("me below the prefix = %d", code)
	}
	root, _ := url.Parse(e.srv.URL + "/")
	if got := c.hc.Jar.Cookies(root); len(got) != 0 {
		t.Fatalf("session cookie sent outside the prefix: %v", got)
	}
}

// A proxy admin is no substitute for a real one, and its role is not editable here.
func TestProxyUserAdministration(t *testing.T) {
	e := newAPI(t)
	c := e.client(t)
	var admin struct {
		ID       string `json:"id"`
		Revision int64  `json:"revision"`
	}
	setup := map[string]any{"token": e.setup, "username": "admin", "email": "a@example.net", "password": "correct horse battery"}
	if code := c.do(http.MethodPost, "/setup", setup, &admin); code != http.StatusCreated {
		t.Fatalf("setup = %d", code)
	}
	var id string
	if err := e.st.Pool.QueryRow(e.ctx, `insert into users(username, role, source, proxy_subject)
		values ('pat', 'admin', 'proxy', 'u-1') returning id::text`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if code := c.do(http.MethodPut, "/users/"+admin.ID, map[string]any{"revision": 1, "email": "", "role": "viewer", "disabled": false}, nil); code != http.StatusConflict {
		t.Errorf("demote the last real admin = %d, want 409", code)
	}
	if code := c.do(http.MethodPut, "/users/"+id, map[string]any{"revision": 1, "email": "", "role": "viewer", "disabled": false}, nil); code != http.StatusBadRequest {
		t.Errorf("change a proxy user's role = %d, want 400", code)
	}
	if code := c.do(http.MethodPut, "/users/"+id, map[string]any{"revision": 1, "email": "", "role": "admin", "disabled": true}, nil); code != http.StatusOK {
		t.Errorf("disable a proxy user = %d, want 200", code)
	}
	if code := c.do(http.MethodDelete, "/users/"+id+"?revision=2", nil, nil); code != http.StatusNoContent {
		t.Errorf("delete a proxy user = %d, want 204", code)
	}
}
