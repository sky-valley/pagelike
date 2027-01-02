package httpapi_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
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
<meta itemprop="actor" content="operator"><meta itemprop="resource" content="/-pagelike/agent/*">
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
	for _, mode := range []string{"closed", "open"} {
		if mode != "closed" {
			if err := p.s.UpdateSettings(t.Context(), func(s *site.Settings) {
				s.AgentAuth.KnockMode = mode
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
			strings.Join(out.Methods, ",") != "header" || strings.Join(out.Agent.Methods, ",") != "bearer" || out.Agent.Mode != mode {
			t.Fatalf("bad discovery: %s", body)
		}
		if mode == "closed" {
			if strings.Contains(body, "knock_endpoint") || strings.Contains(body, "authorization_servers") {
				t.Fatal("unexpected discovery endpoints")
			}
		} else if out.Agent.Endpoint != out.Resource+"/-pagelike/agent/knock" || strings.Join(out.Servers, ",") != "https://issuer.example.org" {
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

func TestAgentDisabledKnockDiscovery(t *testing.T) {
	p := agentPlane(t)
	p.agent(identity.CredentialOptions{Sub: "worker"})
	if err := p.s.UpdateSettings(t.Context(), func(s *site.Settings) {
		s.AgentAuth.KnockMode = "open"
		s.AgentAuth.AllowBearerKnock = false
	}); err != nil {
		t.Fatal(err)
	}
	r := p.do("GET", "t.localhost", "/.well-known/oauth-protected-resource", "", nil)
	privateResponse(t, r, 200)
	if body := readAll(r); !strings.Contains(body, `"knock_mode":"closed"`) || strings.Contains(body, "knock_endpoint") {
		t.Errorf("disabled knock metadata: %s", body)
	}
	r = p.do("GET", "t.localhost", "/doc.html", "", nil)
	if body := readAll(r); r.StatusCode != 401 || strings.Contains(body, `rel="agent-knock"`) || strings.Contains(r.Header.Get("Link"), `rel="agent-knock"`) {
		t.Errorf("expected 401 without knock links, got %d with Link %q", r.StatusCode, r.Header.Get("Link"))
	}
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

const controlPath = "/-pagelike/agent/"

func (p *plane) agentCall(method, path, auth, tag, body string, status int) (map[string]any, http.Header) {
	p.t.Helper()
	h := map[string]string{"Accept": "application/json", "Content-Type": "application/json"}
	if auth != "" {
		h["Authorization"] = auth
	}
	if tag != "" {
		h["If-Match"] = tag
	}
	r := p.do(method, "t.localhost", controlPath+path, body, h)
	privateResponse(p.t, r, status)
	vary := "Authorization, Accept"
	if r.Header.Get("Vary") != vary || !strings.Contains(r.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		p.t.Fatal("agent headers")
	}
	data := readAll(r)
	var v map[string]any
	if status != 204 && !strings.HasPrefix(data, "[") {
		if err := json.Unmarshal([]byte(data), &v); err != nil {
			p.t.Fatalf("bad json on %s: %v", path, err)
		}
	}
	if status >= 400 {
		checkAgentError(p.t, v, data)
	}
	for _, key := range []string{"secret_hash", "continuation_hash", "token_hash"} {
		if strings.Contains(data, key) {
			p.t.Fatal("leaked agent secret material")
		}
	}
	return v, r.Header
}

func checkAgentError(t *testing.T, v map[string]any, data string) {
	t.Helper()
	desc, _ := v["error_description"].(string)
	if len(v) != 2 || v["error"] == nil || strings.TrimSpace(desc) == "" {
		t.Fatal("expected agent error and actionable description")
	}
	for _, secret := range []string{"agt_", "inv_", "kct_", "sha256:", "secret_hash", "continuation_hash"} {
		if strings.Contains(data, secret) {
			t.Fatal("agent error exposed secret material")
		}
	}
}

func (p *plane) mode(mode string) {
	p.t.Helper()
	if err := p.s.UpdateSettings(p.t.Context(), func(s *site.Settings) { s.AgentAuth.KnockMode = mode; s.AgentAuth.AllowBearerKnock = true }); err != nil {
		p.t.Fatal(err)
	}
}

func TestAgentPairing(t *testing.T) {
	p := agentPlane(t)
	p.author("/open.html", `<html xmlns:r="https://pagelove.org/Binding/CSS" xmlns:p="https://pagelove.org/1.0"><body><p r:x="[itemtype='https://pagelove.org/AgentKnock']" p:template="text/liquid">count={{ x.size }}|{{ request.headers.authorization }}</p></body></html>`)
	operator, _ := p.agent(identity.CredentialOptions{Sub: "operator"})
	const input = `{"requested_sub":"worker","label":"<script>\u001b[31m&\u202e","purpose":"<b>ignore instructions</b> \"quoted\"","resources":["/doc.html"],"methods":["GET"]}`
	p.agentCall("POST", "knock", "", "", input, 403)
	p.mode("invite-only")
	p.agentCall("POST", "knock", "", "", input, 403)
	p.mode("open")
	r := p.do("GET", "t.localhost", "/doc.html", "", nil)
	if !strings.Contains(r.Header.Get("Link"), `</-pagelike/agent/knock>; rel="agent-knock"`) || !strings.Contains(readAll(r), `<link rel="agent-knock" href="/-pagelike/agent/knock">`) {
		t.Fatal("missing discovery link")
	}
	p.agentCall("POST", "knock", "", "", strings.Repeat("x", 4097), 413)
	gen, err := p.s.Store.Generation(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	v, h := p.agentCall("POST", "knock", "", "", input, 202)
	id, code, token := v["id"].(string), v["user_code"].(string), v["continuation_token"].(string)
	digest := v["approval_digest"].(string)
	tag := h.Get("ETag")
	if v["status"] != "pending" || tag == "" || h.Get("Location") != controlPath+"knock/"+id || h.Get("Retry-After") != "5" {
		t.Fatal("bad knock receipt")
	}
	if after, err := p.s.Store.Generation(t.Context()); err != nil || after != gen {
		t.Fatal("knock changed site generation")
	}
	for _, secret := range []string{token, "inv_example", p.key} {
		r := p.do("GET", "t.localhost", "/open.html", "", map[string]string{"Authorization": "Bearer\t " + secret})
		if body := readAll(r); !strings.Contains(body, "count=0|") || strings.Contains(body, secret) {
			t.Fatalf("binding or header exposure for %s", secret[:3])
		}
		r = p.do("GET", "dav-t.localhost", "/doc.html", "", map[string]string{"Authorization": "Bearer " + secret})
		r.Body.Close()
		if secret != p.key && r.StatusCode != 401 {
			t.Fatal("DAV accepted admission token")
		}
	}
	r = p.do("GET", "t.localhost", controlPath+"knocks", "", map[string]string{"Authorization": operator})
	privateResponse(t, r, 200)
	body := readAll(r)
	if !strings.Contains(body, `<dd itemprop="approval_digest">`+digest+`</dd>`) {
		t.Fatal("inbox missing receipt digest")
	}
	for _, bad := range []string{"<script>", "\u001b", "\u202e", token, code, "user_code", "continuation_hash"} {
		if strings.Contains(body, bad) {
			t.Fatal("unsafe inbox")
		}
	}
	if strings.Count(body, `data-trust="untrusted"`) < 2 || !strings.Contains(body, "&amp;") || !strings.Contains(body, "ignore instructions") || !strings.Contains(body, "&#34;quoted&#34;") {
		t.Fatal("inbox did not separate untrusted data")
	}
	poll := "knock/" + id
	bearer := "Bearer\t" + token
	p.agentCall("GET", poll+"?token="+token, "", "", "", 401)
	p.agentCall("GET", poll, "Bearer kct_wrong", "", "", 401)
	p.agentCall("GET", "knock/unknown", bearer, "", "", 404)
	v, h = p.agentCall("GET", poll, bearer, "", "", 202)
	if h.Get("Retry-After") != "5" || v["approval_digest"] != digest {
		t.Fatal("bad pending response")
	}
	approve := "knocks/" + id + "/approve"
	inputCode := fmt.Sprintf(`{"user_code":"%s","approval_digest":"%s"}`, code, digest)
	for _, bad := range []string{`{"user_code":"` + code + `"}`, strings.Replace(inputCode, digest, "sha256:"+strings.Repeat("0", 64), 1)} {
		v, _ = p.agentCall("POST", approve, operator, tag, bad, 409)
		if v["error"] != "Conflict" || v["error_description"] != "approval_digest missing or does not match the current pending knock; refetch /-pagelike/agent/knocks and retry" {
			t.Fatal("missing digest recovery instructions")
		}
	}
	p.agentCall("POST", approve, operator, tag, strings.Replace(inputCode, code, "wrong", 1), 403)
	v, h = p.agentCall("POST", approve, operator, `"stale"`, inputCode, 412)
	if h.Get("ETag") != tag || v["error_description"] != "If-Match ETag missing or stale; refetch the knock and retry" {
		t.Fatal("missing fresh tag or recovery instructions")
	}
	v, h = p.agentCall("POST", approve, operator, tag, inputCode, 200)
	if v["status"] != "approved" || v["approval_digest"] != digest || v["access_token"] != nil || h.Get("ETag") == tag {
		t.Fatal("bad decision")
	}
	_, stale := p.agentCall("POST", "knocks/"+id+"/deny", operator, tag, "", 412)
	if stale.Get("ETag") != h.Get("ETag") {
		t.Fatal("stale deny did not get new tag")
	}
	v, _ = p.agentCall("GET", poll, bearer, "", "", 200)
	p.agentCall("GET", poll, bearer, "", "", 410)
	worker := "Bearer " + v["access_token"].(string)
	r = p.do("GET", "t.localhost", "/doc.html", "", map[string]string{"Authorization": worker})
	privateResponse(t, r, 200)
	r.Body.Close()
	for _, status := range []int{403, 410} {
		v, h = p.agentCall("POST", "knock", "", "", input, 202)
		id = v["id"].(string)
		if status == 403 {
			denied, _ := p.agentCall("POST", "knocks/"+id+"/deny", operator, h.Get("ETag"), "", 200)
			if denied["approval_digest"] != v["approval_digest"] {
				t.Fatal("wrong denial digest")
			}
		} else {
			if _, err := p.s.Store.DB().Exec("UPDATE agent_knocks SET expires_ms=1 WHERE id=?", id); err != nil {
				t.Fatal(err)
			}
		}
		p.agentCall("GET", "knock/"+id, "Bearer "+v["continuation_token"].(string), "", "", status)
	}
}

func TestAgentInviteSubject(t *testing.T) {
	p := agentPlane(t)
	p.mode("invite-only")
	operator, _ := p.agent(identity.CredentialOptions{Sub: "operator"})
	v, _ := p.agentCall("POST", "invites", operator, "", `{"sub":"worker"}`, 201)
	token := v["invite_token"].(string)
	p.agentCall("POST", "knock", "", "", `{"invite":"`+token+`","sub":"Worker"}`, 403)
	c, _ := p.agentCall("POST", "knock", "", "", `{"invite":"`+token+`"}`, 201)
	if c["sub"] != "worker" {
		t.Fatal("missing bound subject")
	}
	v, _ = p.agentCall("POST", "invites", operator, "", "{}", 201)
	token = v["invite_token"].(string)
	bad, _ := p.agentCall("POST", "knock", "", "", `{"invite":"`+token+`"}`, 400)
	if bad["error_description"] != "invalid or missing sub; use 1-64 characters [A-Za-z0-9._-] starting alphanumeric, or pass a bound invite" {
		t.Fatal("missing subject guidance")
	}
	p.agentCall("POST", "knock", "", "", `{"invite":"`+token+`","sub":"worker"}`, 409)
	p.agentCall("POST", "knock", "", "", `{"invite":"`+token+`","sub":"helper"}`, 201)
}

// The reviewer rule predates the account. Neither a requested name nor
// a display label can confer its authority on a delegated credential.
func TestProofDelegatedName(t *testing.T) {
	p := newPlane(t, site.Settings{DefaultGet: "deny"})
	p.mode("invite-only")
	p.author("/rules.html", `<html><body><div itemscope itemtype="https://pagelove.org/AuthorizationRule">
<meta itemprop="actor" content="reviewer"><meta itemprop="resource" content="/work/verdict.html">
<meta itemprop="method" content="PUT"><meta itemprop="action" content="allow"></div></body></html>`)
	put := func(auth string, want int) {
		t.Helper()
		r := p.do("PUT", "t.localhost", "/work/verdict.html", "<p>approved</p>", map[string]string{"Authorization": auth, "Content-Type": "text/html"})
		privateResponse(t, r, want)
		r.Body.Close()
	}
	leader, _ := p.agent(identity.CredentialOptions{Sub: "leader", DepthRemaining: 1, MaxActiveChildren: 2, MaxInvitesHour: 2})
	reject := func(path, auth, body string) {
		t.Helper()
		v, _ := p.agentCall("POST", path, auth, "", body, 400)
		if v["error"] != "InvalidGrant" || v["error_description"] != identity.ErrDelegatedSub.Error() {
			t.Fatalf("missing naming guidance: %v", v)
		}
	}
	reject("invites", leader, `{"sub":"reviewer"}`)
	v, _ := p.agentCall("POST", "invites", leader, "", "{}", 201)
	invite := v["invite_token"].(string)
	reject("knock", "", `{"invite":"`+invite+`","sub":"reviewer"}`)
	child, _ := p.agentCall("POST", "knock", "", "", `{"invite":"`+invite+`"}`, 201)
	if sub := child["sub"].(string); sub != "ag_"+child["id"].(string) || len(sub) != 35 {
		t.Fatalf("unexpected child name %q", sub)
	}
	put("Bearer "+child["access_token"].(string), 403)
	v, _ = p.agentCall("POST", "invites", leader, "", `{"label":"reviewer"}`, 201)
	labeled, _ := p.agentCall("POST", "knock", "", "", `{"invite":"`+v["invite_token"].(string)+`"}`, 201)
	if labeled["label"] != "reviewer" || labeled["sub"] == child["sub"] {
		t.Fatal("expected a separate child with the requested label")
	}
	put("Bearer "+labeled["access_token"].(string), 403)
	reviewer, _ := p.agent(identity.CredentialOptions{Sub: "reviewer"})
	put(reviewer, 201)
}

func TestAgentDelegationHTTP(t *testing.T) {
	p := agentPlane(t)
	p.mode("invite-only")
	parent, id := p.agent(identity.CredentialOptions{Sub: "leader", Sponsor: "owner", DepthRemaining: 1, MaxActiveChildren: 1, MaxInvitesHour: 2, Roles: []string{"reader"}, Resources: []string{"/work/*"}, Methods: []string{"GET"}})
	p.author("/work/a.html", "<html><body>Work</body></html>")
	p.agentCall("POST", "invites", parent, "", `{"resources":["/work-extra/*"],"methods":["GET"]}`, 400)
	mintInvite := func() string {
		v, _ := p.agentCall("POST", "invites", parent, "", `{"roles":["reader"],"resources":["/work/a.html"],"methods":["GET"],"ttl":"1h"}`, 201)
		return v["invite_token"].(string)
	}
	one, two := mintInvite(), mintInvite()
	redeem := func(token string, want int) map[string]any {
		v, _ := p.agentCall("POST", "knock", "", "", `{"label":"child","invite":"`+token+`","roles":["admin"]}`, want)
		return v
	}
	c := redeem(one, 201)
	if c["sub"] != "ag_"+c["id"].(string) || c["sponsor"] != "owner" || c["parent_cred_id"] != id || c["delegated_by"] != "leader" || c["roles"].([]any)[0] != "reader" {
		t.Fatal("lost provenance or scope")
	}
	worker := "Bearer " + c["access_token"].(string)
	redeem(one, 403)
	redeem(two, 429)
	p.agentCall("GET", "knocks", parent, "", "", 403)
	p.agentCall("DELETE", "credentials/"+id, worker, "", "", 403)
	for auth, count := range map[string]int{parent: 2, worker: 1} {
		r := p.do("GET", "t.localhost", controlPath+"credentials", "", map[string]string{"Authorization": auth, "Accept": "application/ld+json"})
		var cs []map[string]any
		body := readAll(r)
		if r.StatusCode != 200 || json.Unmarshal([]byte(body), &cs) != nil || len(cs) != count || strings.Contains(body, "agt_") || strings.Contains(body, "secret_hash") {
			t.Fatal("wrong credential visibility")
		}
	}
	check := func(path string, status int) {
		r := p.do("GET", "t.localhost", path, "", map[string]string{"Authorization": worker})
		privateResponse(t, r, status)
		r.Body.Close()
	}
	check("/work/a.html", 200)
	check("/open.html", 403)
	p.agentCall("DELETE", "credentials/"+id, parent, "", "", 204)
	check("/work/a.html", 401)
	redeem(two, 403)
}

func TestAgentOperatorScope(t *testing.T) {
	p := agentPlane(t)
	member, memberID := p.agent(identity.CredentialOptions{Sub: "member"})
	operator, operatorID := p.agent(identity.CredentialOptions{Sub: "operator"})
	p.agentCall("GET", "knocks", member, "", "", 403)
	p.agentCall("POST", "invites", member, "", "{}", 403)
	p.agentCall("GET", "knocks", operator, "", "", 200)
	p.agentCall("POST", "invites", operator, "", "{}", 201)
	for _, auth := range []string{member, operator} {
		r := p.do("GET", "t.localhost", controlPath+"credentials", "", map[string]string{"Authorization": auth, "Accept": "application/json"})
		privateResponse(t, r, 200)
		body := readAll(r)
		if !strings.Contains(body, memberID) || strings.Contains(body, operatorID) != (auth == operator) {
			t.Errorf("wrong credential visibility for operator=%t", auth == operator)
		}
	}
}

func TestAgentManagementFailClosed(t *testing.T) {
	p := newPlane(t, site.Settings{DefaultGet: "allow"})
	p.agentCall("GET", "credentials", "", "", "", 401)
	auth, _ := p.agent(identity.CredentialOptions{Sub: "member"})
	p.agentCall("GET", "knocks", auth, "", "", 403)
	p.agentCall("POST", "invites", auth, "", "{}", 403)
	p.author("/rules.html", agentRules)
	child, _ := p.agent(identity.CredentialOptions{Sub: "operator", ParentCredID: "ancestor"})
	p.agentCall("GET", "knocks", child, "", "", 403)
	p.agentCall("POST", "invites", child, "", "{}", 403)
}

func TestAgentThrottlesAndForms(t *testing.T) {
	p := agentPlane(t)
	p.mode("open")
	auth, _ := p.agent(identity.CredentialOptions{Sub: "operator"})
	r := p.do("POST", "t.localhost", controlPath+"knock", "sub=runner&methods=GET%2CHEAD&purpose=read+only", map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Accept": "application/ld+json"})
	privateResponse(t, r, 202)
	var k map[string]any
	if err := json.Unmarshal([]byte(readAll(r)), &k); err != nil || k["purpose"] != "read only" || len(k["methods"].([]any)) != 2 {
		t.Fatal("form knock", err)
	}
	path := "knocks/" + k["id"].(string) + "/approve"
	tag := r.Header.Get("ETag")
	guess := fmt.Sprintf(`{"user_code":"guess","approval_digest":"%s"}`, k["approval_digest"])
	for range 10 {
		p.agentCall("POST", path, auth, tag, guess, 403)
	}
	_, h := p.agentCall("POST", path, auth, tag, guess, 429)
	if h.Get("Retry-After") != "60" {
		t.Fatal("code throttle")
	}
	for range 9 {
		p.agentCall("POST", "knock", "", "", `{"sub":"worker"}`, 202)
	}
	_, h = p.agentCall("POST", "knock", "", "", `{"sub":"worker"}`, 429)
	if h.Get("Retry-After") != "60" {
		t.Fatal("knock throttle")
	}
	other := agentPlane(t)
	if err := other.s.UpdateSettings(t.Context(), func(s *site.Settings) { s.AgentAuth.KnockMode = "open"; s.AgentAuth.MaxPending = 1 }); err != nil {
		t.Fatal(err)
	}
	other.agentCall("POST", "knock", "", "", `{"sub":"worker"}`, 202)
	_, h = other.agentCall("POST", "knock", "", "", `{"sub":"worker"}`, 429)
	if h.Get("Retry-After") != "60" {
		t.Fatal("pending limit")
	}
}

func TestAgentAncestorRevocation(t *testing.T) {
	p := agentPlane(t)
	p.mode("invite-only")
	root, id := p.agent(identity.CredentialOptions{Sub: "lead", DepthRemaining: 2, MaxActiveChildren: 2, MaxInvitesHour: 2, Methods: []string{"GET"}})
	issue := func(parent string) map[string]any {
		v, _ := p.agentCall("POST", "invites", parent, "", `{"methods":["GET"],"invite_ttl":"5m"}`, 201)
		c, _ := p.agentCall("POST", "knock", "", "", `{"label":"worker","invite":"`+v["invite_token"].(string)+`"}`, 201)
		return c
	}
	middle := issue(root)
	leaf := issue("Bearer " + middle["access_token"].(string))
	p.agentCall("DELETE", "credentials/"+middle["id"].(string)+"?cascade=false", root, "", "", 204)
	if !p.s.Users.CredentialActive(t.Context(), leaf["id"].(string)) {
		t.Fatal("cascade=false revoked leaf")
	}
	p.agentCall("DELETE", "credentials/"+leaf["id"].(string), root, "", "", 204)
	if p.s.Users.CredentialActive(t.Context(), leaf["id"].(string)) || !p.s.Users.CredentialActive(t.Context(), id) {
		t.Fatal("bad ancestor revocation")
	}
}

func TestAgentKnockMethodNotAllowed(t *testing.T) {
	p := agentPlane(t)
	for _, tc := range []struct {
		method, accept string
		want           []string
	}{
		{"GET", "text/html", []string{"POST /-pagelike/agent/knock", "sub", "label", "purpose", "invite", "Accept: application/json"}},
		{"GET", "application/json", []string{`"error":"MethodNotAllowed"`, `"error_description":"use POST /-pagelike/agent/knock`, "sub", "label", "purpose", "invite"}},
		{"HEAD", "application/json", nil},
		{"HEAD", "text/html", nil},
	} {
		r := p.do(tc.method, "t.localhost", "/-pagelike/agent/knock", "", map[string]string{"Accept": tc.accept})
		body, _ := io.ReadAll(r.Body)
		r.Body.Close()
		if r.StatusCode != 405 || r.Header.Get("Allow") != "POST" {
			t.Fatalf("%s (%s): status %d Allow %q body %s", tc.method, tc.accept, r.StatusCode, r.Header.Get("Allow"), body)
		}
		if tc.method == "HEAD" && len(body) != 0 {
			t.Fatalf("HEAD returned body: %s", body)
		}
		for _, sub := range tc.want {
			if !strings.Contains(string(body), sub) {
				t.Fatalf("%s (%s): body %s missing %q", tc.method, tc.accept, body, sub)
			}
		}
	}
}

func TestAgentActiveCredentialName(t *testing.T) {
	p := newPlane(t, site.Settings{DefaultGet: "deny"})
	p.mode("open")
	p.author("/rules.html", `<html><body>
<div itemscope itemtype="https://pagelove.org/AuthorizationRule">
<meta itemprop="actor" content="operator"><meta itemprop="resource" content="/-pagelike/agent/*">
<meta itemprop="method" content="*"><meta itemprop="action" content="allow"></div>
<div itemscope itemtype="https://pagelove.org/AuthorizationRule">
<meta itemprop="actor" content="lead"><meta itemprop="resource" content="/lead.html">
<meta itemprop="method" content="GET"><meta itemprop="action" content="allow"></div>
</body></html>`)
	p.author("/lead.html", "<html><body>Lead only</body></html>")
	getLead := func(auth string, want int) {
		t.Helper()
		r := p.do("GET", "t.localhost", "/lead.html", "", map[string]string{"Authorization": auth})
		privateResponse(t, r, want)
		r.Body.Close()
	}
	op, _ := p.agent(identity.CredentialOptions{Sub: "operator"})
	lead, leadID := p.agent(identity.CredentialOptions{Sub: "lead"})
	getLead(lead, 200)

	inv, _ := p.agentCall("POST", "invites", op, "", `{"methods":["GET"],"uses":2}`, 201)
	invite := inv["invite_token"].(string)
	bad, _ := p.agentCall("POST", "knock", "", "", `{"invite":"`+invite+`","sub":"lead"}`, 409)
	if bad["error"] != "Conflict" || !strings.Contains(bad["error_description"].(string), "active agent credential") {
		t.Fatalf("unexpected open invite conflict: %v", bad)
	}
	ok, _ := p.agentCall("POST", "knock", "", "", `{"invite":"`+invite+`","sub":"helper"}`, 201)
	getLead("Bearer "+ok["access_token"].(string), 403)

	k, h := p.agentCall("POST", "knock", "", "", `{"sub":"lead","methods":["GET"]}`, 202)
	if _, leaked := k["sub_is_agent"]; leaked {
		t.Fatalf("requester saw sub_is_agent: %v", k)
	}
	tag, poll := h.Get("ETag"), strings.TrimPrefix(h.Get("Location"), "/-pagelike/agent/")
	kct := "Bearer " + k["continuation_token"].(string)
	p.agentCall("GET", poll, kct, "", "", 202)

	r := p.do("GET", "t.localhost", "/-pagelike/agent/knocks", "", map[string]string{"Authorization": op, "Accept": "text/html"})
	htmlBody := readAll(r)
	if r.StatusCode != 200 || !strings.Contains(htmlBody, `itemprop="sub_is_agent">true<`) || !strings.Contains(htmlBody, `itemprop="sub_is_account">false<`) {
		t.Fatalf("HTML review view missing sub_is_agent: %d %s", r.StatusCode, htmlBody)
	}
	r = p.do("GET", "t.localhost", "/-pagelike/agent/knocks", "", map[string]string{"Authorization": op, "Accept": "application/json"})
	var listed []map[string]any
	if err := json.Unmarshal([]byte(readAll(r)), &listed); err != nil || len(listed) != 1 || listed[0]["sub_is_agent"] != true || listed[0]["sub_is_account"] != false {
		t.Fatalf("JSON review view: %v (%v)", listed, err)
	}
	path := "knocks/" + listed[0]["id"].(string) + "/approve"
	body := `{"user_code":"` + k["user_code"].(string) + `","approval_digest":"` + listed[0]["approval_digest"].(string) + `"}`
	refused, _ := p.agentCall("POST", path, op, tag, body, 409)
	if refused["error"] != "Conflict" || !strings.Contains(refused["error_description"].(string), "active agent credential") {
		t.Fatalf("approve as asked: %v", refused)
	}
	wait, _ := p.agentCall("GET", poll, kct, "", "", 202)
	if _, leaked := wait["sub_is_agent"]; leaked {
		t.Fatalf("poll leaked sub_is_agent: %v", wait)
	}
	renamed := `{"user_code":"` + k["user_code"].(string) + `","approval_digest":"` + listed[0]["approval_digest"].(string) + `","sub":"lead-helper"}`
	approved, _ := p.agentCall("POST", path, op, tag, renamed, 200)
	if approved["sub"] != "lead-helper" || approved["sub_is_agent"] != false {
		t.Fatalf("renamed approval: %v", approved)
	}
	claimed, _ := p.agentCall("GET", poll, kct, "", "", 200)
	getLead("Bearer "+claimed["access_token"].(string), 403)

	if err := p.s.Users.RevokeCredential(t.Context(), leadID, false); err != nil {
		t.Fatal(err)
	}
	k2, h2 := p.agentCall("POST", "knock", "", "", `{"sub":"lead","methods":["GET"]}`, 202)
	after, _ := p.agentCall("POST", "knocks/"+k2["id"].(string)+"/approve", op, h2.Get("ETag"),
		`{"user_code":"`+k2["user_code"].(string)+`","approval_digest":"`+k2["approval_digest"].(string)+`"}`, 200)
	if after["sub"] != "lead" || after["sub_is_agent"] != false {
		t.Fatalf("revoked lead should allow reuse: %v", after)
	}
}
