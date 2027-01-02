package httpapi_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	_ "github.com/sky-valley/pagelike/internal/compose" // exercise real R-COMP-32 bindings
	"github.com/sky-valley/pagelike/internal/identity"
	"github.com/sky-valley/pagelike/internal/server"
	"github.com/sky-valley/pagelike/internal/site"
)

const agentRules = `<html><body>
<div itemscope itemtype="https://pagelove.org/AuthorizationRule">
<meta itemprop="actor" content="*"><meta itemprop="resource" content="/open.html">
<meta itemprop="method" content="*"><meta itemprop="action" content="allow"></div>
<div itemscope itemtype="https://pagelove.org/AuthorizationRule">
<meta itemprop="actor" content="users"><meta itemprop="resource" content="/*">
<meta itemprop="method" content="*"><meta itemprop="action" content="allow"></div>
<div itemscope itemtype="https://pagelove.org/AuthorizationRule">
<meta itemprop="actor" content="users"><meta itemprop="resource" content="/blocked.html">
<meta itemprop="method" content="*"><meta itemprop="action" content="deny"></div>
</body></html>`

func agentPlane(t *testing.T) *plane {
	t.Helper()
	p := newPlane(t, site.Settings{DefaultGet: "deny"})
	p.author("/rules.html", agentRules)
	p.author("/open.html", "<html><body>Open</body></html>")
	p.author("/doc.html", "<html><body>Members only</body></html>")
	return p
}

func (p *plane) agent(opts identity.CredentialOptions) (string, string) {
	p.t.Helper()
	token, c, err := p.s.Users.CreateBearerCredential(p.t.Context(), opts)
	if err != nil {
		p.t.Fatal(err)
	}
	return "bEaReR " + token, c.ID
}

func privateResponse(t *testing.T, r *http.Response, want int) {
	t.Helper()
	if r.StatusCode != want || r.Header.Get("Cache-Control") != "private, no-store" || r.Header.Get("Set-Cookie") != "" {
		r.Body.Close()
		t.Fatalf("%s %s: status %d want %d, cache %q, cookies %d", r.Request.Method, r.Request.URL.Path, r.StatusCode, want, r.Header.Get("Cache-Control"), len(r.Cookies()))
	}
}

