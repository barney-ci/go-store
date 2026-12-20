// Copyright 2023 Arista Networks, Inc. All rights reserved.
//
// Use of this source code is governed by the MIT license that can be found
// in the LICENSE file.
//

package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func makeLockfiles(tb testing.TB, path string, n int) chan *os.File {
	tb.Helper()

	locks := make(chan *os.File, 32)
	go func() {
		for i := 0; i < n; i++ {
			f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0777)
			if err != nil {
				tb.Error(err)
			}
			locks <- f
		}
	}()
	return locks
}

func TestLock(t *testing.T) {

	t.Run("Lock", func(t *testing.T) {
		t.Parallel()

		locks := makeLockfiles(t, filepath.Join(t.TempDir(), "barney-ci-go-store-lock-test-1"), 2)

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

		// Write-locking a second fd of a file that was exclusive-locked should block
		if err := Lock(context.Background(), f1); err != nil {
			t.Fatal(err)
		}
		if err := TryLock(f2); err == nil {
			t.Fatalf("TryLock succeeded on an acquired lock")
		}
		if err := Unlock(f1); err != nil {
			t.Fatal(err)
		}
		if err := TryLock(f2); err != nil {
			t.Fatal(err)
		}
		if err := Unlock(f2); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("RLock", func(t *testing.T) {
		t.Parallel()

		locks := makeLockfiles(t, filepath.Join(t.TempDir(), "barney-ci-go-store-rlock-test"), 2)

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

		// Read-locking multiple fds of the same file should not block
		if err := TryRLock(f1); err != nil {
			t.Fatal(err)
		}
		if err := TryRLock(f2); err != nil {
			t.Fatal(err)
		}

		// Promoting a shared lock to an exclusive lock when another shared lock is held should block
		if err := TryLock(f2); !errors.Is(err, ErrWouldBlock) {
			t.Fatalf("TryRLock failed with error other than ErrWouldBlock: %T %v", err, err)
		}

		// Promoting a shared lock when only one fd holds it should work
		if err := Unlock(f1); err != nil {
			t.Fatal(err)
		}
		if err := TryLock(f2); err != nil {
			t.Fatal(err)
		}
		if err := TryLock(f1); !errors.Is(err, ErrWouldBlock) {
			t.Fatalf("TryRLock failed with error other than ErrWouldBlock: %T %v", err, err)
		}

		// Demoting an exclusive lock to a shared lock should work
		if err := TryRLock(f2); err != nil {
			t.Fatal(err)
		}
		if err := TryRLock(f1); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("Context", func(t *testing.T) {
		t.Parallel()

		locks := makeLockfiles(t, filepath.Join(t.TempDir(), "barney-ci-go-store-lock-test-2"), 2)

		f1 := <-locks
		if f1 == nil {
			t.FailNow()
		}
		defer f1.Close()

		if err := Lock(context.Background(), f1); err != nil {
			t.Fatal(err)
		}

		ctx, stop := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer stop()

		done := make(chan struct{})

		go func() {
			f := <-locks
			if f == nil {
				close(done)
				return
			}
			defer f.Close()
			defer close(done)

			if err := Lock(ctx, f); err != nil && !errors.Is(err, ctx.Err()) {
				t.Error(err)
			}
		}()
		defer func() {
			<-done
		}()

		deadlock, stop := context.WithTimeout(context.Background(), 1000*time.Millisecond)
		defer stop()

		select {
		case <-ctx.Done():
			select {
			case <-done:
				// OK
			case <-deadlock.Done():
				select {
				case <-done:
					// Also OK
				default:
					t.Fatalf("Lock did not get canceled")
				}
			}
		case <-done:
			select {
			case <-ctx.Done():
				// OK
			default:
				t.Fatalf("Lock did not block")
			}
		}
	})

	t.Run("ContextRace", func(t *testing.T) {
		t.Parallel()

		locks := makeLockfiles(t, filepath.Join(t.TempDir(), "barney-ci-go-store-lock-test-3"), 2)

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

		// Cancel the context at different points around the start of the
		// blocking lock. Some of these cancels land before the thread has
		// entered the lock call, and none of them should get lost.
		for i := 0; i < 1000; i++ {
			ctx, cancel := context.WithCancel(context.Background())
			go func(n int) {
				for j := 0; j < n; j++ {
					runtime.Gosched()
				}
				cancel()
			}(i % 50)

			if err := Lock(ctx, f2); !errors.Is(err, context.Canceled) {
				t.Fatalf("Lock returned %v instead of %v", err, context.Canceled)
			}
		}
	})
}

// cancelOnBlock cancels ctx from another goroutine on the call to Fd right
// before the first blocking lock call. The cancel then races that call.
type cancelOnBlock struct {
	*os.File
	calls   int
	cancel  context.CancelFunc
	cancels chan context.CancelFunc
}

// blockingFd is the call to Fd for the first blocking lock call. On Windows,
// preLock calls Fd once more, to unlock.
func blockingFd() int {
	if runtime.GOOS == "windows" {
		return 3
	}
	return 2
}

func (f *cancelOnBlock) Fd() uintptr {
	f.calls++
	if f.calls == blockingFd() {
		f.cancels <- f.cancel
	}
	return f.File.Fd()
}

func TestLockAllocs(t *testing.T) {

	locks := makeLockfiles(t, filepath.Join(t.TempDir(), "barney-ci-go-store-lock-allocs"), 2)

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

	lockUnlock := func(ctx context.Context) {
		if err := Lock(ctx, f1); err != nil {
			t.Fatal(err)
		}
		if err := Unlock(f1); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("Background", func(t *testing.T) {
		ctx := context.Background()
		if n := testing.AllocsPerRun(1000, func() { lockUnlock(ctx) }); n != 0 {
			t.Fatalf("Lock allocated %v times per call", n)
		}
	})

	t.Run("Uncontended", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if n := testing.AllocsPerRun(1000, func() { lockUnlock(ctx) }); n != 0 {
			t.Fatalf("Lock allocated %v times per call", n)
		}
	})

	t.Run("Contended", func(t *testing.T) {
		if !systemHasInterruptibleLocks {
			t.Skip("locks on this system cannot be interrupted")
		}

		if err := Lock(context.Background(), f1); err != nil {
			t.Fatal(err)
		}
		defer Unlock(f1)

		// Done allocates its channel on the first call. We call it on every
		// ctx before measuring, and make one more ctx for AllocsPerRun's
		// warm-up call. We call interruptibleLock, because Lock wraps
		// ctx.Err in an *os.PathError, which allocates.
		//
		// Note that AllocsPerRun rounds down to whole allocations per run.
		// So an allocation the runtime makes in a few of the runs doesn't
		// show.
		const runs = 1000
		type cancelCtx struct {
			ctx    context.Context
			cancel context.CancelFunc
		}
		ctxs := make([]cancelCtx, runs+1)
		for i := range ctxs {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ctx.Done()
			ctxs[i] = cancelCtx{ctx, cancel}
		}

		f := &cancelOnBlock{File: f2, cancels: make(chan context.CancelFunc)}
		defer close(f.cancels)
		go func() {
			for cancel := range f.cancels {
				cancel()
			}
		}()

		var i int
		n := testing.AllocsPerRun(runs, func() {
			f.calls = 0
			f.cancel = ctxs[i].cancel
			err := interruptibleLock(ctxs[i].ctx, f, lockExcl|lockBlock)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Lock returned %v instead of %v", err, context.Canceled)
			}
			if f.calls < blockingFd() {
				t.Fatalf("Lock did not block")
			}
			i++
		})
		if n != 0 {
			t.Fatalf("Lock allocated %v times per call", n)
		}
	})
}

func BenchmarkLock(b *testing.B) {

	var lockpath = filepath.Join(b.TempDir(), "barney-ci-go-store-lock-bench")

	b.Run("Sequential", func(b *testing.B) {
		var count int

		locks := makeLockfiles(b, lockpath, b.N)
		ctx := context.Background()
		b.ResetTimer()

		for i := 0; i < b.N; i++ {
			f := <-locks
			if f == nil {
				b.FailNow()
			}
			Lock(ctx, f)
			count++
			f.Close()
		}

		b.StopTimer()
		if count != b.N {
			b.Fatalf("expected %d increments, got %d", b.N, count)
		}
	})

	b.Run("Parallel", func(b *testing.B) {
		var count int

		locks := makeLockfiles(b, lockpath, b.N)
		ctx := context.Background()
		b.ResetTimer()

		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				f := <-locks
				if f == nil {
					b.FailNow()
				}
				if err := Lock(ctx, f); err != nil {
					b.Fatal(err)
				}
				count++
				f.Close()
			}
		})

		b.StopTimer()
		if count != b.N {
			b.Fatalf("expected %d increments, got %d", b.N, count)
		}
	})
}

