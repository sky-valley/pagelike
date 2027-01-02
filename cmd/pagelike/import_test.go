package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/sky-valley/pagelike/internal/site"
)

func TestCLIImportRawAndCreate(t *testing.T) {
	data := t.TempDir()
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "index.html"), []byte("<!DOCTYPE html><html><body><h1>Hi</h1></body></html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "assets", "site.css"), []byte("h1 { margin: 0; }"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := cmdPortable("import", []string{"--data", data, "--site", "demo", "--in", src, "--raw", "--create"}); err != nil {
		t.Fatalf("import --raw --create: %v", err)
	}

	reg, err := openRegistry(data)
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	st, err := reg.Get(context.Background(), "demo")
	if err != nil {
		t.Fatalf("site not created: %v", err)
	}
	doc, err := st.Store.Get(context.Background(), "/index.html")
	if err != nil || doc.ContentType != "text/html" {
		t.Fatalf("index.html = %+v, %v", doc, err)
	}
	css, err := st.Store.Get(context.Background(), "/assets/site.css")
	if err != nil || css.ContentType != "text/css" || !css.IsBlob() {
		t.Fatalf("assets/site.css = %+v, %v", css, err)
	}
}

func TestCLIImportRawCreateCleansUpOnError(t *testing.T) {
	data := t.TempDir()
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("nope"), 0o644); err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	if err := os.Symlink(secret, filepath.Join(src, "bad.txt")); err != nil {
		t.Fatal(err)
	}

	if err := cmdPortable("import", []string{"--data", data, "--site", "badsite", "--in", src, "--raw", "--create"}); err == nil {
		t.Fatal("expected symlink error")
	}

	reg, err := openRegistry(data)
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	if reg.Exists("badsite") {
		t.Fatal("failed --create import should not leave an empty site behind")
	}
}

func TestCLIImportManifestBackwardsCompatible(t *testing.T) {
	data := t.TempDir()
	rawSrc := t.TempDir()
	if err := os.WriteFile(filepath.Join(rawSrc, "index.html"), []byte("<!DOCTYPE html><html><body>hello</body></html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Without --raw, a raw directory without pagelike-export.json still fails.
	if err := cmdPortable("import", []string{"--data", data, "--site", "nope", "--in", rawSrc, "--create"}); err == nil {
		t.Fatal("expected manifest error without --raw")
	}

	// Seed a site, export it, and import via manifest (without --raw).
	if err := cmdPortable("import", []string{"--data", data, "--site", "src", "--in", rawSrc, "--raw", "--create"}); err != nil {
		t.Fatal(err)
	}
	exportDir := t.TempDir()
	if err := cmdPortable("export", []string{"--data", data, "--site", "src", "--out", exportDir}); err != nil {
		t.Fatal(err)
	}
	if err := cmdPortable("import", []string{"--data", data, "--site", "dst", "--in", exportDir, "--create"}); err != nil {
		t.Fatalf("manifest import failed: %v", err)
	}

	reg, err := openRegistry(data)
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	st, err := reg.Get(context.Background(), "dst")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Store.Get(context.Background(), "/index.html"); err != nil {
		t.Fatalf("manifest-imported /index.html missing: %v", err)
	}
	if _, err := site.Export(context.Background(), st, t.TempDir(), "authored"); err != nil {
		t.Fatalf("re-export after manifest import failed: %v", err)
	}
}
