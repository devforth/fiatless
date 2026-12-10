package scan

import (
	"errors"
	"math"
	"testing"
)

// The scanner compares the depth with int64 positions: one past MaxInt64 would turn negative there.
func TestAReorgDepthPastInt64IsRefused(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	config := fixture.config
	config.MaxReorgDepth = math.MaxInt64 + 1
	if _, err := NewScanner(fixture.db, fixture.source, fixture.decoder, fixture.writer, config); !errors.Is(err, ErrInvalidConfiguration) {
		t.Fatalf("a depth of 2^63: err = %v, want ErrInvalidConfiguration", err)
	}
	config.MaxReorgDepth = math.MaxInt64
	if _, err := NewScanner(fixture.db, fixture.source, fixture.decoder, fixture.writer, config); err != nil {
		t.Fatalf("a depth of 2^63-1 was refused: %v", err)
	}
}
