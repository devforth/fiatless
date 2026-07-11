package ethereum

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestKeyedMutexSerializesSameKey asserts that concurrent holders of the same key
// never overlap — the property that prevents the withdrawal nonce race.
func TestKeyedMutexSerializesSameKey(t *testing.T) {
	var km keyedMutex
	var active, violated int32
	var wg sync.WaitGroup

	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock := km.lock("account")
			defer unlock()
			if atomic.AddInt32(&active, 1) != 1 {
				atomic.StoreInt32(&violated, 1)
			}
			time.Sleep(time.Millisecond)
			atomic.AddInt32(&active, -1)
		}()
	}
	wg.Wait()

	if atomic.LoadInt32(&violated) == 1 {
		t.Fatal("keyedMutex allowed concurrent access for the same key")
	}
}

// TestKeyedMutexDifferentKeysIndependent asserts different keys don't block each
// other (would deadlock / time out if they did).
func TestKeyedMutexDifferentKeysIndependent(t *testing.T) {
	var km keyedMutex
	unlockA := km.lock("a")
	unlockB := km.lock("b") // must not block on "a"
	unlockA()
	unlockB()
}
