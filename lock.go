// Copyright 2023 Arista Networks, Inc. All rights reserved.
//
// Use of this source code is governed by the MIT license that can be found
// in the LICENSE file.
//

package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync/atomic"
	"time"
)

var (
	errWouldBlock      = errors.New("acquiring the lock would block")
	errLockInterrupted = errors.New("lock was interrupted; not a user-facing error, report a bug if you see this")
)

// OSFile is an interface representing a file from which a file handle
// may be obtained. *os.File implements it.
type OSFile interface {
	Name() string
	Fd() uintptr
}

type lockFlag int

const (
	lockExcl lockFlag = 1 << iota
	lockBlock
)

// Lock acquires (or promotes an already acquired lock to) an exclusive lock,
// i.e. a lock used for writing, on the specified file.
//
// Lock is not re-entrant. Calling Lock on an exclusive lock is a no-op.
//
// NOTE: On Windows, Lock always releases any lock that was previously held
// when called. This means that callers must not assume that the lock is still
// held if Lock returns with an error.
func Lock(ctx context.Context, f OSFile) error {
	return wrapPathError("exclusive lock", f.Name(), interruptibleLock(ctx, f, lockExcl|lockBlock))
}

// RLock acquires (or demotes an already acquired lock to) a shared lock, i.e.
// a lock used for reading, on the specified file.
//
// RLock is not re-entrant. Calling RLock on a shared lock is a no-op.
//
// NOTE: On Windows, RLock always releases any lock that was previously held
// when called. This means that callers must not assume that the lock is still
// held if RLock returns with an error.
func RLock(ctx context.Context, f OSFile) error {
	return wrapPathError("shared lock", f.Name(), interruptibleLock(ctx, f, lockBlock))
}

// TryLock attempts to acquire (or promote an already acquired lock to) an exclusive lock,
// i.e. a lock used for writing, on the specified file.
//
// If the attempt would block, TryLock returns an error wrapping ErrWouldBlock.
//
// NOTE: On Windows, TryLock always releases any lock that was previously held
// when called. This means that callers must not assume that the lock is still
// held if TryLock returns with an error.
func TryLock(f OSFile) error {
	return wrapPathError("exclusive lock (non-blocking)", f.Name(), interruptibleLock(context.Background(), f, lockExcl))
}

// TryRLock attempts to acquire (or demote an already acquired lock to) a shared lock,
// i.e. a lock used for reading.
//
// If the attempt would block, TryRLock returns an error wrapping ErrWouldBlock.
//
// NOTE: On Windows, TryRLock always releases any lock that was previously held
// when called. This means that callers must not assume that the lock is still
// held if TryRLock returns with an error.
func TryRLock(f OSFile) error {
	return wrapPathError("shared lock (non-blocking)", f.Name(), interruptibleLock(context.Background(), f, 0))
}

// Unlock releases the lock on the specified file.
//
// Note that in almost all scenarios, closing the file is better. This is
// because if the underlying file handle has been duplicated (say, via dup(2)
// on Unix-like systems), then calling Unlock will release the underlying lock
// for _all_ of these file descriptors, whereas closing the file ensures
// that the lock gets released automatically once all file descriptors are
// closed.
func Unlock(f OSFile) error {
	return wrapPathError("unlock", f.Name(), unlock(f))
}

func wrapSyscallError(op string, err error) error {
	if err != nil {
		return &os.SyscallError{Syscall: op, Err: err}
	}
	return nil
}

func wrapPathError(op, path string, err error) error {
	if err != nil {
		return &os.PathError{Op: op, Path: path, Err: err}
	}
	return nil
}

