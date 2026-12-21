package store

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func sweepSite(t *testing.T) (*Site, func(body string) string, func(path, sha string), func(sha string) bool) {
	t.Helper()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	write := func(body string) string {
		t.Helper()
		sha, _, err := s.WriteBlob(strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		return sha
	}
	name := func(path, sha string) {
		t.Helper()
		if _, err := s.Update(context.Background(), func(tx *Tx) error {
			_, err := tx.Put(&Document{Path: path, ContentType: "application/octet-stream", BlobSHA: sha, Size: 1})
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	exists := func(sha string) bool {
		_, err := os.Stat(filepath.Join(s.Dir(), "blobs", sha))
		return err == nil
	}
	return s, write, name, exists
}

// The serving process removes an upload only once no row has named it for
// the age given, counted from the sweep that first found it so. Before,
// only opening a site swept, so a host that is never restarted kept every
// replaced upload for good.
func TestSweepStaleBlobsWaitsOutTheAge(t *testing.T) {
	ctx := context.Background()
	s, write, name, exists := sweepSite(t)
	replaced, named := write("replaced"), write("named")
	name("/up.bin", replaced)
	name("/up.bin", named) // nothing names the first upload now
	inFlight := write("written, its transaction not yet committed")
	// A file's own time decides nothing: these look a day old.
	old := time.Now().Add(-24 * time.Hour)
	for _, sha := range []string{replaced, named, inFlight} {
		if err := os.Chtimes(filepath.Join(s.Dir(), "blobs", sha), old, old); err != nil {
			t.Fatal(err)
		}
	}
	tmp, err := os.CreateTemp(filepath.Join(s.Dir(), "blobs"), ".upload-*")
	if err != nil {
		t.Fatal(err)
	}
	tmp.Close()

	for round := 1; round <= 3; round++ {
		if err := s.SweepStaleBlobs(ctx, time.Hour); err != nil {
			t.Fatal(err)
		}
		if !exists(replaced) || !exists(named) || !exists(inFlight) {
			t.Fatalf("sweep %d removed a blob before an hour unnamed: replaced=%v named=%v in flight=%v",
				round, exists(replaced), exists(named), exists(inFlight))
		}
	}
	name("/late.bin", inFlight) // the slow upload commits

	// The age has passed for what the sweeps above found unnamed.
	if err := s.SweepStaleBlobs(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if exists(replaced) {
		t.Fatal("kept a blob no row has named for the whole age")
	}
	if !exists(named) || !exists(inFlight) {
		t.Fatalf("removed a blob a document names: named=%v late=%v", exists(named), exists(inFlight))
	}
	if _, err := os.Stat(tmp.Name()); err != nil {
		t.Fatalf("removed an upload still being written: %v", err)
	}
}

// The same bytes uploaded again while their old blob waits to be swept:
// the wait starts over, so the new upload is there when its transaction
// commits, however long the old blob had been unnamed.
func TestSweepStaleBlobsStartsOverWhenABlobIsWrittenAgain(t *testing.T) {
	ctx := context.Background()
	s, write, name, exists := sweepSite(t)
	sha := write("same bytes")
	if err := s.SweepStaleBlobs(ctx, 0); err != nil { // found unnamed
		t.Fatal(err)
	}
	if again := write("same bytes"); again != sha {
		t.Fatal("same bytes, another blob")
	}
	if err := s.SweepStaleBlobs(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if !exists(sha) {
		t.Fatal("removed an upload between its write and its transaction")
	}
	name("/up.bin", sha)
	for i := 0; i < 2; i++ {
		if err := s.SweepStaleBlobs(ctx, 0); err != nil {
			t.Fatal(err)
		}
	}
	if !exists(sha) {
		t.Fatal("removed a blob a document names")
	}
}

// The moment that matters: the sweep has chosen a stale blob, and the same
// bytes are uploaded before it removes the file. The write waits for the
// removal and then puts the blob back; it is never removed after it.
func TestSweepStaleBlobsNeverRemovesWhatWasJustWritten(t *testing.T) {
	ctx := context.Background()
	s, write, name, exists := sweepSite(t)
	sha := write("same bytes")
	if err := s.SweepStaleBlobs(ctx, 0); err != nil { // found unnamed
		t.Fatal(err)
	}
	written := make(chan struct{})
	chosen := false
	beforeStaleRemove = func(string) {
		chosen = true
		go func() {
			defer close(written)
			s.WriteBlob(strings.NewReader("same bytes"))
		}()
		// Long enough for the write to finish, were nothing holding it.
		select {
		case <-written:
		case <-time.After(200 * time.Millisecond):
		}
	}
	defer func() { beforeStaleRemove = nil }()
	if err := s.SweepStaleBlobs(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if !chosen {
		t.Fatal("the sweep did not choose the stale blob on its second sighting")
	}
	<-written
	if !exists(sha) {
		t.Fatal("the sweep removed an upload written after it chose to remove the old blob")
	}
	name("/up.bin", sha)
}
