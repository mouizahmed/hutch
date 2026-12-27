package server

import (
	"strconv"
	"sync"
	"testing"
)

func TestKeyedMutexFreesEntries(t *testing.T) {
	var k keyedMutex
	var wg sync.WaitGroup
	counts := make([]int, 10)
	for i := range 1000 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			key := i % len(counts)
			unlock := k.lock(strconv.Itoa(key))
			counts[key]++ // the race detector catches two holders of one key
			unlock()
		}()
	}
	wg.Wait()
	for i, n := range counts {
		if n != 100 {
			t.Errorf("key %d locked %d times, want 100", i, n)
		}
	}
	if n := k.len(); n != 0 {
		t.Fatalf("%d entries left after every unlock, want 0", n)
	}
}

func (k *keyedMutex) len() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.entries)
}
