//go:build go1.25

// synctest only runs with the timer semantics of Go 1.23 and later, and the
// go line of go.mod selects older ones.
//
//go:debug asynctimerchan=0

package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"testing/synctest"
)

// TestLockInBubbles checks that a cancelled lock call leaves no goroutine or
// channel behind for the next one, in another synctest bubble.
func TestLockInBubbles(t *testing.T) {
	if !systemHasInterruptibleLocks {
		t.Skip("locks on this system cannot be interrupted")
	}

	locks := makeLockfiles(t, filepath.Join(t.TempDir(), "barney-ci-go-store-lock-bubbles"), 2)

	f1 := <-locks
	if f1 == nil {
		t.FailNow()
	}
	defer f1.Close()

	f2 := <-locks
	if f2 == nil {
		t.FailNow()
	}
	defer f2.Close()

	if err := Lock(context.Background(), f1); err != nil {
		t.Fatal(err)
	}
	defer Unlock(f1)

	for i := 0; i < 2; i++ {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			f := &cancelOnBlock{File: f2, cancel: cancel, cancels: make(chan context.CancelFunc)}
			defer close(f.cancels)
			go func() {
				for cancel := range f.cancels {
					cancel()
				}
			}()

			if err := interruptibleLock(ctx, f, lockExcl|lockBlock); !errors.Is(err, context.Canceled) {
				t.Fatalf("Lock returned %v instead of %v", err, context.Canceled)
			}
		})
	}
}
