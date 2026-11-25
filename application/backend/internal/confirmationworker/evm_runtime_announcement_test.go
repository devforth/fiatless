package confirmationworker_test

import (
	"testing"

	evmruntime "fiatless/internal/chainsync/evm/runtime"
	"fiatless/internal/confirmationworker"
	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

// The EVM runtime's confirmations announce every payout: one to an outside address, whose transaction confirmed before
// its lane linked it as it settled, is announced once linked. A lane that links as it settles would announce nothing.
func TestTheEVMRuntimeAnnouncesAPayoutItsLaneLinkedAfterItConfirmed(t *testing.T) {
	t.Parallel()
	lane := seedSettledEVMLane(t)
	db := lane.db
	bundle, err := evmruntime.NewBundle(t.Context(), db, []evmruntime.Network{{
		BlockchainID: lane.blockchainID, ChainID: evmLaneChainID,
		NodeProvider: "evm-runtime-announcement", Node: lane.node,
		History:          &evmLaneHistoryClient{},
		TerminalVerifier: &evmLaneTerminalVerifier{},
	}}, evmLaneRuntimeConfig())
	if err != nil {
		t.Fatalf("compose the EVM runtime: %v", err)
	}
	armTheStreamAtTheFork(t, db, readInclusion(t, db, lane.transactionID), "live:evm:canonical:v1")
	if err := bundle.Provision(t.Context()); err != nil {
		t.Fatalf("provision the EVM runtime: %v", err)
	}
	// The fixture stores its transaction confirmed; the confirming step would have stamped its first generation.
	testutil.WithTriggersDisabled(t, db, "chain_transactions", func(tx *gorm.DB) {
		confirmationworker.MustExec(t, tx, `UPDATE chain_transactions SET canonicality_generation = 1 WHERE id = ?`,
			lane.transactionID)
	})
	var before int64
	if err := db.Raw(`SELECT count(*) FROM outbox_events WHERE aggregate_id = ?`,
		lane.transactionID.String()).Scan(&before).Error; err != nil || before != 0 {
		t.Fatalf("premise: %d events for the settled payout's transaction (%v), want none", before, err)
	}

	runLiveTask(t, bundle.Tasks(), "canonical-evm-confirmation-")

	var amounts []string
	if err := db.Raw(`
		SELECT (payload->'amounts')::text FROM outbox_events
		 WHERE aggregate_id = ? AND event_type = 'transaction.confirmed'`,
		lane.transactionID.String()).Scan(&amounts).Error; err != nil {
		t.Fatal(err)
	}
	want := `[{"amount": "-2.5", "asset_id": "` + lane.assetID.String() + `"}]`
	if len(amounts) != 1 || amounts[0] != want {
		t.Fatalf("transaction.confirmed amounts %v, want one carrying %s", amounts, want)
	}
}
