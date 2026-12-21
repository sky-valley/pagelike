package main

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/sky-valley/pagelike/internal/control"
	"github.com/sky-valley/pagelike/internal/site"
	"github.com/sky-valley/pagelike/internal/store"
)

// A backup runs beside the serving process, which keeps answering: a host
// stopped for its backup answers nobody for those seconds. So the backup
// must leave the live data directory exactly as the host has it: no blob
// swept (an upload is durable before the transaction that names it
// commits), no schema written, no file of the host's changed or removed.
func TestBackupBesideRunningHost(t *testing.T) {
	ctx := context.Background()
	data := t.TempDir()

	// The host: one site with a committed upload and an upload whose
	// transaction has not committed yet, and the control database.
	host, err := site.NewRegistry(data)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	st, err := host.Create(ctx, "demo", site.Settings{})
	if err != nil {
		t.Fatal(err)
	}
	committed := upload(t, st, "/up.bin", "committed upload")
	put(t, st, &store.Document{Path: "/a.html", ContentType: "text/html", Body: []byte("<p>a</p>")})
	pending, _, err := st.Store.WriteBlob(strings.NewReader("upload still in flight"))
	if err != nil {
		t.Fatal(err)
	}
	ctl, err := control.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer ctl.Close()
	if _, _, err := ctl.CreateKey(ctx, "test", []string{"*"}, 0); err != nil {
		t.Fatal(err)
	}
	before := tree(t, data)

	out := runBackup(t, data)

	if after := tree(t, data); strings.Join(after, "\n") != strings.Join(before, "\n") {
		t.Fatalf("backup changed the live data directory\nbefore: %v\nafter:  %v", before, after)
	}
	// The host goes on: its in-flight upload commits and is readable.
	put(t, st, &store.Document{Path: "/late.bin", ContentType: "application/octet-stream", BlobSHA: pending, Size: 22})
	if f, err := st.Store.OpenBlob(pending); err != nil {
		t.Fatalf("the host's in-flight upload is gone: %v", err)
	} else {
		f.Close()
	}

	// The backup is exactly the committed state: the database, the blobs
	// it names, and nothing SQLite would have to recover on restore.
	want := []string{"control.db", "sites/demo/blobs/" + committed, "sites/demo/site.db"}
	if got := tree(t, out); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("backup holds %v, want %v", got, want)
	}
	if extra, _ := filepath.Glob(filepath.Join(out, "sites", "demo", "site.db-*")); len(extra) > 0 {
		t.Fatalf("backup holds write-ahead files: %v", extra)
	}
	// Restored, it opens as a site with those documents and that upload.
	restored, err := store.Open(filepath.Join(out, "sites", "demo"))
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	for _, p := range []string{"/a.html", "/up.bin"} {
		if _, err := restored.Get(ctx, p); err != nil {
			t.Fatalf("restored site lacks %s: %v", p, err)
		}
	}
	if _, err := restored.Get(ctx, "/late.bin"); err == nil {
		t.Fatal("restored site has a document committed after the backup")
	}
	if b, err := os.ReadFile(filepath.Join(out, "sites", "demo", "blobs", committed)); err != nil || string(b) != "committed upload" {
		t.Fatalf("restored upload = %q, %v", b, err)
	}
	cdb, err := sql.Open("sqlite", "file:"+filepath.Join(out, "control.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer cdb.Close()
	var keys int
	if err := cdb.QueryRow(`SELECT count(*) FROM keys`).Scan(&keys); err != nil || keys != 1 {
		t.Fatalf("restored control keys = %d, %v", keys, err)
	}
}

// What the serving process can be doing to a site as the backup reaches it.
func TestBackupOfSitesInEveryState(t *testing.T) {
	ctx := context.Background()
	data := t.TempDir()
	host, err := site.NewRegistry(data)
	if err != nil {
		t.Fatal(err)
	}
	// Not opened by the host since it started: no write-ahead files yet.
	closed, err := host.Create(ctx, "closed", site.Settings{})
	if err != nil {
		t.Fatal(err)
	}
	kept := upload(t, closed, "/up.bin", "kept")
	// A document whose upload is not on disk (it is unreadable in the
	// site too): the backup says so and still holds everything else.
	damaged, err := host.Create(ctx, "damaged", site.Settings{})
	if err != nil {
		t.Fatal(err)
	}
	lost := upload(t, damaged, "/lost.bin", "lost")
	whole := upload(t, damaged, "/whole.bin", "whole")
	host.Close() // closes every site: the directory is as a stopped host leaves it
	if err := os.Remove(filepath.Join(data, "sites", "damaged", "blobs", lost)); err != nil {
		t.Fatal(err)
	}
	// Being created: its database is there, its tables are not.
	if err := os.MkdirAll(filepath.Join(data, "sites", "creating"), 0o750); err != nil {
		t.Fatal(err)
	}
	bare, err := sql.Open("sqlite", "file:"+filepath.Join(data, "sites", "creating", "site.db")+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bare.Exec(`CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	bare.Close()
	// A leftover directory with no database is no site.
	if err := os.MkdirAll(filepath.Join(data, "sites", "leftover", "blobs"), 0o750); err != nil {
		t.Fatal(err)
	}

	out := runBackup(t, data)

	want := []string{
		"sites/closed/blobs/" + kept, "sites/closed/site.db",
		"sites/creating/site.db",
		"sites/damaged/blobs/" + whole, "sites/damaged/site.db",
	}
	if got := tree(t, out); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("backup holds %v, want %v", got, want)
	}
	// The host opens the site it had not opened, and its upload is there.
	again, err := site.NewRegistry(data)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	st, err := again.Get(ctx, "closed")
	if err != nil {
		t.Fatalf("the host cannot open a site after its backup: %v", err)
	}
	if f, err := st.Store.OpenBlob(kept); err != nil {
		t.Fatal(err)
	} else {
		f.Close()
	}
}

// A host that died left its last writes in the write-ahead log, not yet in
// the database file. The backup holds them, and leaves both files as they
// were: bringing the log into the database is the host's to do, when it
// opens the site again.
func TestBackupOfACrashedSiteHoldsItsLogAndLeavesIt(t *testing.T) {
	ctx := context.Background()
	live := t.TempDir()
	host, err := site.NewRegistry(live)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	st, err := host.Create(ctx, "demo", site.Settings{})
	if err != nil {
		t.Fatal(err)
	}
	sha := upload(t, st, "/up.bin", "written just before the crash")
	// The site as a killed host leaves it: the files as they are mid-run.
	data := t.TempDir()
	dir := filepath.Join(data, "sites", "demo")
	if err := os.MkdirAll(filepath.Join(dir, "blobs"), 0o750); err != nil {
		t.Fatal(err)
	}
	read := func(path string) string {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	for _, name := range []string{"site.db", "site.db-wal", filepath.Join("blobs", sha)} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(read(filepath.Join(live, "sites", "demo", name))), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	db, log := read(filepath.Join(dir, "site.db")), read(filepath.Join(dir, "site.db-wal"))
	if len(log) == 0 {
		t.Fatal("the crashed site has no write-ahead log: this test proves nothing")
	}

	out := runBackup(t, data)

	if read(filepath.Join(dir, "site.db")) != db {
		t.Error("the backup changed the crashed site's database")
	}
	if read(filepath.Join(dir, "site.db-wal")) != log {
		t.Error("the backup changed the crashed site's write-ahead log")
	}
	restored, err := site.NewRegistry(out)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	back, err := restored.Get(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if d, err := back.Store.Get(ctx, "/up.bin"); err != nil || d == nil || d.BlobSHA != sha {
		t.Fatalf("the backup lacks the upload the log held: %v, %v", d, err)
	}
}

// A temporary site is deleted by its host at its hour's end, backup or no
// backup: one that goes between being listed and being copied is left out,
// and the rest of the backup is made.
func TestBackupLeavesOutASiteDeletedMeanwhile(t *testing.T) {
	ctx := context.Background()
	data := t.TempDir()
	host, err := site.NewRegistry(data)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	for _, n := range []string{"gone", "here"} {
		st, err := host.Create(ctx, n, site.Settings{})
		if err != nil {
			t.Fatal(err)
		}
		upload(t, st, "/up.bin", n)
	}
	names, err := host.List()
	if err != nil || len(names) != 2 {
		t.Fatal(names, err)
	}
	if err := host.Delete("gone"); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "snap")
	if err := backupSites(ctx, host, data, out, names); err != nil {
		t.Fatalf("a site deleted after it was listed failed the backup: %v", err)
	}
	got := tree(t, out)
	if len(got) != 2 || !strings.HasPrefix(got[0], "sites/here/blobs/") || got[1] != "sites/here/site.db" {
		t.Fatalf("backup holds %v", got)
	}
	if _, err := os.Stat(filepath.Join(out, "sites", "gone")); !os.IsNotExist(err) {
		t.Fatalf("backup keeps a directory for the deleted site: %v", err)
	}
}

func runBackup(t *testing.T, data string) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "snap")
	reg, err := site.NewRegistry(data)
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	if err := backup(context.Background(), reg, data, out); err != nil {
		t.Fatal(err)
	}
	return out
}

func put(t *testing.T, st *site.Site, d *store.Document) {
	t.Helper()
	if _, err := st.Store.Update(context.Background(), func(tx *store.Tx) error {
		_, err := tx.Put(d)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func upload(t *testing.T, st *site.Site, path, body string) string {
	t.Helper()
	sha, size, err := st.Store.WriteBlob(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	put(t, st, &store.Document{Path: path, ContentType: "application/octet-stream", BlobSHA: sha, Size: size})
	return sha
}

// tree lists every file under dir, except SQLite's write-ahead log and its
// shared-memory index beside a live database, which any reader may create.
func tree(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || strings.HasSuffix(p, "-shm") || strings.HasSuffix(p, "-wal") {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return out
}
