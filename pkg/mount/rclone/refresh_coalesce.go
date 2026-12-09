package rclone

import (
	"fmt"
	"sync"
)

// refreshCoalescer merges overlapping refreshes of the same directories.
//
// Every refresh makes rclone forget and re-read the directory, which on a
// large library can take minutes. A download finishing, a delete and the
// timer can all ask for one in the same moment, and each ask used to be sent
// to rclone on its own, so they queued up behind each other inside rclone.
//
// For one key at most one run is in flight and at most one more is queued
// behind it. Callers that arrive while a run is in flight all share the
// queued run, which starts after the current one ends. That keeps the
// guarantee callers rely on: a refresh that starts after the call began has
// finished before the call returns.
type refreshCoalescer struct {
	mu      sync.Mutex
	entries map[string]*coalesceEntry
}

type coalesceEntry struct {
	next *coalesceRun
}

// coalesceRun is the single queued run that late callers share.
type coalesceRun struct {
	run     func() error
	waiters int
	done    chan struct{}
	err     error
}

// do runs run now if nothing is in flight for key. Otherwise it joins the
// queued run and returns that run's result.
func (c *refreshCoalescer) do(key string, run func() error) error {
	c.mu.Lock()
	if c.entries == nil {
		c.entries = make(map[string]*coalesceEntry)
	}
	e, inFlight := c.entries[key]
	if inFlight {
		if e.next == nil {
			e.next = &coalesceRun{run: run, done: make(chan struct{})}
		}
		q := e.next
		q.waiters++
		c.mu.Unlock()
		<-q.done
		return q.err
	}
	c.entries[key] = &coalesceEntry{}
	c.mu.Unlock()

	// finish must run even if run panics, or the key stays marked as running
	// and every later refresh of these directories waits forever.
	defer c.finish(key)
	return run()
}

// finish starts the queued run for key if there is one, or clears the key.
// The queued run is started in its own goroutine so the caller that ran
// first is not held up doing work for the callers that joined later.
func (c *refreshCoalescer) finish(key string) {
	c.mu.Lock()
	e := c.entries[key]
	q := e.next
	if q == nil {
		delete(c.entries, key)
		c.mu.Unlock()
		return
	}
	e.next = nil
	c.mu.Unlock()

	go func() {
		defer c.finish(key)
		defer close(q.done)
		q.err = runRecovered(q.run)
	}()
}

// runRecovered turns a panic in a queued run into an error for the callers
// waiting on it. The queued run has no caller of its own to panic into, so an
// unrecovered panic here would take the whole process down.
func runRecovered(run func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("refresh panicked: %v", r)
		}
	}()
	return run()
}
