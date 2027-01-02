package hosting

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sky-valley/pagelike/internal/server"
	"github.com/sky-valley/pagelike/internal/site"
)

// A managed host has no agent sign-in: its people come from the platform.
// So nothing of it shows there. A visitor that signs its requests (Web Bot
// Auth: Signature, Signature-Input and Signature-Agent on ordinary reads) is
// answered as any other visitor, a refusal names no way in, the discovery
// address is an ordinary path, and a site's database gains no agent tables.
func TestAManagedHostHasNoAgentSignIn(t *testing.T) {
	reg, err := site.NewRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	core := server.New(server.Config{Domain: "content.example", TrustProxy: true}, reg, nil, nil)
	h, err := New(Config{Domain: "content.example", AdminToken: "admin-secret", EdgeToken: "edge-secret", IdentityToken: "issuer-secret",
		IdentityURL: "http://127.0.0.1:1", FrameOrigins: []string{"https://app.example"}}, core)
	if err != nil {
		t.Fatal(err)
	}
	rules := `<div itemscope itemtype="https://pagelove.org/AuthorizationRule"><meta itemprop="actor" content="*"><meta itemprop="resource" content="/data/*"><meta itemprop="method" content="GET"><meta itemprop="action" content="Allow"></div>` +
		`<div itemscope itemtype="https://pagelove.org/AuthorizationRule"><meta itemprop="actor" content="*"><meta itemprop="resource" content="/secret.html"><meta itemprop="method" content="GET"><meta itemprop="action" content="Deny"></div>`
	b, _ := json.Marshal(Installation{Generation: 1, Version: "v1", Participation: true, Files: map[string][]byte{"index.html": []byte("<h1>Hello</h1>"),
		"rules.html": []byte(rules), "data/list.html": []byte(`<ul id="items"></ul>`), "secret.html": []byte("<p>no</p>")}})
	r := httptest.NewRequest("PUT", "https://upstream/v1/sites/one", strings.NewReader(string(b)))
	r.Header.Set("Authorization", "Bearer admin-secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 204 {
		t.Fatalf("install: %d %s", w.Code, w.Body.String())
	}
	get := func(path string, headers map[string]string) (*http.Response, string) {
		t.Helper()
		r := httptest.NewRequest("GET", "https://upstream"+path, nil)
		r.Header.Set("Authorization", "Bearer edge-secret")
		r.Header.Set("X-Pagelike-Host", "one.content.example")
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		body, _ := io.ReadAll(w.Result().Body)
		return w.Result(), string(body)
	}

	plain, want := get("/data/list.html", nil)
	if plain.StatusCode != 200 {
		t.Fatalf("an open read: %d %s", plain.StatusCode, want)
	}
	for name, headers := range map[string]map[string]string{
		"a Web Bot Auth visitor": {
			"Signature-Agent": `"https://agent.example"`,
			"Signature-Input": `sig1=("@authority" "signature-agent");created=1735689600;keyid="poqkLGiymh_W0uP6PZFw-dvez3QJT5SolqXBCW38r0U";alg="ed25519";expires=1735693200;nonce="abcdefghijklmnop";tag="web-bot-auth"`,
			"Signature":       `sig1=:jdq0SqOwHdyHr9+r5jw3iYZH6aNGKijYp/EstF4RQTQdi5N5YYKrD+mCT1HA1nZDsi6nJKuHxUi/5Syp3rLWBA==:`,
		},
		"a Signature-Agent alone": {"Signature-Agent": `"https://agent.example"`},
		"a signature with pagelike's own tag": {
			"Signature-Input": `sig1=("@method" "@target-uri");created=1735689600;expires=1735689660;keyid="poqkLGiymh_W0uP6PZFw-dvez3QJT5SolqXBCW38r0U";alg="ed25519";nonce="abcdefghijklmnop";tag="pagelike-agent-auth"`,
			"Signature":       `sig1=:jdq0SqOwHdyHr9+r5jw3iYZH6aNGKijYp/EstF4RQTQdi5N5YYKrD+mCT1HA1nZDsi6nJKuHxUi/5Syp3rLWBA==:`,
		},
	} {
		resp, body := get("/data/list.html", headers)
		if resp.StatusCode != 200 || body != want {
			t.Errorf("%s is answered %d %q, want the page any visitor gets", name, resp.StatusCode, body)
		}
		for _, k := range []string{"Cache-Control", "Vary", "ETag"} {
			if resp.Header.Get(k) != plain.Header.Get(k) {
				t.Errorf("%s: %s is %q, want %q as for any visitor", name, k, resp.Header.Get(k), plain.Header.Get(k))
			}
		}
	}

	// Authorization belongs to the edge transport. A visitor token in
	// its place fails there, before the site can resolve a principal.
	bad, _ := get("/data/list.html", map[string]string{"Authorization": "Bearer agt_invalid"})
	if bad.StatusCode != 401 || bad.Header.Get("Link") != "" || bad.Header.Get("WWW-Authenticate") != "" || bad.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("an agent bearer in place of edge authentication: %d %v", bad.StatusCode, bad.Header)
	}

	refused, _ := get("/secret.html", nil)
	if refused.StatusCode != 401 {
		t.Fatalf("a denied read: %d", refused.StatusCode)
	}
	// The engine spells WWW-Authenticate as HTTP does, which Header.Get misses.
	for k, v := range refused.Header {
		if strings.EqualFold(k, "WWW-Authenticate") || k == "Link" || k == "Vary" {
			t.Errorf("a refusal on a managed host carries %s: %q", k, v)
		}
	}
	if v := refused.Header.Get("Cache-Control"); v != "no-store" {
		t.Errorf("a refusal's Cache-Control is %q, want the host's no-store", v)
	}

	if resp, body := get("/.well-known/oauth-protected-resource", nil); resp.StatusCode == 200 || strings.Contains(body, "pagelike_agent_auth") {
		t.Errorf("the discovery address answers %d %q on a managed host", resp.StatusCode, body)
	}

	s, err := reg.Get(context.Background(), "one")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Users.PruneAgents(context.Background()); err != nil {
		t.Fatal(err)
	}
	var tables int
	if err := s.Store.DB().QueryRow(`SELECT count(*) FROM sqlite_master WHERE name LIKE 'agent_%'`).Scan(&tables); err != nil {
		t.Fatal(err)
	}
	if tables != 0 {
		t.Errorf("a site nobody gave agent sign-in has %d agent tables and indexes", tables)
	}
}
