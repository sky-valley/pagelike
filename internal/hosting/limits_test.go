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

// streamHost serves one site whose data anyone may subscribe to, and opens
// streams on it the way the edge does.
type streamHost struct {
	t    *testing.T
	edge *httptest.Server
}

func newStreamHost(t *testing.T, cfg Config) *streamHost {
	t.Helper()
	reg, err := site.NewRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	core := server.New(server.Config{Domain: "content.example", TrustProxy: true}, reg, nil, nil)
	cfg.Domain, cfg.AdminToken, cfg.EdgeToken, cfg.IdentityToken = "content.example", "admin-secret", "edge-secret", "issuer-secret"
	cfg.IdentityURL, cfg.FrameOrigins = "http://127.0.0.1:1", []string{"https://app.example"}
	h, err := New(cfg, core)
	if err != nil {
		t.Fatal(err)
	}
	rules := `<div itemscope itemtype="https://pagelove.org/AuthorizationRule"><meta itemprop="actor" content="*"><meta itemprop="resource" content="/data/*"><meta itemprop="method" content="GET"><meta itemprop="action" content="Allow"></div>`
	b, _ := json.Marshal(Installation{Generation: 1, Version: "v1", Participation: true, Files: map[string][]byte{"index.html": []byte("<h1>Hello</h1>"), "rules.html": []byte(rules), "data/list.html": []byte(`<ul id="items"></ul>`)}})
	r := httptest.NewRequest("PUT", "https://upstream/v1/sites/one", strings.NewReader(string(b)))
	r.Header.Set("Authorization", "Bearer admin-secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 204 {
		t.Fatalf("install: %d %s", w.Code, w.Body.String())
	}
	edge := httptest.NewServer(h)
	t.Cleanup(edge.Close)
	return &streamHost{t: t, edge: edge}
}

// open asks for a stream and returns the answer; the caller closes its body.
func (x *streamHost) open() *http.Response {
	x.t.Helper()
	r, _ := http.NewRequest("GET", x.edge.URL+"/data/list.html", nil)
	r.Header.Set("Authorization", "Bearer edge-secret")
	r.Header.Set("X-Pagelike-Host", "one.content.example")
	r.Header.Set("Accept", "text/event-stream")
	resp, err := x.edge.Client().Do(r)
	if err != nil {
		x.t.Fatal(err)
	}
	x.t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// The host admits as many streams at once as it is configured to, refuses
// the next with 503 and Retry-After, and admits another when one ends.
func TestStreamsBeyondTheConfiguredLimitAreRefused(t *testing.T) {
	x := newStreamHost(t, Config{MaxStreams: 3})
	var open []*http.Response
	for i := 0; i < 3; i++ {
		resp := x.open()
		if resp.StatusCode != 200 {
			t.Fatalf("stream %d of 3: %d", i+1, resp.StatusCode)
		}
		open = append(open, resp)
	}
	over := x.open()
	if over.StatusCode != 503 || over.Header.Get("Retry-After") == "" {
		t.Fatalf("a fourth stream with a limit of three: %d, Retry-After %q", over.StatusCode, over.Header.Get("Retry-After"))
	}
	if resp := httpGet(t, x, "/data/list.html"); resp.StatusCode != 200 {
		t.Fatalf("a read while the streams are full: %d", resp.StatusCode)
	}
	open[0].Body.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp := x.open()
		if resp.StatusCode == 200 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no stream admitted within 5 seconds of one ending: %d", resp.StatusCode)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func httpGet(t *testing.T, x *streamHost, path string) *http.Response {
	t.Helper()
	r, _ := http.NewRequest("GET", x.edge.URL+path, nil)
	r.Header.Set("Authorization", "Bearer edge-secret")
	r.Header.Set("X-Pagelike-Host", "one.content.example")
	resp, err := x.edge.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

// A host that is told nothing admits DefaultMaxStreams streams at once and
// refuses the next.
func TestTheDefaultStreamLimit(t *testing.T) {
	x := newStreamHost(t, Config{})
	for i := 0; i < DefaultMaxStreams; i++ {
		if resp := x.open(); resp.StatusCode != 200 {
			t.Fatalf("stream %d of %d: %d", i+1, DefaultMaxStreams, resp.StatusCode)
		}
	}
	if resp := x.open(); resp.StatusCode != 503 {
		t.Fatalf("stream %d: %d, want 503", DefaultMaxStreams+1, resp.StatusCode)
	}
}

func TestAStreamLimitBelowZeroIsRefused(t *testing.T) {
	reg, err := site.NewRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	core := server.New(server.Config{Domain: "content.example", TrustProxy: true}, reg, nil, nil)
	if _, err := New(Config{Domain: "content.example", AdminToken: "admin-secret", EdgeToken: "edge-secret", IdentityToken: "issuer-secret", IdentityURL: "http://127.0.0.1:1", FrameOrigins: []string{"https://app.example"}, MaxStreams: -1}, core); err == nil {
		t.Fatal("a stream limit of -1 was accepted")
	}
}
