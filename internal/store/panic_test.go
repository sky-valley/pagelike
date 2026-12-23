package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

// A write that panics leaves nothing behind: what it had stored is gone and
// the next write is taken at once. Before, its transaction stayed open with
// the site's write lock until its context was cancelled. A request's is
// cancelled as the request ends; under one that is not, every later write
// to the site waited out the lock and failed.
func TestAWriteThatPanicsIsRolledBack(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	ctx := context.Background()
	put := func(path, body string) func(*Tx) error {
		return func(tx *Tx) error {
			_, err := tx.Put(&Document{Path: path, ContentType: "text/html", Body: []byte(body)})
			return err
		}
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("the panic did not reach the caller")
			}
		}()
		s.Update(ctx, func(tx *Tx) error {
			if err := put("/half.html", "<p>half done</p>")(tx); err != nil {
				return err
			}
			panic("a fault in the middle of a write")
		})
	}()
	done := make(chan error, 1)
	go func() {
		_, err := s.Update(ctx, put("/next.html", "<p>next</p>"))
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the write after a panicked one: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the write after a panicked one is still waiting for the site's write lock")
	}
	if _, err := s.Get(ctx, "/half.html"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("what the panicked write had stored: %v, want it gone", err)
	}
	if _, err := s.Get(ctx, "/next.html"); err != nil {
		t.Fatalf("the next write's document: %v", err)
	}
}
