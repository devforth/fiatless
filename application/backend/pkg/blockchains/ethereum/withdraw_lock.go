package ethereum

import "sync"

// keyedMutex serializes operations per string key. The zero value is ready to
// use. It is the in-process guard that prevents two concurrent withdrawals from
// the same account from selecting the same pending nonce and producing colliding
// (one silently dropped) or queue-stalling transactions.
type keyedMutex struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// lock acquires the mutex for key and returns the corresponding unlock func.
func (k *keyedMutex) lock(key string) func() {
	k.mu.Lock()
	if k.locks == nil {
		k.locks = make(map[string]*sync.Mutex)
	}
	m, ok := k.locks[key]
	if !ok {
		m = &sync.Mutex{}
		k.locks[key] = m
	}
	k.mu.Unlock()

	m.Lock()
	return m.Unlock
}
