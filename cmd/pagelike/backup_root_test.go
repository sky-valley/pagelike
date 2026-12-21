//go:build !windows

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/sky-valley/pagelike/internal/site"
)

// A backup job often runs as root over a runtime that does not. Reading a
// database in write-ahead mode makes its -wal and -shm files when they are
// not there (a site its runtime has not opened yet), and root's own would
// shut the runtime out of that site. SQLite gives the files root makes to
// the database's owner; this holds it to that, for the day SQLite changes.
func TestBackupAsRootLeavesTheOwnerItsFiles(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root, to hand the data to another user (CI runs it under sudo)")
	}
	ctx := context.Background()
	data := t.TempDir()
	host, err := site.NewRegistry(data)
	if err != nil {
		t.Fatal(err)
	}
	st, err := host.Create(ctx, "demo", site.Settings{})
	if err != nil {
		t.Fatal(err)
	}
	upload(t, st, "/up.bin", "upload")
	host.Close() // a runtime that has not opened the site: no write-ahead files
	const owner = 12345
	chownAll := func() {
		if err := filepath.Walk(data, func(p string, _ os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			return os.Chown(p, owner, owner)
		}); err != nil {
			t.Fatal(err)
		}
	}
	chownAll()
	if made, _ := filepath.Glob(filepath.Join(data, "sites", "demo", "site.db-*")); len(made) != 0 {
		t.Fatalf("a closed site kept %v", made)
	}

	old := syscall.Umask(0o077) // as a backup job sets it
	out := runBackup(t, data)
	syscall.Umask(old)

	if _, err := os.Stat(filepath.Join(out, "sites", "demo", "site.db")); err != nil {
		t.Fatal(err)
	}
	made, _ := filepath.Glob(filepath.Join(data, "sites", "demo", "site.db-*"))
	if len(made) == 0 {
		t.Log("reading the site made no write-ahead files")
	}
	filepath.Walk(data, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			t.Fatal(err)
		}
		if uid := info.Sys().(*syscall.Stat_t).Uid; uid != owner {
			t.Errorf("%s belongs to uid %d after a backup as root; its runtime (uid %d) cannot open the site", p, uid, owner)
		}
		if strings.Contains(p, "site.db-") && info.Mode().Perm()&0o600 != 0o600 {
			t.Errorf("%s has mode %v: its owner cannot write it", p, info.Mode().Perm())
		}
		return nil
	})
}
