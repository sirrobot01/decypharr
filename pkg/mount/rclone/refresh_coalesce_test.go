package rclone

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// waitForQueued blocks until n callers are waiting on the queued run for key.
func waitForQueued(t *testing.T, c *refreshCoalescer, key string, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		got := 0
		if e := c.entries[key]; e != nil && e.next != nil {
			got = e.next.waiters
		}
		c.mu.Unlock()
		if got == n {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d queued callers", n)
}

func TestRefreshCoalescerMergesBurstIntoOneFollowUp(t *testing.T) {
	var c refreshCoalescer
	var runs atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})

	run := func() error {
		if runs.Add(1) == 1 {
			close(started)
			<-release
		}
		return nil
	}

	var wg sync.WaitGroup
	errs := make(chan error, 6)
	wg.Go(func() { errs <- c.do("__all__", run) })
	<-started

	for range 5 {
		wg.Go(func() { errs <- c.do("__all__", run) })
	}
	waitForQueued(t, &c, "__all__", 5)
	close(release)
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if got := runs.Load(); got != 2 {
		t.Fatalf("expected 2 runs for a burst of 6 calls, got %d", got)
	}
}

func TestRefreshCoalescerRunsAgainAfterIdle(t *testing.T) {
	var c refreshCoalescer
	var runs atomic.Int32
	run := func() error { runs.Add(1); return nil }

	for range 3 {
		if err := c.do("__all__", run); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if got := runs.Load(); got != 3 {
		t.Fatalf("expected 3 runs for 3 sequential calls, got %d", got)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) != 0 {
		t.Fatalf("expected no leftover keys, got %d", len(c.entries))
	}
}

func TestRefreshCoalescerSharesFollowUpError(t *testing.T) {
	var c refreshCoalescer
	var runs atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	boom := errors.New("rc timeout")

	run := func() error {
		if runs.Add(1) == 1 {
			close(started)
			<-release
			return nil
		}
		return boom
	}

	first := make(chan error, 1)
	go func() { first <- c.do("__all__", run) }()
	<-started

	late := make(chan error, 2)
	for range 2 {
		go func() { late <- c.do("__all__", run) }()
	}
	waitForQueued(t, &c, "__all__", 2)
	close(release)

	if err := <-first; err != nil {
		t.Fatalf("first caller should see its own result, got %v", err)
	}
	for range 2 {
		if err := <-late; !errors.Is(err, boom) {
			t.Fatalf("late caller should see the follow-up error, got %v", err)
		}
	}
}

func TestRefreshCoalescerKeepsDirectoriesApart(t *testing.T) {
	var c refreshCoalescer
	started := make(chan struct{})
	release := make(chan struct{})
	var other atomic.Int32

	go func() {
		_ = c.do("__all__", func() error {
			close(started)
			<-release
			return nil
		})
	}()
	<-started

	// A different key must not wait behind the one that is blocked.
	done := make(chan struct{})
	go func() {
		_ = c.do("movies", func() error { other.Add(1); return nil })
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("refresh of another directory waited behind __all__")
	}
	close(release)
	if other.Load() != 1 {
		t.Fatalf("expected the other directory to refresh once, got %d", other.Load())
	}
}

func TestRefreshCoalescerRecoversAfterPanic(t *testing.T) {
	var c refreshCoalescer

	func() {
		defer func() { _ = recover() }()
		_ = c.do("__all__", func() error { panic("rc client crashed") })
	}()

	done := make(chan error, 1)
	go func() { done <- c.do("__all__", func() error { return nil }) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("refresh blocked after an earlier refresh panicked")
	}
}

func TestRefreshCoalescerReportsPanicInFollowUp(t *testing.T) {
	var c refreshCoalescer
	var runs atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})

	run := func() error {
		if runs.Add(1) == 1 {
			close(started)
			<-release
			return nil
		}
		panic("rc client crashed")
	}

	first := make(chan error, 1)
	go func() { first <- c.do("__all__", run) }()
	<-started

	late := make(chan error, 1)
	go func() { late <- c.do("__all__", run) }()
	waitForQueued(t, &c, "__all__", 1)
	close(release)

	if err := <-first; err != nil {
		t.Fatalf("first caller should see its own result, got %v", err)
	}
	if err := <-late; err == nil {
		t.Fatal("late caller should see an error when the follow-up panics")
	}
	// The key is free again afterwards.
	if err := c.do("__all__", func() error { return nil }); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}
