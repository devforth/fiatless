package webhooks

import (
	"testing"
	"time"
)

const (
	RetryBaseDelay      = retryBaseDelay
	RetryMaxDelay       = retryMaxDelay
	DatabaseConcurrency = databaseConcurrency
	ExpireBatch         = expireBatch
)

// Sets a run's windows until the test ends.
func SetWindows(t *testing.T, fanOut, claim time.Duration) {
	previousFanOut, previousClaim := fanOutWindow, claimWindow
	fanOutWindow, claimWindow = fanOut, claim
	t.Cleanup(func() { fanOutWindow, claimWindow = previousFanOut, previousClaim })
}
