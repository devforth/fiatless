package evmsweep

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"math/big"
	"testing"
	"time"

	"fiatless/internal/tronoutbound"
	core "fiatless/pkg/proto/tron/core"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
)

// The payout lane's rule on a sweep leg (TRON-38): the node's head bounds the scanner's lag, the scanner's block is
// the reference. The fixture's policy confirms at 1, so its gate admits a node no higher than the scanner.
func TestATronSweepLegSignsAgainstTheBlockItsScannerStored(t *testing.T) {
	t.Parallel()
	for name, head := range map[string]int64{"the scanner's height": 1, "past the gate's lag": 2} {
		t.Run(name, func(t *testing.T) {
			f := newTronSweepFixture(t)
			f.sweepToReservation(t)
			foreign := tronoutbound.ReferenceBlock{Number: head, ID: bytes.Repeat([]byte{0xee}, 32)}
			planning, err := NewTronPlanningNetwork(f.blockchainID, tronSweepFixtureReference, "tron-sweep-grpc",
				stubTronNode{
					reference: tronSweepFixtureReference, balance: big.NewInt(20_000_000),
					prices: TronFeePrices{BandwidthPerByte: 1000, EnergyPerUnit: 420}, referenceBlock: foreign,
				}, TronFeePolicyDigest())
			if err != nil {
				t.Fatal(err)
			}
			f.worker.planning = planning

			ctx := context.Background()
			lease, err := f.executions.ClaimPreparation(ctx, tronSweepFixtureOwner, 2*time.Minute,
				[]uuid.UUID{f.blockchainID})
			if err != nil || lease == nil {
				t.Fatalf("claim the sweep leg: lease=%+v err=%v", lease, err)
			}
			prepared, err := f.executions.PrepareTronSignedAttempt(ctx, *lease, planning)
			if head > 1 {
				if !errors.Is(err, ErrCheckpointUnavailable) || prepared != nil {
					t.Fatalf("a head past the gate's lag = %v, want the scanner's back-pressure and nothing signed", err)
				}
				if got := f.scalar(t, `SELECT count(*) FROM evm_sweep_signed_transaction_intents
					 WHERE evm_sweep_leg_execution_id = ?`, lease.ExecutionID); got != 0 {
					t.Fatalf("%d intents signed, want none", got)
				}
				return
			}
			if err != nil || prepared == nil {
				t.Fatalf("sign the sweep leg: %v", err)
			}
			var signed core.Transaction
			if proto.Unmarshal(prepared.signedTransactionBytes, &signed) != nil || signed.RawData == nil {
				t.Fatal("the signed sweep leg does not decode")
			}
			stored, err := hex.DecodeString(f.seed.blockHash(t, "ab"))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(signed.RawData.RefBlockBytes, []byte{0, 1}) ||
				!bytes.Equal(signed.RawData.RefBlockHash, stored[8:16]) {
				t.Fatalf("signed ref_block_bytes=%x ref_block_hash=%x, want the scanner's block 1: 0001 and %x",
					signed.RawData.RefBlockBytes, signed.RawData.RefBlockHash, stored[8:16])
			}
		})
	}
}