func BenchmarkLockCancelable(b *testing.B) {

	var lockpath = filepath.Join(b.TempDir(), "barney-ci-go-store-lock-bench-cancelable")

	b.Run("Uncontended", func(b *testing.B) {
		f := <-makeLockfiles(b, lockpath, 1)
		if f == nil {
			b.FailNow()
		}
		defer f.Close()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		b.ResetTimer()

		for i := 0; i < b.N; i++ {
			if err := Lock(ctx, f); err != nil {
				b.Fatal(err)
			}
			if err := Unlock(f); err != nil {
				b.Fatal(err)
			}
		}
	})

	// The goroutines lock the same file, but unlock it right away. The
	// non-blocking lock then succeeds nearly every time, and this measures
	// little of a blocked wait.
	b.Run("Contended", func(b *testing.B) {
		locks := makeLockfiles(b, lockpath, runtime.GOMAXPROCS(0))

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		b.ResetTimer()

		b.RunParallel(func(pb *testing.PB) {
			f := <-locks
			if f == nil {
				return
			}
			defer f.Close()

			for pb.Next() {
				if err := Lock(ctx, f); err != nil {
					b.Error(err)
					return
				}
				if err := Unlock(f); err != nil {
					b.Error(err)
					return
				}
			}
		})
	})
}
