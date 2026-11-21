package solana

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// A token amount is a u64: a longer digit string, which parses in time growing faster than its length (a million
// digits took seconds of a core, PROV-44), is refused before it parses.
func TestATokenAmountLongerThanAU64IsRefusedBeforeItParses(t *testing.T) {
	if parsed, err := parseAtomic("balance", "18446744073709551615"); err != nil || parsed.String() != "18446744073709551615" {
		t.Fatalf("the u64 maximum = %v, %v", parsed, err)
	}
	for _, digits := range []string{"184467440737095516150", strings.Repeat("7", 1<<20)} {
		started := time.Now()
		_, err := parseAtomic("balance", digits)
		if !errors.Is(err, ErrInvalidObservation) || !strings.Contains(err.Error(), "longer than a u64") ||
			time.Since(started) > 100*time.Millisecond {
			t.Fatalf("%d digits = %v after %s, want them refused before parsing", len(digits), err, time.Since(started))
		}
	}
}
