package server_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sky-valley/pagelike/internal/control"
	"github.com/sky-valley/pagelike/internal/server"
	"github.com/sky-valley/pagelike/internal/site"
)

type testInstance struct {
	t   *testing.T
	dir string
	reg *site.Registry
	ctl *control.DB
	srv *httptest.Server
	key string
}

func newInstance(t *testing.T, sites ...string) *testInstance {
	t.Helper()
	dir := t.TempDir()
	reg, err := site.NewRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctl, err := control.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, s := range sites {
		if _, err := reg.Create(ctx, s, site.Settings{}); err != nil {
			t.Fatal(err)
		}
	}
	key, _, err := ctl.CreateKey(ctx, "test", []string{"*"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(server.New(server.Config{Domain: "localhost"}, reg, ctl, slog.New(slog.NewTextHandler(io.Discard, nil))))
	t.Cleanup(func() { srv.Close(); reg.Close(); ctl.Close() })
	return &testInstance{t: t, dir: dir, reg: reg, ctl: ctl, srv: srv, key: key}
}

func (in *testInstance) do(method, host, path string, hdr map[string]string, body string) (int, http.Header, string) {
	in.t.Helper()
	req, _ := http.NewRequest(method, in.srv.URL+path, strings.NewReader(body))
	req.Host = host
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	if strings.HasPrefix(host, "dav-") {
		req.Header.Set("Authorization", "Bearer "+in.key)
	}
	resp, err := in.srv.Client().Do(req)
	if err != nil {
		in.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(b)
}

const openRules = `<!DOCTYPE html><html><body><table><tr itemscope itemtype="https://pagelove.org/AuthorizationRule">
<td itemprop="actor">*</td><td itemprop="resource">/*</td><td><span itemprop="method">GET</span><span itemprop="method">POST</span>
<span itemprop="method">PUT</span></td><td itemprop="action">Allow</td></tr></table></body></html>`

func TestForkCopiesAuthoredStateOnly(t *testing.T) {
	in := newInstance(t, "sky")
	page := "<!DOCTYPE html><html><head><title>Show me your sky</title></head><body><h1>Show me your sky</h1><ul id=\"skies\"></ul></body></html>"
	if st, _, b := in.do("PUT", "dav-sky.localhost", "/rules.html", nil, openRules); st != 201 {
		t.Fatalf("rules: %d %s", st, b)
	}
	if st, _, b := in.do("PUT", "dav-sky.localhost", "/index.html", nil, page); st != 201 {
		t.Fatalf("page: %d %s", st, b)
	}
	// A participant contributes through the public plane.
	if st, _, b := in.do("POST", "sky.localhost", "/index.html", map[string]string{"Range": "selector=#skies"}, `<li id="p1">alice's sunset</li>`); st != 206 {
		t.Fatalf("participation: %d %s", st, b)
	}
	// A participant-created document.
	if st, _, b := in.do("PUT", "sky.localhost", "/uploads/p2.html", nil, "<p>bob's private note</p>"); st != 201 {
		t.Fatalf("participant doc: %d %s", st, b)
	}
	if _, err := site.Fork(context.Background(), in.reg, "sky", "dog", "show me your dog"); err != nil {
		t.Fatal(err)
	}
	st, _, body := in.do("GET", "dog.localhost", "/index.html", nil, "")
	if st != 200 || !strings.Contains(body, "Show me your sky") {
		t.Fatalf("fork page: %d %s", st, body)
	}
	if strings.Contains(body, "alice") {
		t.Fatalf("fork leaked participant contribution: %s", body)
	}
	if st, _, _ := in.do("GET", "dog.localhost", "/uploads/p2.html", nil, ""); st != 404 {
		t.Fatalf("fork leaked participant document: status %d", st)
	}
	// The original keeps its state.
	if _, _, body := in.do("GET", "sky.localhost", "/index.html", nil, ""); !strings.Contains(body, "alice") {
		t.Fatalf("source lost participant state: %s", body)
	}
	// Writes to the fork do not reach the source.
	in.do("POST", "dog.localhost", "/index.html", map[string]string{"Range": "selector=#skies"}, `<li id="d1">rex</li>`)
	if _, _, body := in.do("GET", "sky.localhost", "/index.html", nil, ""); strings.Contains(body, "rex") {
		t.Fatal("fork write leaked into source")
	}
	dog, _ := in.reg.Get(context.Background(), "dog")
	if l := dog.Settings().Lineage; l == nil || l.ForkedFrom != "sky" || l.SourceDigest == "" {
		t.Fatalf("lineage not recorded: %+v", l)
	}
}

func TestExportImportRoundTrip(t *testing.T) {
	in := newInstance(t, "src", "dst")
	in.do("PUT", "dav-src.localhost", "/rules.html", nil, openRules)
	in.do("PUT", "dav-src.localhost", "/a.html", nil, "<!DOCTYPE html><html><body><p id=x>one</p></body></html>")
	in.do("PUT", "dav-src.localhost", "/img/logo.png", map[string]string{"Content-Type": "image/png"}, "\x89PNG\r\n\x1a\nfake")
	in.do("PUT", "src.localhost", "/a.html", map[string]string{"Range": "selector=#x"}, "<p id=x>two</p>")
	ctx := context.Background()
	src, _ := in.reg.Get(ctx, "src")
	out := t.TempDir()
	if _, err := site.Export(ctx, src, out, "live"); err != nil {
		t.Fatal(err)
	}
	dst, _ := in.reg.Get(ctx, "dst")
	if _, err := site.Import(ctx, dst, out, site.ImportOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, _, body := in.do("GET", "dst.localhost", "/a.html", nil, ""); !strings.Contains(body, "two") {
		t.Fatalf("live state not imported: %s", body)
	}
	if st, h, body := in.do("GET", "dst.localhost", "/img/logo.png", nil, ""); st != 200 || h.Get("Content-Type") != "image/png" || body != "\x89PNG\r\n\x1a\nfake" {
		t.Fatalf("blob not byte-exact: %d %q %q", st, h.Get("Content-Type"), body)
	}
	a1, _ := src.Store.AuthoredDigest(ctx)
	a2, _ := dst.Store.AuthoredDigest(ctx)
	if a1 != a2 {
		t.Fatalf("authored baseline differs after import: %s vs %s", a1, a2)
	}
}

func TestImportRawServesIndexesAndForks(t *testing.T) {
	in := newInstance(t, "raw")
	src := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		full := filepath.Join(src, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("rules.html", openRules)
	write("index.html", `<!DOCTYPE html><html><head><link rel="stylesheet" href="/assets/style.css"></head><body><ul id="items"></ul></body></html>`)
	write("assets/style.css", "ul { list-style: none; }")
	write("assets/app.js", "window.ready = true;")
	write("img/logo.png", "\x89PNG\r\n\x1a\nfake")
	write(".git/HEAD", "ref: refs/heads/main")

	ctx := context.Background()
	st, err := in.reg.Get(ctx, "raw")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := site.ImportRaw(ctx, st, src); err != nil {
		t.Fatalf("ImportRaw: %v", err)
	}

	// Serve HTML and assets with inferred Content-Types.
	if code, h, body := in.do("GET", "raw.localhost", "/index.html", nil, ""); code != 200 || !strings.HasPrefix(h.Get("Content-Type"), "text/html") || !strings.Contains(body, `id="items"`) {
		t.Fatalf("GET /index.html = %d %q %q", code, h.Get("Content-Type"), body)
	}
	if code, h, body := in.do("GET", "raw.localhost", "/assets/style.css", nil, ""); code != 200 || h.Get("Content-Type") != "text/css" || body != "ul { list-style: none; }" {
		t.Fatalf("GET /assets/style.css = %d %q %q", code, h.Get("Content-Type"), body)
	}
	if code, h, body := in.do("GET", "raw.localhost", "/assets/app.js", nil, ""); code != 200 || h.Get("Content-Type") != "text/javascript" || body != "window.ready = true;" {
		t.Fatalf("GET /assets/app.js = %d %q %q", code, h.Get("Content-Type"), body)
	}
	if code, h, body := in.do("GET", "raw.localhost", "/img/logo.png", nil, ""); code != 200 || h.Get("Content-Type") != "image/png" || body != "\x89PNG\r\n\x1a\nfake" {
		t.Fatalf("GET /img/logo.png = %d %q %q", code, h.Get("Content-Type"), body)
	}
	if code, _, _ := in.do("GET", "raw.localhost", "/.git/HEAD", nil, ""); code != 404 {
		t.Fatalf("expected .git/HEAD to be skipped, got %d", code)
	}

	// AuthorizationRule in rules.html was indexed: public selector POST works.
	if code, _, body := in.do("POST", "raw.localhost", "/index.html", map[string]string{"Range": "selector=#items"}, `<li id="i1">hello</li>`); code != 206 {
		t.Fatalf("public POST after raw import = %d %s", code, body)
	}
	if code, _, body := in.do("GET", "raw.localhost", "/index.html", nil, ""); code != 200 || !strings.Contains(body, "hello") {
		t.Fatalf("GET after POST = %d %s", code, body)
	}

	// Forking from the raw-imported site copies authored baseline without participant writes.
	if _, err := site.Fork(ctx, in.reg, "raw", "raw-fork", "forked"); err != nil {
		t.Fatalf("Fork: %v", err)
	}
	if code, _, body := in.do("GET", "raw-fork.localhost", "/index.html", nil, ""); code != 200 || strings.Contains(body, "hello") {
		t.Fatalf("fork leaked participant state: %d %s", code, body)
	}
}

// A raw import stores what uploading the same files over WebDAV stores:
// the same paths, types, bytes and tags, live and as the authored baseline.
// The import infers and normalizes by itself (it cannot call the engine),
// so this is what holds the two together.
func TestImportRawStoresWhatWebDAVPutStores(t *testing.T) {
	in := newInstance(t, "raw", "dav")
	files := map[string]string{
		"index.html":           "<!DOCTYPE html><html><head><title>T</title></head><body><ul id=items><li>one<li>two</ul><p>a &amp; b &lt; c</body></html>",
		"fragment.html":        "<p id=a>no doctype, no html\n<table><tr><td>x</table>",
		"upper.HTML":           "<!doctype html><HTML><BODY><DIV CLASS=x>caps</DIV></BODY></HTML>",
		"old.htm":              "<p>htm</p>",
		"empty.html":           "",
		"rules.html":           openRules,
		"feed.xml":             "<?xml version=\"1.0\"?>\n<feed><entry id=\"1\"/></feed>\n",
		"img/icon.svg":         "<svg xmlns=\"http://www.w3.org/2000/svg\"><circle r=\"5\"/></svg>",
		"page.xhtml":           "<html xmlns=\"http://www.w3.org/1999/xhtml\"><body><p>x</p></body></html>",
		"assets/style.css":     "ul { list-style: none; }",
		"assets/app.js":        "window.ready = true;",
		"assets/mod.mjs":       "export default 1;",
		"assets/data.json":     "{\"ok\":true}",
		"assets/notes.md":      "# notes",
		"assets/deep/a/b.txt":  "deep",
		"img/logo.png":         "\x89PNG\r\n\x1a\nfake",
		"bin/blob.unknownext":  "\x00\x01\x02",
		"bin/noext":            "no extension",
		"name with space.html": "<p>space</p>",
	}
	src := t.TempDir()
	for rel, body := range files {
		full := filepath.Join(src, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		u := url.URL{Path: "/" + rel}
		if code, _, b := in.do("PUT", "dav-dav.localhost", u.EscapedPath(), nil, body); code != 201 {
			t.Fatalf("PUT %s = %d %s", rel, code, b)
		}
	}
	ctx := context.Background()
	raw, _ := in.reg.Get(ctx, "raw")
	dav, _ := in.reg.Get(ctx, "dav")
	if _, err := site.ImportRaw(ctx, raw, src); err != nil {
		t.Fatalf("ImportRaw: %v", err)
	}
	rawDocs, err := raw.Store.List(ctx, "/", true)
	if err != nil {
		t.Fatal(err)
	}
	davDocs, err := dav.Store.List(ctx, "/", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(rawDocs) != len(files) || len(davDocs) != len(files) {
		t.Fatalf("stored %d by import and %d by WebDAV, want %d", len(rawDocs), len(davDocs), len(files))
	}
	for i, r := range rawDocs {
		d := davDocs[i]
		if r.Path != d.Path || r.ContentType != d.ContentType || r.ETag != d.ETag || r.Size != d.Size ||
			r.BlobSHA != d.BlobSHA || string(r.Body) != string(d.Body) {
			t.Errorf("%s differs:\n import: %s %q etag=%s size=%d blob=%s body=%q\n webdav: %s %q etag=%s size=%d blob=%s body=%q",
				r.Path, r.Path, r.ContentType, r.ETag, r.Size, r.BlobSHA, r.Body, d.Path, d.ContentType, d.ETag, d.Size, d.BlobSHA, d.Body)
		}
	}
	a1, _ := raw.Store.AuthoredDigest(ctx)
	a2, _ := dav.Store.AuthoredDigest(ctx)
	if a1 == "" || a1 != a2 {
		t.Errorf("authored baseline differs: import %s, WebDAV %s", a1, a2)
	}
}
