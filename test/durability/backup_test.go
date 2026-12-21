package durability

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestBackupBesideServingLosesNothing backs a site up again and again, as a
// second process, while the server takes appends, uploads, replaced and
// deleted uploads, reads and a live stream. A server stopped for its backup
// answers nobody meanwhile, so the backup has to be safe beside it:
//
//   - no request fails and the stream is never cut;
//   - every acknowledged upload is served afterwards, byte for byte (a
//     backup that opens the site as its server does sweeps uploads whose
//     transaction has not committed yet);
//   - every backup restores to a server that has everything acknowledged
//     before that backup began, every upload whole.
func TestBackupBesideServingLosesNothing(t *testing.T) {
	s := newServer(t)
	defer s.stop()
	s.dav("PUT", "/list.html", "<!DOCTYPE html>\n<html><body>\n<ul id=\"list\"></ul>\n</body></html>\n")

	type ack struct {
		at  time.Time
		sum string
	}
	var (
		mu       sync.Mutex
		items    = map[string]time.Time{} // list item -> when its append was acknowledged
		uploads  = map[string]ack{}       // path written once -> its bytes
		slots    = map[string]string{}    // path written over and over -> its last acknowledged bytes
		failures []string
	)
	fail := func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		if len(failures) < 10 {
			failures = append(failures, fmt.Sprintf(format, args...))
		}
	}
	put := func(path string, body []byte) bool {
		st, _, b, err := s.req("dav-t.localhost", "PUT", path, map[string]string{
			"Authorization": "Bearer " + s.key, "Content-Type": "application/octet-stream"}, string(body))
		if err != nil || st >= 300 {
			fail("PUT %s: %d %v %.80s", path, st, err, b)
			return false
		}
		return true
	}
	sum := func(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

	// One live stream, open from before the first append to after the last backup.
	var streamed atomic.Int64
	streamEnded := make(chan error, 1)
	sr, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d/list.html", s.port), nil)
	sr.Host = "t.localhost"
	sr.Header.Set("Accept", "text/event-stream")
	streamCtx, endStream := context.WithCancel(context.Background())
	defer endStream()
	sresp, err := http.DefaultClient.Do(sr.WithContext(streamCtx))
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		sc := bufio.NewScanner(sresp.Body)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			if strings.HasPrefix(sc.Text(), "id: ") {
				streamed.Add(1)
			}
		}
		streamEnded <- sc.Err()
	}()

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	var next atomic.Int64
	work := func(fn func(n int64, rnd *rand.Rand)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rnd := rand.New(rand.NewSource(next.Add(1)))
			for ctx.Err() == nil {
				fn(next.Add(1), rnd)
			}
		}()
	}
	body := func(rnd *rand.Rand, n int64) []byte {
		b := make([]byte, 32<<10+rnd.Intn(96<<10))
		rnd.Read(b)
		return append(b, fmt.Sprint(n)...)
	}
	for w := 0; w < 4; w++ {
		work(func(n int64, _ *rand.Rand) { // appends
			id := fmt.Sprintf("i-%d", n)
			st, _, b, err := s.public("POST", "/list.html", map[string]string{"Range": "selector=#list"}, `<li id="`+id+`">`+id+`</li>`)
			if err != nil || st != 206 {
				fail("append %s: %d %v %.80s", id, st, err, b)
				return
			}
			mu.Lock()
			items[id] = time.Now()
			mu.Unlock()
		})
		work(func(n int64, rnd *rand.Rand) { // uploads, each to a path of its own
			path, b := fmt.Sprintf("/up/%d.bin", n), body(rnd, n)
			if put(path, b) {
				mu.Lock()
				uploads[path] = ack{time.Now(), sum(b)}
				mu.Unlock()
			}
		})
		slot := fmt.Sprintf("/slot-%d.bin", w)
		work(func(n int64, rnd *rand.Rand) { // one upload replaced over and over
			b := body(rnd, n)
			if put(slot, b) {
				mu.Lock()
				slots[slot] = sum(b)
				mu.Unlock()
			}
		})
	}
	// The same bytes uploaded, deleted and uploaded again: their blob is
	// named by no row half the time.
	same := bytes.Repeat([]byte("same bytes "), 4096)
	work(func(int64, *rand.Rand) {
		if put("/same.bin", same) {
			if st, _, b, err := s.req("dav-t.localhost", "DELETE", "/same.bin", map[string]string{"Authorization": "Bearer " + s.key}, ""); err != nil || st >= 300 {
				fail("DELETE /same.bin: %d %v %.80s", st, err, b)
			}
		}
	})
	work(func(int64, *rand.Rand) { // reads
		if st, _, _, err := s.public("GET", "/list.html", nil, ""); err != nil || st != 200 {
			fail("GET /list.html: %d %v", st, err)
		}
		time.Sleep(2 * time.Millisecond)
	})
	// The backups, each a process of its own, back to back.
	type snapshot struct {
		dir   string
		began time.Time
	}
	var snaps []snapshot
	time.Sleep(300 * time.Millisecond)
	for began := time.Now(); len(snaps) < 8 || time.Since(began) < 4*time.Second; {
		snap := snapshot{dir: filepath.Join(t.TempDir(), "snap"), began: time.Now()}
		out, err := exec.Command(bin, "backup", "--data", s.data, "--out", snap.dir).CombinedOutput()
		if err != nil {
			fail("backup %d: %v\n%s", len(snaps), err, out)
			break
		}
		if strings.Contains(string(out), "not on disk") {
			fail("backup %d names a blob it could not copy:\n%s", len(snaps), out)
		}
		snaps = append(snaps, snap)
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	wg.Wait()
	// The stream opened before the first backup carried every append.
	for deadline := time.Now().Add(5 * time.Second); streamed.Load() < int64(len(items)) && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	select {
	case err := <-streamEnded:
		t.Errorf("the live stream ended while backups ran: %v", err)
	default:
	}
	if got := streamed.Load(); got != int64(len(items)) {
		t.Errorf("the live stream carried %d events for %d acknowledged appends", got, len(items))
	}
	endStream()
	for _, f := range failures {
		t.Errorf("while backups ran: %s", f)
	}
	t.Logf("%d backups beside %d appends, %d uploads, %d stream events", len(snaps), len(items), len(uploads), streamed.Load())

	// What the server holds, and what each backup restores to.
	holds := func(srv *server, what string, before time.Time) {
		t.Helper()
		st, _, list, err := srv.public("GET", "/list.html", nil, "")
		if err != nil || st != 200 {
			t.Fatalf("%s: GET /list.html: %d %v", what, st, err)
		}
		present := map[string]bool{}
		for _, m := range itemRE.FindAllStringSubmatch(list, -1) {
			if present[m[1]] {
				t.Errorf("%s: %s is in the list twice", what, m[1])
			}
			present[m[1]] = true
			if _, sent := items[m[1]]; !sent && before.IsZero() {
				t.Errorf("%s: %s is in the list and was never acknowledged", what, m[1])
			}
		}
		lost := 0
		for id, at := range items {
			if (before.IsZero() || at.Before(before)) && !present[id] {
				lost++
			}
		}
		if lost > 0 {
			t.Errorf("%s: %d acknowledged appends are missing", what, lost)
		}
		lost = 0
		for path, a := range uploads {
			if !before.IsZero() && !a.at.Before(before) {
				continue
			}
			st, _, b, err := srv.public("GET", path, nil, "")
			if err != nil || st != 200 || sum([]byte(b)) != a.sum {
				if lost++; lost <= 3 {
					t.Errorf("%s: acknowledged upload %s: status %d, %v, %d bytes", what, path, st, err, len(b))
				}
			}
		}
		if lost > 3 {
			t.Errorf("%s: %d acknowledged uploads are missing or damaged in all", what, lost)
		}
	}
	holds(s, "the server", time.Time{})
	for slot, want := range slots {
		st, _, b, err := s.public("GET", slot, nil, "")
		if err != nil || st != 200 || sum([]byte(b)) != want {
			t.Errorf("the server: %s is not its last acknowledged upload: status %d, %v", slot, st, err)
		}
	}
	for i, snap := range snaps {
		what := fmt.Sprintf("backup %d", i)
		// As it was written: the database, the blobs it names and no more.
		if extra, _ := filepath.Glob(filepath.Join(snap.dir, "sites", "t", "site.db-*")); len(extra) > 0 {
			t.Errorf("%s holds write-ahead files: %v", what, extra)
		}
		blobs, err := os.ReadDir(filepath.Join(snap.dir, "sites", "t", "blobs"))
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		for _, e := range blobs {
			b, err := os.ReadFile(filepath.Join(snap.dir, "sites", "t", "blobs", e.Name()))
			if err != nil || sum(b) != e.Name() {
				t.Errorf("%s: blob %s is not the bytes it is named for (%v)", what, e.Name(), err)
			}
		}
		// Restored: a server started on it serves everything acknowledged
		// before the backup began. Every slot it serves is whole: a blob
		// read while it was being replaced would not be.
		restored := &server{t: t, data: snap.dir, port: freePort(t)}
		restored.start()
		holds(restored, what, snap.began)
		for slot := range slots {
			if st, _, _, err := restored.public("GET", slot, nil, ""); err != nil || (st != 200 && st != 404) {
				t.Errorf("%s: %s: status %d, %v", what, slot, st, err)
			}
		}
		restored.stop()
	}
}