func interruptibleLock(ctx context.Context, f OSFile, flags lockFlag) error {

	preLock(f, flags)

	if err := ctx.Err(); err != nil {
		return err
	}

	// Try a non-blocking lock first. An uncontended lock then never needs a
	// canceller.
	//
	// Note that a failed conversion (shared to exclusive, or back) has dropped
	// f's old lock already. This is because flock(2) drops it before taking
	// the new one. The blocking lock below drops it too, and on Windows,
	// preLock did.
	//
	// A non-blocking lock call can still sleep on a network or FUSE
	// filesystem, and SIGURG then interrupts it.
	nonblock := flags &^ lockBlock
	err := lock(f, nonblock)
	for err == errLockInterrupted && ctx.Err() == nil {
		err = lock(f, nonblock)
	}
	if err == errLockInterrupted {
		return ctx.Err()
	}
	if (flags&lockBlock) == 0 || err != errLockWouldBlock {
		return err
	}

	// Done is nil for a ctx that can never be cancelled, such as
	// context.Background.
	if ctx.Done() != nil {
		if !systemHasInterruptibleLocks {
			return interruptibleLockFallback(ctx, f, flags)
		}

		// We _must_ start the canceller goroutine out of the LockOSThread block,
		// otherwise it'll just cancel itself in the go runtime, which panics
		c := getCanceller()

		// Force the goroutine to stay on the same thread; this is necessary because
		// we want to ensure the thread that executes the system call is the one
		// that ends up canceled/interrupted.
		runtime.LockOSThread()

		// This _must_ be deferred to ensure it runs even during a panic, not just
		// function return.
		defer runtime.UnlockOSThread()

		thread, err := lockGetThread()
		if err != nil {
			c.release()
			return err
		}
		defer lockCloseThread(thread)

		// Signal the canceller to no longer cancel the thread, and wait for it
		// to be done _before_ closing the thread handle and unlocking the OS
		// thread.
		defer c.finish()

		c.start(ctx, thread)
	}

	for {
		// We check ctx right before each lock call. A cancel that comes before
		// the thread blocks then needs no interrupt. After an interrupt, this
		// tells a cancel from a spurious wakeup.
		if err := ctx.Err(); err != nil {
			return err
		}

		err := lock(f, flags)
		switch {
		case err == nil:
			return nil
		case err == errLockInterrupted:
			continue
		default:
			return err
		}
	}
}

// canceller interrupts a thread blocked in a lock call once the call's ctx is
// done. We reuse cancellers across calls. This is because starting a
// goroutine allocates.
//
// jobs and done are unbuffered, and cancel receives from done exactly once
// per job. So once the send on done returns, the canceller won't interrupt
// that thread again.
type canceller struct {
	jobs    chan cancelJob
	done    chan struct{}
	waiting atomic.Bool
	timer   *time.Timer
}

type cancelJob struct {
	ctx    context.Context
	thread threadID
}

// idleCancellers is a free list of cancellers. Its capacity bounds how many
// goroutines stay blocked in run while no lock call needs them.
var idleCancellers = make(chan *canceller, runtime.GOMAXPROCS(0))

func getCanceller() *canceller {
	select {
	case c := <-idleCancellers:
		return c
	default:
	}

	c := &canceller{
		jobs: make(chan cancelJob),
		done: make(chan struct{}),
	}
	go c.run()
	return c
}

func (c *canceller) release() {
	select {
	case idleCancellers <- c:
	default:
		close(c.jobs)
	}
}

func (c *canceller) start(ctx context.Context, thread threadID) {
	c.jobs <- cancelJob{ctx: ctx, thread: thread}
	c.waiting.Store(true)
}

func (c *canceller) finish() {
	c.waiting.Store(false)
	c.done <- struct{}{}
	c.release()
}

func (c *canceller) run() {
	for job := range c.jobs {
		c.cancel(job)
	}
}

func (c *canceller) cancel(job cancelJob) {
	select {
	case <-c.done:
		return
	case <-job.ctx.Done():
	}

	// interruptibleLock sets waiting before it checks ctx. When waiting is
	// clear, its next check of ctx returns the error, or its last lock call
	// has returned already.
	//
	// When it's set, the thread may not be in the lock call yet, and an
	// interrupt delivered before the system call is lost. We resend it,
	// backing off, until waiting clears.
	//
	// Note that an interrupt after the lock call returned is harmless. This is
	// because the thread stays locked to its goroutine until we receive from
	// done.
	delay := 10 * time.Microsecond
	for c.waiting.Load() {
		if err := lockInterrupt(job.thread); err != nil {
			panic(fmt.Errorf("Could not interrupt blocked lock call: %w", err))
		}
		if c.timer == nil {
			c.timer = time.NewTimer(delay)
		} else {
			c.timer.Reset(delay)
		}
		select {
		case <-c.done:
			// Under the timer semantics go 1.19 in go.mod selects, Reset
			// doesn't discard a tick already in C.
			if !c.timer.Stop() {
				<-c.timer.C
			}
			return
		case <-c.timer.C:
		}
		if delay < 10*time.Millisecond {
			delay *= 2
		}
	}
	<-c.done
}

// interruptibleLockFallback falls back to a leaking goroutine approach
// on systems that do not support lock interrupts. This isn't great, of course,
// but allows the library to remain functional on these systems.
func interruptibleLockFallback(ctx context.Context, f OSFile, flags lockFlag) error {
	done := make(chan error, 1)
	go func() {
		done <- lock(f, flags)
	}()

	select {
	case <-ctx.Done():
		// If the goroutine finishes at the same time the context is done, we
		// want to give precedence to the goroutine error
		select {
		case err := <-done:
			return err
		default:
		}
		return ctx.Err()
	case err := <-done:
		return err
	}
}
