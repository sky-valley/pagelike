package site

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func mustWriteFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func newEmptySite(t *testing.T, name string) (*Registry, *Site) {
	t.Helper()
	reg, err := NewRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reg.Close)
	s, err := reg.Create(context.Background(), name, Settings{})
	if err != nil {
		t.Fatal(err)
	}
	return reg, s
}

func TestImportRawFilesNestedDirsAndTypes(t *testing.T) {
	ctx := context.Background()
	_, s := newEmptySite(t, "rawsite")

	src := t.TempDir()
	pngBytes := []byte("\x89PNG\r\n\x1a\nrawpng")
	svgBytes := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><circle r="5"/></svg>`)
	mustWriteFile(t, filepath.Join(src, "index.html"), []byte("<!DOCTYPE html><html><body><h1>Hello</h1></body></html>"))
	mustWriteFile(t, filepath.Join(src, "about.htm"), []byte("<p id=about>About</p>"))
	mustWriteFile(t, filepath.Join(src, "assets", "style.css"), []byte("body { color: navy; }"))
	mustWriteFile(t, filepath.Join(src, "assets", "app.js"), []byte("console.log('hi');"))
	mustWriteFile(t, filepath.Join(src, "assets", "data.json"), []byte(`{"ok":true}`))
	mustWriteFile(t, filepath.Join(src, "assets", "img", "icon.svg"), svgBytes)
	mustWriteFile(t, filepath.Join(src, "assets", "img", "logo.png"), pngBytes)
	mustWriteFile(t, filepath.Join(src, "assets", "raw.unknownext"), []byte{0, 1, 2, 3})
	if err := os.MkdirAll(filepath.Join(src, "uploads"), 0o755); err != nil {
		t.Fatal(err)
	}

	m, err := ImportRaw(ctx, s, src)
	if err != nil {
		t.Fatalf("ImportRaw: %v", err)
	}

	// Deterministic sorted order.
	wantPaths := []string{
		"/about.htm",
		"/assets/app.js",
		"/assets/data.json",
		"/assets/img/icon.svg",
		"/assets/img/logo.png",
		"/assets/raw.unknownext",
		"/assets/style.css",
		"/index.html",
	}
	var gotPaths []string
	for _, d := range m.Documents {
		gotPaths = append(gotPaths, d.Path)
	}
	if !reflect.DeepEqual(gotPaths, wantPaths) {
		t.Fatalf("document paths = %v, want %v", gotPaths, wantPaths)
	}
	if !reflect.DeepEqual(m.Dirs, []string{"/uploads/"}) {
		t.Fatalf("empty dirs = %v, want [/uploads/]", m.Dirs)
	}
	if m.Version == "" {
		t.Fatal("expected non-empty authored version digest")
	}

	// Verify content types and markup-vs-blob storage.
	wantTypes := map[string]struct {
		ct     string
		isBlob bool
	}{
		"/index.html":            {"text/html", false},
		"/about.htm":             {"text/html", false},
		"/assets/style.css":      {"text/css", true},
		"/assets/app.js":         {"text/javascript", true},
		"/assets/data.json":      {"application/json", true},
		"/assets/img/icon.svg":   {"image/svg+xml", false},
		"/assets/img/logo.png":   {"image/png", true},
		"/assets/raw.unknownext": {"application/octet-stream", true},
	}
	for p, want := range wantTypes {
		doc, err := s.Store.Get(ctx, p)
		if err != nil {
			t.Fatalf("Get(%s): %v", p, err)
		}
		if doc.ContentType != want.ct {
			t.Errorf("%s content-type = %q, want %q", p, doc.ContentType, want.ct)
		}
		if doc.IsBlob() != want.isBlob {
			t.Errorf("%s IsBlob = %v, want %v", p, doc.IsBlob(), want.isBlob)
		}
	}

	// Verify HTML went through internal/dom (PageLove's canonical stored form).
	about, err := s.Store.Get(ctx, "/about.htm")
	if err != nil {
		t.Fatal(err)
	}
	if string(about.Body) != `<p id="about">About</p>` {
		t.Fatalf("expected DOM-normalized HTML for /about.htm, got %q", string(about.Body))
	}

	// Verify SVG (XML family) preserved byte-exact as markup.
	svg, err := s.Store.Get(ctx, "/assets/img/icon.svg")
	if err != nil {
		t.Fatal(err)
	}
	if string(svg.Body) != string(svgBytes) {
		t.Fatalf("svg body = %q, want %q", svg.Body, svgBytes)
	}

	// Verify blob bytes are exact.
	pngDoc, err := s.Store.Get(ctx, "/assets/img/logo.png")
	if err != nil {
		t.Fatal(err)
	}
	f, err := s.Store.OpenBlob(pngDoc.BlobSHA)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gotPNG, err := io.ReadAll(f)
	if err != nil || string(gotPNG) != string(pngBytes) {
		t.Fatalf("png blob = %q (%v), want %q", gotPNG, err, pngBytes)
	}

	// Verify authored baseline matches live documents.
	authored, err := s.Store.Authored(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(authored) != len(wantPaths) {
		t.Fatalf("authored count = %d, want %d", len(authored), len(wantPaths))
	}

	// Verify empty directory exists.
	if ok, err := s.Store.DirExists(ctx, "/uploads/"); err != nil || !ok {
		t.Fatalf("DirExists(/uploads/) = %v, %v", ok, err)
	}
}

func TestImportRawSkipsDotfilesAndGit(t *testing.T) {
	ctx := context.Background()
	_, s := newEmptySite(t, "dotcheck")

	// Also test importing from a dot-prefixed root directory (and via relative ".").
	parent := t.TempDir()
	src := filepath.Join(parent, ".my-site-dir")
	mustWriteFile(t, filepath.Join(src, "index.html"), []byte("<!DOCTYPE html><html><body>ok</body></html>"))
	mustWriteFile(t, filepath.Join(src, ".DS_Store"), []byte("junk"))
	mustWriteFile(t, filepath.Join(src, ".env"), []byte("SECRET=1"))
	mustWriteFile(t, filepath.Join(src, ".git", "config"), []byte("[core]"))
	mustWriteFile(t, filepath.Join(src, ".git", "HEAD"), []byte("ref: refs/heads/main"))
	mustWriteFile(t, filepath.Join(src, ".pagelove", "internal.html"), []byte("<p>no</p>"))
	mustWriteFile(t, filepath.Join(src, "sub", ".hidden.css"), []byte("body{}"))
	mustWriteFile(t, filepath.Join(src, "sub", ".nested", "x.html"), []byte("<p>no</p>"))
	mustWriteFile(t, filepath.Join(src, "sub", "page.html"), []byte("<p>yes</p>"))

	t.Chdir(src)
	m, err := ImportRaw(ctx, s, ".")
	if err != nil {
		t.Fatalf("ImportRaw(.): %v", err)
	}
	want := []string{"/index.html", "/sub/page.html"}
	var got []string
	for _, d := range m.Documents {
		got = append(got, d.Path)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("imported = %v, want %v", got, want)
	}
}

func TestImportRawRejectsSymlinks(t *testing.T) {
	ctx := context.Background()

	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	mustWriteFile(t, secret, []byte("top-secret"))

	t.Run("file symlink", func(t *testing.T) {
		_, s := newEmptySite(t, "symfile")
		src := t.TempDir()
		mustWriteFile(t, filepath.Join(src, "index.html"), []byte("<p>hi</p>"))
		if err := os.Symlink(secret, filepath.Join(src, "leak.txt")); err != nil {
			t.Fatal(err)
		}
		if _, err := ImportRaw(ctx, s, src); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink error, got %v", err)
		}
		// Site must remain completely empty on error.
		docs, err := s.Store.List(ctx, "/", false)
		if err != nil || len(docs) != 0 {
			t.Fatalf("expected empty site after rejected import, got %d docs (%v)", len(docs), err)
		}
	})

	t.Run("dir symlink", func(t *testing.T) {
		_, s := newEmptySite(t, "symdir")
		src := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(src, "escape")); err != nil {
			t.Fatal(err)
		}
		if _, err := ImportRaw(ctx, s, src); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink error, got %v", err)
		}
	})
}

func TestImportRawRejectsNonEmptySiteAndNonDir(t *testing.T) {
	ctx := context.Background()
	_, s := newEmptySite(t, "nonempty")

	src := t.TempDir()
	filePath := filepath.Join(src, "index.html")
	mustWriteFile(t, filePath, []byte("<p>first</p>"))

	// Passing a file instead of a directory must fail.
	if _, err := ImportRaw(ctx, s, filePath); err == nil {
		t.Fatal("expected error when importing a regular file")
	}

	// First import succeeds.
	if _, err := ImportRaw(ctx, s, src); err != nil {
		t.Fatal(err)
	}

	// Second import into non-empty site must fail.
	if _, err := ImportRaw(ctx, s, src); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("expected not-empty error, got %v", err)
	}
}

func TestImportRawEnforcesMaxBodyBytes(t *testing.T) {
	ctx := context.Background()
	_, s := newEmptySite(t, "sizelimit")
	if err := s.UpdateSettings(ctx, func(cur *Settings) { cur.MaxBodyBytes = 10 }); err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	mustWriteFile(t, filepath.Join(src, "big.txt"), []byte("0123456789abcdef"))

	if _, err := ImportRaw(ctx, s, src); err == nil || !strings.Contains(err.Error(), "max body size") {
		t.Fatalf("expected max body size error, got %v", err)
	}
}

// The directory named on the command line may itself be a symbolic link (a
// `current` link to a build, macOS's /tmp): it is the person's own choice of
// source, and what it points at is imported. Read as a link it has no
// children, and the import reported success with nothing in the site.
func TestImportRawFollowsALinkedSourceDirectory(t *testing.T) {
	ctx := context.Background()
	_, s := newEmptySite(t, "linked")
	real := t.TempDir()
	mustWriteFile(t, filepath.Join(real, "index.html"), []byte("<p>hi</p>"))
	mustWriteFile(t, filepath.Join(real, "assets", "app.js"), []byte("1"))
	link := filepath.Join(t.TempDir(), "site")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	m, err := ImportRaw(ctx, s, link)
	if err != nil {
		t.Fatal(err)
	}
	docs, err := s.Store.List(ctx, "/", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Documents) != 2 || len(docs) != 2 {
		t.Fatalf("imported %d documents (%d stored) through a linked source directory, want 2", len(m.Documents), len(docs))
	}
}

func TestImportRawClosesKnockMode(t *testing.T) {
	ctx := context.Background()
	_, s := newEmptySite(t, "raw-closed")
	if err := s.UpdateSettings(ctx, func(cur *Settings) { cur.AgentAuth.KnockMode = "open" }); err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	mustWriteFile(t, filepath.Join(src, "index.html"), []byte("<p>hi</p>"))
	if _, err := ImportRaw(ctx, s, src); err != nil {
		t.Fatalf("ImportRaw: %v", err)
	}
	if got := s.Settings().AgentAuth.KnockMode; got != "closed" {
		t.Fatalf("KnockMode = %q after ImportRaw, want closed", got)
	}
}
