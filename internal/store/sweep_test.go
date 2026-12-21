package store

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A blob no row names is swept by the running host once it is old enough
// that no upload can still be on its way to the transaction naming it.
// Before, only opening a site swept, so a host that is never restarted kept
// every replaced upload for good.
func TestSweepStaleBlobs(t *testing.T) {
	ctx := context.Background()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	write := func(body string) string {
		sha, _, err := s.WriteBlob(strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		return sha
	}
	put := func(sha string) {
		if _, err := s.Update(ctx, func(tx *Tx) error {
			_, err := tx.Put(&Document{Path: "/up.bin", ContentType: "application/octet-stream", BlobSHA: sha, Size: 1})
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	replaced, named := write("replaced"), write("named")
	put(replaced)
	put(named) // the upload replaced is now named by nothing
	old := time.Now().Add(-2 * time.Hour)
	for _, sha := range []string{replaced, named} {
		if err := os.Chtimes(filepath.Join(s.Dir(), "blobs", sha), old, old); err != nil {
			t.Fatal(err)
		}
	}
	inFlight := write("in flight")
	if err := s.SweepBlobs(ctx, time.Hour); err != nil {
		t.Fatal(err)
	}
	exists := func(sha string) bool {
		_, err := os.Stat(filepath.Join(s.Dir(), "blobs", sha))
		return err == nil
	}
	if !exists(named) {
		t.Fatal("swept a blob a document names")
	}
	if !exists(inFlight) {
		t.Fatal("swept an upload younger than the age given")
	}
	if exists(replaced) {
		t.Fatal("kept an old blob no document names")
	}
}
