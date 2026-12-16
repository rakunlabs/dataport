package datastore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"
)

// clients keeps the clients of the databases whose drivers hold a pool,
// such as MongoDB and Redis, by their settings: a changed connection opens
// a new one, and a client no request holds is closed after idleAfter.
type clients[T any] struct {
	mu    sync.Mutex
	m     map[string]*cached[T]
	once  sync.Once
	close func(T)
}

type cached[T any] struct {
	client T
	used   time.Time
	// held counts the requests using the client.
	held int
}

const idleAfter = 10 * time.Minute

func newClients[T any](closeFn func(T)) *clients[T] {
	return &clients[T]{m: map[string]*cached[T]{}, close: closeFn}
}

// clientKey is a key of the settings a client is opened with.
func clientKey(parts ...string) string {
	h := sha256.New()
	for _, s := range parts {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}

	return hex.EncodeToString(h.Sum(nil))
}

// get returns the client kept for key, or opens one, and a release to call
// when the request is done with it. Opening runs outside the lock, as it
// may wait on DNS (mongodb+srv); two requests opening the same key at once
// keep the first client and close the other.
func (c *clients[T]) get(key string, open func() (T, error)) (T, func(), error) {
	c.once.Do(func() { go c.closeIdle() })

	if client, done, ok := c.hold(key); ok {
		return client, done, nil
	}

	client, err := open()
	if err != nil {
		return client, func() {}, err
	}

	c.mu.Lock()

	if _, ok := c.m[key]; ok {
		c.mu.Unlock()
		c.close(client)

		if kept, done, ok := c.hold(key); ok {
			return kept, done, nil
		}

		// Closed as idle in between: open again.
		return c.get(key, open)
	}

	e := &cached[T]{client: client, used: time.Now(), held: 1}
	c.m[key] = e
	c.mu.Unlock()

	var once sync.Once

	return client, func() { once.Do(func() { c.release(e) }) }, nil
}

// hold marks the client kept for key as in use.
func (c *clients[T]) hold(key string) (T, func(), bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	e, ok := c.m[key]
	if !ok {
		var zero T

		return zero, nil, false
	}

	e.used = time.Now()
	e.held++

	var once sync.Once

	return e.client, func() { once.Do(func() { c.release(e) }) }, true
}

func (c *clients[T]) release(e *cached[T]) {
	c.mu.Lock()
	defer c.mu.Unlock()

	e.held--
	e.used = time.Now()
}

func (c *clients[T]) closeIdle() {
	for range time.Tick(time.Minute) {
		var idle []T

		c.mu.Lock()

		for k, e := range c.m {
			if e.held == 0 && time.Since(e.used) > idleAfter {
				idle = append(idle, e.client)
				delete(c.m, k)
			}
		}

		c.mu.Unlock()

		for _, client := range idle {
			c.close(client)
		}
	}
}

// closeContext bounds closing a client.
func closeContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 10*time.Second)
}
