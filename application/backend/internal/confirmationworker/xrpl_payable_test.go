package confirmationworker

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/routes/publicapi"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"
	"github.com/devforth/fiatless/application/backend/internal/treasuryreaders"
	"github.com/devforth/fiatless/application/backend/internal/xrploutbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The treasury after the payout: 20 - 12.500012 XRP, read at the payout's own ledger.
type settledXRPLNode struct{ reads int }

func (n *settledXRPLNode) AccountState(context.Context, string) (xrploutbound.AccountState, error) {
	n.reads++
	return xrploutbound.AccountState{Sequence: 9, ValidatedLedger: 7, BalanceDrops: 7_499_988}, nil
}

func (n *settledXRPLNode) NetworkReserve(context.Context) (xrploutbound.NetworkReserve, error) {
	return xrploutbound.NetworkReserve{BaseDrops: 1_000_000, IncrementDrops: 200_000}, nil
}

func (n *settledXRPLNode) TrustLine(context.Context, string, string, string) (xrploutbound.TrustLine, error) {
	return xrploutbound.TrustLine{}, errors.New("no issued currency here")
}

func (n *settledXRPLNode) Submit(context.Context, string) (xrploutbound.SendOutcome, string, error) {
	return xrploutbound.SendRejected, "", errors.New("nothing is due")
}

func (n *settledXRPLNode) Simulate(context.Context, map[string]any) (string, error) { return "", nil }

type unusedXRPLSigner struct{}

func (unusedXRPLSigner) Address() string { return xrplTreasuryAddress }

func (unusedXRPLSigner) Sign(map[string]any) (string, string, error) {
	return "", "", errors.New("nothing is due")
}

// The lane re-reads the treasury only for a due payout or a ten-minute-old reading, so after a settlement the stored
// account_info still shows what the payout paid: the payable takes off what the ledger took above that reading.
func TestTheXRPLPayableLeavesOutWhatAPayoutTookAfterTheReading(t *testing.T) {
	t.Parallel()
	lane := settleXRPLLane(t, false, true) // 12.5 XRP and a 12-drop fee, landed and settled at ledger 7
	var blockchainID, assetID uuid.UUID
	if err := lane.db.Raw(`SELECT blockchain_id, chain_asset_id FROM withdrawals WHERE id = ?`, lane.withdrawalID).
		Row().Scan(&blockchainID, &assetID); err != nil {
		t.Fatal(err)
	}
	metaID := uuid.New()
	testutil.SeedCustodyRoot(t, lane.db, metaID, blockchainID, xrplTreasuryAddress)
	mustExec(t, lane.db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 0, 'm/44h/144h/0h/0/0', now(), now())`, uuid.New(), xrplTreasuryAddress, metaID)

	testutil.WithPostgresRole(t, lane.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := xrploutbound.NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		// The read the lane took right before it claimed the payout: 20 XRP at ledger 5.
		if err := store.RecordReserve(t.Context(), xrploutbound.ReserveObservation{
			BlockchainID: blockchainID, Address: xrplTreasuryAddress, BalanceDrops: 20_000_000, OwnerCount: 0,
			BaseDrops: 1_000_000, IncrementDrops: 200_000, ObservedLedger: 5,
		}); err != nil {
			t.Fatal(err)
		}
		if err := treasuryreaders.RecordNative(t.Context(), runtime, blockchainID, "", 5, big.NewInt(20_000_000)); err != nil {
			t.Fatal(err)
		}
		handler := publicapi.NewTreasuryHandler(runtime, map[uuid.UUID]treasurycustody.PayoutCeiling{
			blockchainID: {Fee: bigInt(12), TokenFee: bigInt(12), LedgerFee: bigInt(12)},
		}, PostingPaths())
		node := &settledXRPLNode{}
		worker, err := xrploutbound.NewWorker(store, node, unusedXRPLSigner{}, xrploutbound.WorkerConfig{
			Owner: "xrpl-payable", ProviderID: "rippled", NetworkIDs: []uuid.UUID{blockchainID},
			LeaseDuration: time.Minute, LedgerWindow: 20, FeeDrops: 12,
		})
		if err != nil {
			t.Fatal(err)
		}

		// 20 - 12.500012 on chain, 1 XRP of reserve, and the next payout's 12-drop fee.
		const want = "6.499976"
		if err := worker.ProcessNext(t.Context()); err != nil {
			t.Fatalf("payout lane: %v", err)
		}
		if node.reads != 0 {
			t.Fatalf("premise: the lane read the node %d times with nothing due and a fresh reading", node.reads)
		}
		if got := overviewAsset(t, handler, assetID).Payable; got != want {
			t.Fatalf("payable = %s after the payout settled at ledger 7 above the reading at 5, want %s", got, want)
		}

		// Ten minutes on, a reading at ledger 7, the payout's own, already shows it gone.
		mustExec(t, lane.db, `UPDATE xrpl_account_reserves SET observed_at = observed_at - interval '11 minutes'
			 WHERE blockchain_id = ?`, blockchainID)
		if err := worker.ProcessNext(t.Context()); err != nil {
			t.Fatalf("payout lane: %v", err)
		}
		if node.reads != 1 {
			t.Fatalf("premise: the lane read the node %d times once the reading was stale, want 1", node.reads)
		}
		if got := overviewAsset(t, handler, assetID).Payable; got != want {
			t.Fatalf("payable = %s at a reading at the payout's own ledger, want %s: nothing taken off twice", got, want)
		}
	})
}
