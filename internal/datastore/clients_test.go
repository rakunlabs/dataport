package datastore

import (
	"sync"
	"testing"
	"time"
)

// A client a request holds is not closed for being idle; once let go and
// idle long enough, it is.
func TestClientsHeld(t *testing.T) {
	var closed []int

	c := newClients(func(n int) { closed = append(closed, n) })
	c.once.Do(func() {}) // no background closer in the test

	opened := 0
	open := func() (int, error) { opened++; return opened, nil }

	a, doneA, _ := c.get("k", open)
	b, doneB, _ := c.get("k", open)

	if a != 1 || b != 1 || opened != 1 {
		t.Fatalf("one client per key: %d %d %d", a, b, opened)
	}

	sweep := func() {
		c.mu.Lock()
		for k, e := range c.m {
			if e.held == 0 && time.Since(e.used) > idleAfter {
				closed = append(closed, e.client)
				delete(c.m, k)
			}
		}
		c.mu.Unlock()
	}

	c.m["k"].used = time.Now().Add(-2 * idleAfter)
	sweep()

	if len(closed) != 0 {
		t.Fatal("a held client was closed")
	}

	doneA()
	doneA() // twice is once
	doneB()

	if c.m["k"].held != 0 {
		t.Fatalf("held: %d", c.m["k"].held)
	}

	c.m["k"].used = time.Now().Add(-2 * idleAfter)
	sweep()

	if len(closed) != 1 {
		t.Fatalf("an idle client should close: %v", closed)
	}
}

// Requests opening one key at once share a client; the extra ones close.
func TestClientsConcurrentOpen(t *testing.T) {
	var (
		mu     sync.Mutex
		closed int
		opened int
	)

	c := newClients(func(int) { mu.Lock(); closed++; mu.Unlock() })
	c.once.Do(func() {})

	var wg sync.WaitGroup

	got := make([]int, 20)

	for i := range got {
		wg.Add(1)

		go func() {
			defer wg.Done()

			v, done, _ := c.get("k", func() (int, error) {
				mu.Lock()
				defer mu.Unlock()

				opened++

				return opened, nil
			})
			got[i] = v

			done()
		}()
	}

	wg.Wait()

	for _, v := range got {
		if v != got[0] {
			t.Fatalf("requests got different clients: %v", got)
		}
	}

	if opened-closed != 1 || c.m["k"].held != 0 {
		t.Fatalf("opened %d, closed %d, held %d", opened, closed, c.m["k"].held)
	}
}