func TestAgentBoundaries(t *testing.T) {
	ctx := t.Context()
	p := agentPlane(t)
	if err := p.s.Users.Upsert(ctx, identity.User{Sub: "member"}, ""); err != nil {
		t.Fatal(err)
	}
	sid, err := p.s.Users.Login(ctx, "", &identity.Identity{Sub: "member"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	h := map[string]string{"Cookie": identity.CookieSecure + "=" + sid}
	if r := p.do("GET", "t.localhost", "/doc.html", "", h); !strings.Contains(readAll(r), "Members only") {
		t.Fatal("cookie fixture not authenticated")
	}
	auth, id := p.agent(identity.CredentialOptions{Sub: "worker"})
	h["Authorization"] = auth
	for _, host := range []string{"dav-t.localhost", "console.localhost"} {
		r := p.do("GET", host, "/api/sites", "", h)
		r.Body.Close()
		if r.StatusCode != 401 {
			t.Fatalf("%s accepted bearer: %d", host, r.StatusCode)
		}
	}
	srv := p.srv.Config.Handler.(*server.Server)
	if _, err := srv.Sites.Create(ctx, "other", site.Settings{}); err != nil {
		t.Fatal(err)
	}
	r := p.do("GET", "other.localhost", "/open.html", "", h)
	privateResponse(t, r, 401)
	r.Body.Close()
	if err := p.s.Users.RevokeCredential(ctx, id, false); err != nil {
		t.Fatal(err)
	}
	expired, eid := p.agent(identity.CredentialOptions{Sub: "worker"})
	if _, err := p.s.Store.DB().Exec("UPDATE agent_credentials SET expires_ms=1 WHERE id=?", eid); err != nil {
		t.Fatal(err)
	}
	for _, header := range []string{auth, expired, "Bearer agt_invalid"} {
		h["Authorization"] = header
		r := p.do("GET", "t.localhost", "/doc.html", "", h)
		privateResponse(t, r, 401)
		if !strings.Contains(readAll(r), `itemtype="https://pagelove.org/1.0/Error"`) || r.Header.Get("Vary") != "Authorization" {
			t.Fatal("missing denial document or Vary")
		}
		r = p.do("GET", "t.localhost", "/open.html", "", h)
		privateResponse(t, r, 401)
		r.Body.Close()
	}
	// An Authorization header that is not an agent's is the application's,
	// as before agents (R-PERM-71): the person signed in stays signed in.
	for _, header := range []string{"Bearer " + p.key, "Bearer the-apps-own-token", "Basic dGVzdA==", ""} {
		h["Authorization"] = header
		for path, want := range map[string]string{"/doc.html": "Members only", "/open.html": "Open"} {
			r := p.do("GET", "t.localhost", path, "", h)
			if body := readAll(r); r.StatusCode != 200 || !strings.Contains(body, want) || r.Header.Get("Cache-Control") == "private, no-store" {
				t.Errorf("a signed-in person visiting %s: %d, Cache-Control %q", path, r.StatusCode, r.Header.Get("Cache-Control"))
			}
		}
	}

	p.author("/session.html", `<html xmlns:p="https://pagelove.org/1.0"><body><p p:template="text/liquid">[{{ request.auth.username }}|{{ request.headers.authorization }}]</p></body></html>`)
	h["Authorization"] = "Bearer " + p.key
	r = p.do("GET", "t.localhost", "/session.html", "", h)
	if body := readAll(r); r.StatusCode != 200 || !strings.Contains(body, "[member|]") || strings.Contains(body, p.key) {
		t.Error("an authoring key must stay hidden and leave the visitor signed in")
	}
	doAuths := func(auths ...string) *http.Response {
		req, err := http.NewRequest("GET", p.srv.URL+"/session.html", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = "t.localhost"
		req.Header.Set("Cookie", identity.CookieSecure+"="+sid)
		for _, a := range auths {
			req.Header.Add("Authorization", a)
		}
		resp, err := p.srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	for _, tc := range []struct {
		name  string
		auths []string
		want  string
	}{
		{"pk before app", []string{"Bearer " + p.key, "Bearer the-apps-own-token"}, "[member|Bearer the-apps-own-token]"},
		{"app before pk", []string{"Bearer the-apps-own-token", "Bearer " + p.key}, "[member|Bearer the-apps-own-token]"},
		{"only pk values", []string{"Bearer " + p.key, "Bearer pk_other"}, "[member|]"},
	} {
		r = doAuths(tc.auths...)
		if body := readAll(r); r.StatusCode != 200 || !strings.Contains(body, tc.want) || strings.Contains(body, p.key) || strings.Contains(body, "pk_other") {
			t.Errorf("%s: status %d body %q want %q", tc.name, r.StatusCode, body, tc.want)
		}
	}
	validAgent, _ := p.agent(identity.CredentialOptions{Sub: "worker"})
	r = doAuths("Bearer "+p.key, validAgent)
	privateResponse(t, r, 401)
	if body := readAll(r); strings.Contains(body, p.key) || strings.Contains(body, "agt_") {
		t.Error("ambiguous pk_ + agt_ leaked a header value")
	}
}

func TestAgentWhoamiDetails(t *testing.T) {
	p := agentPlane(t)
	auth, id := p.agent(identity.CredentialOptions{Sub: "worker", Label: "Editor", Sponsor: "team", DelegatedBy: "leader", Methods: []string{"PUT"}})
	for _, method := range []string{"GET", "HEAD"} {
		r := p.do(method, "t.localhost", "/-pagelike/whoami", "", map[string]string{"Authorization": auth})
		privateResponse(t, r, 200)
		body := readAll(r)
		if method == "HEAD" {
			if body != "" {
				t.Error("HEAD returned a body")
			}
			continue
		}
		var got map[string]any
		if err := json.Unmarshal([]byte(body), &got); err != nil || got["sub"] != "worker" || got["cred_id"] != id || got["label"] != "Editor" || got["sponsor"] != "team" || got["delegated_by"] != "leader" {
			t.Errorf("whoami: %s (%v)", body, err)
		}
	}
}

func TestAgentDiscovery(t *testing.T) {
	const meta = "/.well-known/oauth-protected-resource"
	p := agentPlane(t)
	p.agent(identity.CredentialOptions{Sub: "worker"})
	p.srv.Config.Handler.(*server.Server).Public.TrustProxy = true
	h := map[string]string{"X-Forwarded-Proto": "https"}
	r := p.do("GET", "t.localhost:8443", "/doc.html", "", h)
	r.Body.Close()
	if r.StatusCode != 401 || r.Header.Get("WWW-Authenticate") != `Bearer realm="t.localhost:8443", resource_metadata="https://t.localhost:8443`+meta+`"` ||
		r.Header.Get("Link") != "<"+meta+`>; rel="oauth-protected-resource"` || r.Header.Get("Cache-Control") != "private, no-store" || r.Header.Get("Vary") != "Authorization" {
		t.Fatal("bad protected resource challenge")
	}
	for _, oidc := range []bool{false, true} {
		if oidc {
			if err := p.s.UpdateSettings(t.Context(), func(s *site.Settings) {
				s.OIDC = &site.OIDCConfig{Issuer: "https://issuer.example.org/.well-known/openid-configuration"}
			}); err != nil {
				t.Fatal(err)
			}
		}
		r := p.do("GET", "t.localhost:8443", meta, "", h)
		privateResponse(t, r, 200)
		var out struct {
			Resource string   `json:"resource"`
			Servers  []string `json:"authorization_servers"`
			Methods  []string `json:"bearer_methods_supported"`
			Agent    struct {
				Methods  []string `json:"methods"`
				Mode     string   `json:"knock_mode"`
				Endpoint string   `json:"knock_endpoint"`
			} `json:"pagelike_agent_auth"`
		}
		body := readAll(r)
		if err := json.Unmarshal([]byte(body), &out); err != nil || r.Header.Get("Vary") != "Host" || out.Resource != "https://t.localhost:8443" ||
			strings.Join(out.Methods, ",") != "header" || strings.Join(out.Agent.Methods, ",") != "bearer" || out.Agent.Mode != "closed" || out.Agent.Endpoint != "" {
			t.Fatalf("bad discovery: %s", body)
		}
		if !oidc {
			if strings.Contains(body, "knock_endpoint") || strings.Contains(body, "authorization_servers") {
				t.Fatal("unexpected discovery endpoints")
			}
		} else if strings.Join(out.Servers, ",") != "https://issuer.example.org" {
			t.Fatal("missing configured endpoints")
		}
		head := p.do("HEAD", "t.localhost:8443", meta, "", h)
		privateResponse(t, head, 200)
		if readAll(head) != "" || head.ContentLength != int64(len(body)) {
			t.Fatal("HEAD metadata mismatch")
		}
	}
	r = p.do("POST", "t.localhost", meta, "", nil)
	privateResponse(t, r, 405)
	r.Body.Close()
}

func TestAgentCacheAndScope(t *testing.T) {
	p := agentPlane(t)
	r := p.do("PUT", "dav-t.localhost", "/style.css", "body { color: black }", map[string]string{"Content-Type": "text/css"})
	r.Body.Close()
	if r.StatusCode != 201 {
		t.Fatal("asset setup failed")
	}
	auth, _ := p.agent(identity.CredentialOptions{Sub: "worker", Methods: []string{"GET", "OPTIONS"}, Resources: []string{"/doc.html", "/style.css", "/missing.html", "/blocked.html"}})
	for _, path := range []string{"/doc.html", "/style.css"} {
		h := map[string]string{"Authorization": auth}
		r := p.do("GET", "t.localhost", path, "", h)
		privateResponse(t, r, 200)
		r.Body.Close()
		tag := r.Header.Get("ETag")
		r = p.do("HEAD", "t.localhost", path, "", h)
		privateResponse(t, r, 200)
		r.Body.Close()
		h["Range"] = "bytes=0-1"
		r = p.do("GET", "t.localhost", path, "", h)
		privateResponse(t, r, 206)
		r.Body.Close()
		h["If-None-Match"] = tag
		r = p.do("GET", "t.localhost", path, "", h)
		privateResponse(t, r, 304)
		r.Body.Close()
	}
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{"GET", "/work/%2e%2e/secret.html", 400}, {"GET", "/missing.html", 404}, {"GET", "/blocked.html", 403}, {"GET", "/open.html", 403},
		{"PUT", "/doc.html", 403}, {"DELETE", "/doc.html", 403}, {"POST", "/doc.html", 403}, {"MOVE", "/doc.html", 403},
		{"OPTIONS", "/open.html", 403}, {"OPTIONS", "/doc.html", 200},
	} {
		r := p.do(tc.method, "t.localhost", tc.path, "", map[string]string{"Authorization": auth})
		privateResponse(t, r, tc.status)
		r.Body.Close()
		if tc.status == 200 && r.Header.Get("Allow") != "GET, HEAD, OPTIONS" {
			t.Errorf("Allow: %q", r.Header.Get("Allow"))
		}
	}
	move, _ := p.agent(identity.CredentialOptions{Sub: "mover", Methods: []string{"MOVE"}, Resources: []string{"/doc.html"}})
	r = p.do("MOVE", "t.localhost", "/doc.html", "", map[string]string{"Authorization": move, "Destination": "/open.html"})
	privateResponse(t, r, 403)
	r.Body.Close()
	r = p.do("GET", "t.localhost", "/doc.html", "", map[string]string{"Authorization": move, "Accept": "text/event-stream"})
	privateResponse(t, r, 403)
	r.Body.Close()

	// Scoped credentials can always inspect their own identity on /-pagelike/whoami.
	scoped, _ := p.agent(identity.CredentialOptions{Sub: "reader", Roles: []string{"workers"}, Methods: []string{"PUT"}, Resources: []string{"/work/*"}})
	r = p.do("GET", "t.localhost", "/-pagelike/whoami", "", map[string]string{"Authorization": scoped})
	privateResponse(t, r, 200)
	var who map[string]any
	if err := json.NewDecoder(r.Body).Decode(&who); err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if who["authenticated"] != true || who["sub"] != "reader" {
		t.Fatalf("whoami: %#v", who)
	}
	roles, _ := who["roles"].([]any)
	if len(roles) != 1 || roles[0] != "workers" {
		t.Fatalf("whoami roles: %#v", who["roles"])
	}
	r = p.do("HEAD", "t.localhost", "/-pagelike/whoami", "", map[string]string{"Authorization": scoped})
	privateResponse(t, r, 200)
	r.Body.Close()
}

func TestAgentStream(t *testing.T) {
	p := agentPlane(t)
	auth, id := p.agent(identity.CredentialOptions{Sub: "worker", Methods: []string{"GET", "PUT"}, Resources: []string{"/doc.html"}})
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", p.srv.URL+"/doc.html", nil)
	req.Host = "t.localhost"
	req.Header.Set("Authorization", auth)
	req.Header.Set("Accept", "text/event-stream")
	r, err := p.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	privateResponse(t, r, 200)
	rd := bufio.NewReader(r.Body)
	w := p.do("PUT", "t.localhost", "/doc.html", "<html><body>Edited</body></html>", map[string]string{"Authorization": auth, "Content-Type": "text/html"})
	w.Body.Close()
	if w.StatusCode >= 300 {
		t.Fatalf("write: %d", w.StatusCode)
	}
	var event strings.Builder
	for !strings.Contains(event.String(), `itemprop="id" content="worker"`) {
		line, err := rd.ReadString('\n')
		if err != nil {
			t.Fatalf("reading mutation: %v", err)
		}
		event.WriteString(line)
	}
	if !strings.Contains(event.String(), `itemprop="kind" content="bearer"`) {
		t.Fatal("wrong mutation actor")
	}
	if err := p.s.Users.RevokeCredential(ctx, id, false); err != nil {
		t.Fatal(err)
	}
	tail, err := io.ReadAll(rd)
	if err != nil || !strings.Contains(string(tail), "event: reset") || !strings.Contains(string(tail), "session-invalidated") {
		t.Fatalf("expected reset and EOF: %v %s", err, tail)
	}
}
