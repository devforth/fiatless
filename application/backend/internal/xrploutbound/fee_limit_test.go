package xrploutbound

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestALaneRefusesAMistypedFee(t *testing.T) {
	t.Parallel()
	config := WorkerConfig{Owner: "lane", ProviderID: "node", NetworkIDs: []uuid.UUID{uuid.New()},
		LeaseDuration: time.Minute, LedgerWindow: 1, FeeDrops: MaxFeeDrops}
	if _, err := config.checked(); err != nil {
		t.Fatalf("a fee of one XRP: %v", err)
	}
	config.FeeDrops++
	if _, err := config.checked(); !errors.Is(err, ErrInvalidWorker) {
		t.Fatalf("a fee above one XRP = %v, want ErrInvalidWorker", err)
	}
}
