package server

import (
	"context"
	"sync"
)

// KeyLock provides per-key mutual exclusion so concurrent requests carrying the
// same Idempotency-Key are serialized end-to-end (Get -> resume/print -> persist).
// This closes the check-then-act race (#3,#5): without it, two parallel same-key
// requests both see Get=not-found during the ~30s print window and both Submit,
// producing a duplicate physical label.
//
// The lock is process-local. Cross-process / cross-restart duplication is handled
// by the persisted idempotency store (resume-by-key); the KeyLock only guards the
// in-process concurrency window.
type KeyLock struct {
	mu    sync.Mutex
	locks map[string]*keyEntry
}

type keyEntry struct {
	sem      chan struct{} // cap 1; kanał zamiast mutexu, by czekanie kończył ctx
	refCount int
}

// NewKeyLock returns a ready-to-use KeyLock.
func NewKeyLock() *KeyLock {
	return &KeyLock{locks: make(map[string]*keyEntry)}
}

// Lock acquires the per-key mutex for key and returns an unlock function. The
// returned function MUST be called exactly once (typically via defer). Entries
// are reference-counted and removed from the map once no caller holds them, so
// the map does not grow unbounded across distinct keys.
// ok=false: ctx skończył się przed zdobyciem blokady (unlock jest wtedy nil).
func (k *KeyLock) Lock(ctx context.Context, key string) (unlock func(), ok bool) {
	k.mu.Lock()
	e, found := k.locks[key]
	if !found {
		e = &keyEntry{sem: make(chan struct{}, 1)}
		k.locks[key] = e
	}
	e.refCount++
	k.mu.Unlock()

	release := func() {
		k.mu.Lock()
		e.refCount--
		if e.refCount == 0 {
			delete(k.locks, key)
		}
		k.mu.Unlock()
	}
	select {
	case e.sem <- struct{}{}:
		return func() { <-e.sem; release() }, true
	case <-ctx.Done():
		release()
		return nil, false
	}
}
