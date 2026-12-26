package server

import (
	"context"
	"sync"
)

// keyedMutex is a mutex per key. A key's entry exists only while someone holds
// or waits for it, so the map doesn't grow with every key ever locked.
type keyedMutex struct {
	mu      sync.Mutex
	entries map[string]*keyedEntry
}

type keyedEntry struct {
	mu   chan struct{} // holds one value while the key is locked
	refs int           // holders and waiters; guarded by keyedMutex.mu
}

// lock locks key and returns its unlock.
func (k *keyedMutex) lock(key string) (unlock func()) {
	unlock, _ = k.lockContext(context.Background(), key)
	return unlock
}

// lockContext is lock for a caller that gives up when ctx ends.
func (k *keyedMutex) lockContext(ctx context.Context, key string) (unlock func(), err error) {
	k.mu.Lock()
	if k.entries == nil {
		k.entries = map[string]*keyedEntry{}
	}
	e := k.entries[key]
	if e == nil {
		e = &keyedEntry{mu: make(chan struct{}, 1)}
		k.entries[key] = e
	}
	e.refs++
	k.mu.Unlock()

	drop := func() {
		k.mu.Lock()
		if e.refs--; e.refs == 0 {
			delete(k.entries, key)
		}
		k.mu.Unlock()
	}
	select {
	case e.mu <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-e.mu
			drop()
			return nil, err
		}
	case <-ctx.Done():
		drop()
		return nil, ctx.Err()
	}
	return func() {
		<-e.mu
		drop()
	}, nil
}

func (k *keyedMutex) len() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.entries)
}
