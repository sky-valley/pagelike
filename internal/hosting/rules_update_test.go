package hosting

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sky-valley/pagelike/internal/server"
	"github.com/sky-valley/pagelike/internal/site"
)

// A new published version's rules govern the next write, on a site that has
// already served a write under the previous version's rules.
func TestNewVersionRulesGovernNextWrite(t *testing.T) {
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redeem" {
			json.NewEncoder(w).Encode(map[string]any{"subject": "participant-one", "session": "remote-session", "expiresAt": time.Now().Add(time.Hour).UnixMilli()})
			return
		}
		w.WriteHeader(204)
	}))
	defer issuer.Close()
	reg, err := site.NewRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	core := server.New(server.Config{Domain: "content.example", TrustProxy: true}, reg, nil, nil)
	h, err := New(Config{Domain: "content.example", AdminToken: "admin-secret", EdgeToken: "edge-secret", IdentityURL: issuer.URL, IdentityToken: "issuer-secret", FrameOrigins: []string{"https://player.example"}}, core)
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, token, body, selector string, cookie *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "https://example.content.example"+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-Pagelike-Host", "example.content.example")
		r.Header.Set("Origin", "https://example.content.example")
		r.Header.Set("Content-Type", "text/html")
		if selector != "" {
			r.Header.Set("Range", "selector="+selector)
		}
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	rules := func(kinds string) []byte {
		return []byte(`<div itemscope itemtype="https://pagelove.org/AuthorizationRule"><meta itemprop="actor" content="users"><meta itemprop="resource" content="/data/list.html"><meta itemprop="method" content="POST"><meta itemprop="selector" content="#list"><meta itemprop="action" content="Allow"></div>
<div itemscope itemtype="https://pagelove.org/Trigger"><meta itemprop="resource" content="/data/list.html"><meta itemprop="method" content="POST"><div itemprop="action" itemscope itemtype="https://pagelove.org/Sessel"><script itemprop="source" type="text/sessel">
@schema Context url("https://pagelove.org/Context");
@schema HTTPResponse url("https://pagelove.org/HTTPResponse");
let body = Document.parse("<div>" + Context.request.body + "</div>");
let kind = body.children().first().attr("data-kind");
if (` + kinds + `) {
  throw new HTTPResponse { status: 422, message: "Unknown action." }
}
</script></div></div>`)
	}
	install := func(generation int64, version string, rules []byte) {
		b, _ := json.Marshal(Installation{Generation: generation, Version: version, Participation: true, Files: map[string][]byte{"index.html": []byte("<h1>Hello</h1>"), "rules.html": rules, "data/list.html": []byte(`<ul id="list"></ul>`)}})
		if w := call("PUT", "/v1/sites/example", "admin-secret", string(b), "", nil); w.Code != 204 {
			t.Fatalf("install %s: %d %s", version, w.Code, w.Body.String())
		}
	}
	install(1, "v1", rules(`kind != "item"`))
	w := call("POST", "/-/session", "edge-secret", `{"ticket":"pass"}`, "", nil)
	if w.Code != 200 {
		t.Fatalf("exchange: %d %s", w.Code, w.Body.String())
	}
	ck := w.Result().Cookies()[0]
	if w := call("POST", "/data/list.html", "edge-secret", `<li data-kind="item">a</li>`, "#list", ck); w.Code >= 300 {
		t.Fatalf("item under v1: %d %s", w.Code, w.Body.String())
	}
	if w := call("POST", "/data/list.html", "edge-secret", `<li data-kind="remove"></li>`, "#list", ck); w.Code != 422 {
		t.Fatalf("remove under v1: %d %s", w.Code, w.Body.String())
	}
	install(2, "v2", rules(`kind != "item" && kind != "remove"`))
	if w := call("GET", "/rules.html", "edge-secret", "", "", nil); !strings.Contains(w.Body.String(), `kind != "remove"`) {
		t.Fatalf("v2 rules not stored: %s", w.Body.String())
	}
	if w := call("POST", "/data/list.html", "edge-secret", `<li data-kind="remove"></li>`, "#list", ck); w.Code >= 300 {
		t.Fatalf("remove under v2 rules: %d %s", w.Code, w.Body.String())
	}
}
