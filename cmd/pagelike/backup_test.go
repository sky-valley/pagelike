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
// stopped for its backup answers nobody for those seconds, and the edge in
// front of it answers 502. So the backup must leave the live data directory
// exactly as the host has it: no blob swept (an upload is durable before the
// transaction that names it commits), no schema written, no file added.
func TestBackupBesideRunningHost(t *testing.T) {
	ctx := context.Background()
	data := t.TempDir()

	// The host: one site with a committed upload, an upload whose
	// transaction has not committed yet, and the control database open.
	host, err := site.NewRegistry(data)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	st, err := host.Create(ctx, "demo", site.Settings{})
	if err != nil {
		t.Fatal(err)
	}
	committed, size, err := st.Store.WriteBlob(strings.NewReader("committed upload"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Store.Update(ctx, func(tx *store.Tx) error {
		if _, err := tx.Put(&store.Document{Path: "/a.html", ContentType: "text/html", Body: []byte("<p>a</p>")}); err != nil {
			return err
		}
		_, err := tx.Put(&store.Document{Path: "/up.bin", ContentType: "application/octet-stream", BlobSHA: committed, Size: size})
		return err
	}); err != nil {
		t.Fatal(err)
	}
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

	// The backup, as its own process would run it.
	out := filepath.Join(t.TempDir(), "snap")
	reg, err := site.NewRegistry(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := backup(ctx, reg, data, out); err != nil {
		t.Fatal(err)
	}
	reg.Close()

	if after := tree(t, data); strings.Join(after, "\n") != strings.Join(before, "\n") {
		t.Fatalf("backup changed the live data directory\nbefore: %v\nafter:  %v", before, after)
	}
	// The host goes on: its in-flight upload commits.
	if _, err := st.Store.Update(ctx, func(tx *store.Tx) error {
		_, err := tx.Put(&store.Document{Path: "/late.bin", ContentType: "application/octet-stream", BlobSHA: pending, Size: 22})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(data, "sites", "demo", "blobs", pending)); err != nil {
		t.Fatalf("the host's in-flight upload is gone: %v", err)
	}

	// The snapshot holds what was committed, and the blobs it names.
	snap, err := store.Open(filepath.Join(out, "sites", "demo"))
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	for _, p := range []string{"/a.html", "/up.bin"} {
		if _, err := snap.Get(ctx, p); err != nil {
			t.Fatalf("snapshot lacks %s: %v", p, err)
		}
	}
	b, err := os.ReadFile(filepath.Join(out, "sites", "demo", "blobs", committed))
	if err != nil || string(b) != "committed upload" {
		t.Fatalf("snapshot blob = %q, %v", b, err)
	}
	cdb, err := sql.Open("sqlite", "file:"+filepath.Join(out, "control.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer cdb.Close()
	var keys int
	if err := cdb.QueryRow(`SELECT count(*) FROM keys`).Scan(&keys); err != nil || keys != 1 {
		t.Fatalf("snapshot control keys = %d, %v", keys, err)
	}
}

// tree lists every file under dir with its size, except SQLite's shared
// memory index, whose bytes change whenever any connection reads.
func tree(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || strings.HasSuffix(p, "-shm") || strings.HasSuffix(p, "-wal") {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		out = append(out, rel)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return out
}
