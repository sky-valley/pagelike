package httpapi_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sky-valley/pagelike/internal/control"
	"github.com/sky-valley/pagelike/internal/httpapi"
	"github.com/sky-valley/pagelike/internal/identity"
	"github.com/sky-valley/pagelike/internal/server"
	"github.com/sky-valley/pagelike/internal/site"
)

// The sign-in page keeps its own framing policy (embed origins) whatever
// the site's page policy says.
func TestSignInKeepsItsFramePolicy(t *testing.T) {
	f := newFixture(t, site.Settings{FrameAncestors: []string{"https://player.example"}})
	if err := f.site.Users.Upsert(context.Background(), identity.User{Sub: "bob"}, "pw"); err != nil {
		t.Fatal(err)
	}
	b := &browser{f: f}
	r := b.do("GET", "/-pagelike/login", nil)
	if r.status != http.StatusOK || !strings.HasSuffix(r.header.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Errorf("sign-in page: %d %q", r.status, r.header.Get("Content-Security-Policy"))
	}
	if got := b.do("GET", "/doc.html", nil).header.Get("Content-Security-Policy"); got != "frame-ancestors https://player.example" {
		t.Errorf("page: %q", got)
	}
}

// An instance default applies to sites without their own policy; a site's
// policy replaces it.
func TestInstanceFramePolicy(t *testing.T) {
	dir := t.TempDir()
	reg, err := site.NewRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctl, err := control.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Config{Domain: "localhost", FrameAncestors: []string{"self"}}, reg, ctl, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx := context.Background()
	if _, err := reg.Create(ctx, "a", site.Settings{DefaultGet: "allow"}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Create(ctx, "b", site.Settings{DefaultGet: "allow", FrameAncestors: []string{"https://x.example"}}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(func() { ts.Close(); reg.Close(); ctl.Close() })
	get := func(host string) string {
		req, _ := http.NewRequest("GET", ts.URL+"/missing.html", nil)
		req.Host = host
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.Header.Get("Content-Security-Policy")
	}
	if got := get("a.localhost"); got != "frame-ancestors 'self'" {
		t.Errorf("instance default: %q", got)
	}
	if got := get("b.localhost"); got != "frame-ancestors https://x.example" {
		t.Errorf("site policy: %q", got)
	}
}

func TestFramePolicySources(t *testing.T) {
	for _, c := range []struct {
		site, inst []string
		want       string
	}{
		{nil, nil, ""},
		{nil, []string{"none"}, "frame-ancestors 'none'"},
		{[]string{"self", "https://a.example:8443/", " http://b.example "}, nil, "frame-ancestors 'self' https://a.example:8443 http://b.example"},
		{[]string{"self", "none"}, nil, "frame-ancestors 'none'"},
		// Nothing valid fails closed instead of sending no policy.
		{[]string{"javascript:x", "https://a.example/path", "https://a.example; script-src *", "*.example"}, nil, "frame-ancestors 'none'"},
	} {
		if got := httpapi.FramePolicy(c.site, c.inst); got != c.want {
			t.Errorf("FramePolicy(%q, %q) = %q, want %q", c.site, c.inst, got, c.want)
		}
	}
}
