package repositories_test

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/confirmationworker"
	"fiatless/internal/evmsweep"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const sweepSettlementWorker = "sweep-settlement-worker"

func seedBroadcastSweep(
	t *testing.T,
) (preparedFixture, evmsweep.PreparedSweepAttempt) {
	t.Helper()
	fixture := newPreparedNativeFixture(t)
	prepared := prepareSignedSweepAttempt(t, fixture)
	if err := fixture.store.BroadcastInitial(
		t.Context(), prepared, 30*time.Second, time.Second,
		func(context.Context, []byte) (string, error) {
			return prepared.TxHash, nil
		},
	); err != nil {
		t.Fatalf("accept initial sweep broadcast: %v", err)
	}
	return fixture, prepared
}

func seedSweepCanonicalTransaction(
	t *testing.T,
	fixture preparedFixture,
	txHash string,
	state string,
) uuid.UUID {
	t.Helper()
	transactionID := uuid.New()
	// Must equal the fixture policy's required confirmations.
	const required = int64(1)
	if err := fixture.db.Exec(`
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, effective_policy_id,
			effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, required_position,
			confirmation_calculated_at, scanner_stale, metadata,
			created_at, updated_at
		) VALUES (
			?, ?, ?, ?, ?, ?, ?, ?, 1, 'count', ?, 0, ?, 0, ?,
			now(), FALSE, '{}'::jsonb,
			now(), now()
		)
	`, transactionID, fixture.asset.BlockchainID, txHash,
		fixture.block.ID, fixture.block.Position, fixture.block.BlockHash,
		state, fixture.policyID, required, required,
		fixture.block.Position+required-1).Error; err != nil {
		t.Fatalf("seed canonical sweep transaction: %v", err)
	}
	if err := fixture.db.Exec(`
		INSERT INTO chain_events (
			id, blockchain_id, chain_transaction_id, block_id, block_position,
			block_hash, event_key, tx_id, event_kind, source, status, finality,
			allowlist_revision, event_time, metadata, created_at, updated_at
		) VALUES (
			?, ?, ?, ?, ?, ?, ?, ?, 'evm_native_transfer', 'node',
			'canonical', 'confirmed', 1, now(), '{}'::jsonb,
			now(), now()
		)
	`, uuid.New(), fixture.asset.BlockchainID, transactionID,
		fixture.block.ID, fixture.block.Position, fixture.block.BlockHash,
		"evm:"+txHash+":native:root", txHash).Error; err != nil {
		t.Fatalf("seed canonical sweep event: %v", err)
	}
	return transactionID
}

func confirmSweepCanonicalTransaction(
	t *testing.T,
	fixture preparedFixture,
	transactionID uuid.UUID,
	sender string,
	fee string,
) {
	t.Helper()
	if err := fixture.db.Exec(`
		UPDATE chain_transactions
		   SET state = 'confirmed', succeeded = TRUE,
		       current_confirmation_count = required_confirmation_count,
		       remaining_confirmation_count = 0, progress_percent = 100,
		       fee = ?::numeric, raw_fee = ?, sender_address = ?,
		       confirmed_at = now(), updated_at = now()
		 WHERE id = ?
	`, fee, fee, sender, transactionID).Error; err != nil {
		t.Fatalf("confirm canonical sweep transaction: %v", err)
	}
}

func settleSweepOnce(
	t *testing.T,
	fixture preparedFixture,
) (evmsweep.SweepSettlementResult, error) {
	t.Helper()
	return fixture.store.SettleNextCanonicalSweep(
		t.Context(), sweepSettlementWorker,
		[]uuid.UUID{fixture.asset.BlockchainID},
	)
}

func sweepScalar(t *testing.T, db *gorm.DB, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := db.Raw(query, args...).Scan(&count).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	return count
}

func TestEVMSweepSettlementLinksBeforeConfirmation(t *testing.T) {
	t.Parallel()
	fixture, prepared := seedBroadcastSweep(t)
	transactionID := seedSweepCanonicalTransaction(
		t, fixture, prepared.TxHash, "detected",
	)

	result, err := settleSweepOnce(t, fixture)
	if err != nil {
		t.Fatalf("link confirming sweep transaction: %v", err)
	}
	if !result.Linked || result.Settled ||
		result.ChainTransactionID != transactionID {
		t.Fatalf("settlement result = %+v, want linked and unsettled", result)
	}

	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_transaction_links
		 WHERE evm_sweep_leg_execution_id = ? AND chain_transaction_id = ?
		   AND tx_hash = ?
	`, prepared.ExecutionID, transactionID, prepared.TxHash); got != 1 {
		t.Fatalf("settlement links = %d, want 1", got)
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM project_chain_transaction_roles
		 WHERE chain_transaction_id = ? AND role = 'sweep'
	`, transactionID); got != 1 {
		t.Fatalf("sweep transaction roles = %d, want 1", got)
	}

	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE id = ? AND status = 'active' AND settlement_posting_id IS NULL
	`, fixture.reservation.ID); got != 1 {
		t.Fatal("linking a confirming transaction must not consume the fee hold")
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_leg_executions
		 WHERE id = ? AND status = 'broadcast'
	`, prepared.ExecutionID); got != 1 {
		t.Fatal("linking must not settle the execution")
	}

	if _, err := settleSweepOnce(t, fixture); err != nil {
		t.Fatalf("replay settlement link: %v", err)
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_transaction_links
		 WHERE evm_sweep_leg_execution_id = ?
	`, prepared.ExecutionID); got != 1 {
		t.Fatalf("replayed settlement wrote %d links, want 1", got)
	}
}

func TestEVMSweepSettlementWaitsForCanonicalFeePosting(t *testing.T) {
	t.Parallel()
	fixture, prepared := seedBroadcastSweep(t)
	transactionID := seedSweepCanonicalTransaction(
		t, fixture, prepared.TxHash, "detected",
	)
	if _, err := settleSweepOnce(t, fixture); err != nil {
		t.Fatalf("link sweep transaction: %v", err)
	}

	source := strings.ToLower(*fixture.wallet.Address)
	confirmSweepCanonicalTransaction(t, fixture, transactionID, source, "21000")

	result, err := settleSweepOnce(t, fixture)
	if err != nil {
		t.Fatalf("settle confirmed sweep without a fee posting: %v", err)
	}
	if result.Settled {
		t.Fatal("settlement consumed the hold before canonical ingestion posted the fee")
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE id = ? AND status = 'active'
	`, fixture.reservation.ID); got != 1 {
		t.Fatal("fee hold must stay active until its exact posting exists")
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_nonce_allocations
		 WHERE evm_sweep_leg_execution_id = ? AND status = 'broadcast'
	`, prepared.ExecutionID); got != 1 {
		t.Fatal("nonce allocation must not be confirmed before settlement")
	}
}

func TestEVMSweepSettlementRejectsForeignSender(t *testing.T) {
	t.Parallel()
	fixture, prepared := seedBroadcastSweep(t)
	transactionID := seedSweepCanonicalTransaction(
		t, fixture, prepared.TxHash, "detected",
	)
	if _, err := settleSweepOnce(t, fixture); err != nil {
		t.Fatalf("link sweep transaction: %v", err)
	}
	confirmSweepCanonicalTransaction(
		t, fixture, transactionID,
		"0x"+strings.Repeat("c", 40), "21000",
	)

	_, err := settleSweepOnce(t, fixture)
	if !errors.Is(err, evmsweep.ErrSweepSettlementConflict) {
		t.Fatalf("foreign sender settlement error = %v, want conflict", err)
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE id = ? AND status = 'active'
	`, fixture.reservation.ID); got != 1 {
		t.Fatal("a contradicted sender must leave the hold untouched")
	}
}

func TestEVMSweepSettlementIgnoresUnwiredNetworks(t *testing.T) {
	t.Parallel()
	fixture, prepared := seedBroadcastSweep(t)
	seedSweepCanonicalTransaction(t, fixture, prepared.TxHash, "detected")

	_, err := fixture.store.SettleNextCanonicalSweep(
		t.Context(), sweepSettlementWorker, []uuid.UUID{uuid.New()},
	)
	if !errors.Is(err, evmsweep.ErrNoSweepSettlement) {
		t.Fatalf("unwired settlement error = %v, want no work", err)
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_transaction_links
	`); got != 0 {
		t.Fatal("an unwired worker must not link another runtime's sweep")
	}
}

// Confirmed before the lane links it: the confirming step links it and posts the credit, once; the lane settles.
func TestEVMSweepConfirmedBeforeItsLaneLinksItIsCreditedOnceAndSettles(t *testing.T) {
	t.Parallel()
	fixture, prepared := seedBroadcastSweep(t)
	const principalAtomic = "500000000000000000"
	const feeAtomic = "21000000000000"
	writeSweepCanonicalTransfer(t, fixture, prepared.TxHash, principalAtomic, feeAtomic)

	advanceConfirmationCheckpoint(
		t, fixture.db, fixture.checkpoint.ID,
		fixture.block.Position+2, fixture.block.Position+2,
	)
	processor, err := confirmationworker.NewProcessor(
		fixture.db, "late-link-confirmation-worker",
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := processor.ProcessNext(
		context.Background(), fixture.asset.BlockchainID, confirmationTestStream,
	); err != nil {
		t.Fatalf("confirm the sweep transfer before it is linked: %v", err)
	}
	var transaction models.ChainTransaction
	if err := fixture.db.First(&transaction, "blockchain_id = ? AND tx_hash = ?",
		fixture.asset.BlockchainID, prepared.TxHash).Error; err != nil {
		t.Fatal(err)
	}
	if transaction.State != models.ChainTransactionStateConfirmed {
		t.Fatalf("transaction state = %s, want confirmed before the first settle",
			transaction.State)
	}

	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_transaction_links
		 WHERE evm_sweep_leg_execution_id = ? AND chain_transaction_id = ?
	`, prepared.ExecutionID, transaction.ID); got != 1 {
		t.Fatalf("%d links after the confirming step, want the one it wrote", got)
	}

	result, err := settleSweepOnce(t, fixture)
	if err != nil {
		t.Fatalf("the first settlement of a healthy confirmed sweep failed: %v", err)
	}
	if result.Linked || !result.Settled || result.ChainTransactionID != transaction.ID {
		t.Fatalf("settlement result = %+v, want the already linked transaction settled in one pass", result)
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_leg_executions
		 WHERE id = ? AND status = 'settled'
	`, prepared.ExecutionID); got != 1 {
		t.Fatal("the leg did not reach settled")
	}

	if err := processor.ProcessNext(
		context.Background(), fixture.asset.BlockchainID, confirmationTestStream,
	); err != nil && !errors.Is(err, confirmationworker.ErrNoTransaction) {
		t.Fatalf("re-drain the linked transaction: %v", err)
	}
	credits := sweepScalar(t, fixture.db, `
		SELECT count(*)
		  FROM project_asset_postings AS posting
		  JOIN chain_effects AS effect ON effect.id = posting.chain_effect_id
		  JOIN chain_events AS event
		    ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
		 WHERE event.chain_transaction_id = ? AND posting.direction = 'credit'
	`, transaction.ID)
	if credits != 1 {
		t.Fatalf("treasury credit postings = %d, want exactly 1: the confirming step posts it, a re-drain never doubles it",
			credits)
	}

	if _, err := settleSweepOnce(t, fixture); !errors.Is(err, evmsweep.ErrNoSweepSettlement) {
		t.Fatalf("replayed settlement error = %v, want no work", err)
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_fee_settlements AS settlement
		 JOIN evm_sweep_fee_reservations AS reservation
		   ON reservation.id = settlement.fee_reservation_id
		 WHERE reservation.id = ?
	`, fixture.reservation.ID); got != 1 {
		t.Fatalf("fee settlements = %d, want exactly 1", got)
	}
}

// Past its hold a leg settles at the chain's fee and names the excess at the deposit wallet; run as the lane's role.
func TestAnEVMSweepFeePastItsHoldSettlesAndNamesTheOverrun(t *testing.T) {
	t.Parallel()
	fixture, prepared := seedBroadcastSweepChargedPastItsHold(t)

	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := evmsweep.NewExecutionStore(runtime, sweepPolicySet(t, fixture.asset), fixture.resolver)
		if err != nil {
			t.Fatal(err)
		}
		result, err := store.SettleNextCanonicalSweep(
			t.Context(), sweepSettlementWorker, []uuid.UUID{fixture.asset.BlockchainID})
		if err != nil || !result.Settled || !result.ItemSettled {
			t.Fatalf("settle = %+v, %v; want the leg and its item settled at the chain's fee", result, err)
		}
	})
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_fee_reservations WHERE id = ? AND status = 'consumed'
	`, fixture.reservation.ID); got != 1 {
		t.Fatal("the hold was not consumed by the fee the chain charged")
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*)
		  FROM treasury_incidents AS incident
		  JOIN chain_transactions AS spent ON spent.id = incident.chain_transaction_id
		  JOIN evm_sweep_fee_settlements AS settlement ON settlement.fee_reservation_id = ?
		 WHERE spent.tx_hash = ? AND incident.kind = 'fee_hold_overrun'
		   AND incident.wallet_id = ? AND incident.chain_asset_id = ?
		   AND incident.amount = ?::numeric - settlement.amount
	`, fixture.reservation.ID, prepared.TxHash, *fixture.wallet.WalletID, fixture.asset.NativeAssetID,
		fixture.reservation.Amount.String()); got != 1 {
		t.Fatal("no incident names the one wei past the hold at the deposit wallet that paid it")
	}
}

// Past the hold only beside the incident naming exactly this leg's excess; Go classifies the refusal by its message.
func TestTheSchemaChargesASweepFeePastItsHoldOnlyBesideItsIncident(t *testing.T) {
	t.Parallel()
	fixture, prepared := seedBroadcastSweepChargedPastItsHold(t)
	var charge struct {
		PostingID     uuid.UUID `gorm:"column:posting_id"`
		TransactionID uuid.UUID `gorm:"column:transaction_id"`
		Amount        string    `gorm:"column:amount"`
		Excess        string    `gorm:"column:excess"`
	}
	if err := fixture.db.Raw(`
		SELECT posting.id AS posting_id, event.chain_transaction_id AS transaction_id,
		       posting.amount::text AS amount, (hold.amount - posting.amount)::text AS excess
		  FROM project_asset_postings AS posting
		  JOIN chain_effects AS effect ON effect.id = posting.chain_effect_id
		  JOIN chain_events AS event ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
		  JOIN evm_sweep_fee_reservations AS hold ON hold.id = ?
		 WHERE event.tx_id = ? AND posting.role = 'network_fee'`,
		fixture.reservation.ID, prepared.TxHash).Scan(&charge).Error; err != nil ||
		charge.PostingID == uuid.Nil || !strings.HasPrefix(charge.Excess, "-") {
		t.Fatalf("load the fee posting past its hold: %+v, %v", charge, err)
	}
	// The incident and the charge share a transaction, so a refused charge takes its incident with it.
	charged := func(excess string) error {
		return fixture.db.Transaction(func(tx *gorm.DB) error {
			if excess != "" {
				if err := tx.Exec(`
					INSERT INTO treasury_incidents (
						blockchain_id, chain_transaction_id, wallet_id, chain_asset_id, amount, kind
					) VALUES (?, ?, ?, ?, ?::numeric, 'fee_hold_overrun')`,
					fixture.asset.BlockchainID, charge.TransactionID, *fixture.wallet.WalletID,
					fixture.asset.NativeAssetID, excess).Error; err != nil {
					t.Fatalf("raise the incident: %v", err)
				}
			}
			return tx.Exec(`
				INSERT INTO evm_sweep_fee_settlements (
					id, fee_reservation_id, evm_sweep_leg_execution_id, project_asset_posting_id, blockchain_id,
					amount, settled_by, settled_at, created_at
				) VALUES (gen_random_uuid(), ?, ?, ?, ?, ?::numeric, 'schema-test', now(), now())`,
				fixture.reservation.ID, prepared.ExecutionID, charge.PostingID, fixture.asset.BlockchainID,
				charge.Amount).Error
		})
	}

	testutil.RequireRefusal(t, charged(""), "23514", sweepFeeSettlementCeilingMessage,
		"charge a fee past its hold that no incident names")
	testutil.RequireRefusal(t, charged(charge.Excess+"1"), "23514", sweepFeeSettlementCeilingMessage,
		"charge a fee past its hold beside an incident naming another excess")
	if err := charged(charge.Excess); err != nil {
		t.Fatalf("charge the fee beside the incident naming its excess %s: %v", charge.Excess, err)
	}
	// That charged the only planned leg: the item's next write is refused until the hold is consumed beside it.
	testutil.RequireRefusal(t, fixture.db.Exec(`UPDATE evm_sweep_items SET updated_at = clock_timestamp() WHERE id = ?`,
		fixture.item.ID).Error, "23514", "consumed exactly when every planned leg has charged its fee",
		"write the item of a fully charged hold that is still active")
}

const sweepFeeSettlementCeilingMessage = "EVM sweep fee settlements exceed their reserved maximum"

// A broadcast native sweep whose confirmed fee is one wei past its hold.
func seedBroadcastSweepChargedPastItsHold(t *testing.T) (preparedFixture, evmsweep.PreparedSweepAttempt) {
	t.Helper()
	fixture, prepared := seedBroadcastSweep(t)
	overrun := new(big.Int).Add(fixture.plan.MaximumFeeAtomic.Coefficient(), big.NewInt(1))
	writeSweepCanonicalTransfer(
		t, fixture, prepared.TxHash, "500000000000000000", overrun.String(),
	)
	advanceConfirmationCheckpoint(
		t, fixture.db, fixture.checkpoint.ID,
		fixture.block.Position+2, fixture.block.Position+2,
	)
	processor, err := confirmationworker.NewProcessor(
		fixture.db, "fee-ceiling-confirmation-worker",
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := processor.ProcessNext(
		context.Background(), fixture.asset.BlockchainID, confirmationTestStream,
	); err != nil {
		t.Fatalf("confirm the sweep transfer: %v", err)
	}
	return fixture, prepared
}

func TestEVMSweepSettlementLinkRejectsForeignEvidence(t *testing.T) {
	t.Parallel()
	fixture, prepared := driveSweepToReconciliation(t)

	err := fixture.db.Exec(`
		INSERT INTO evm_sweep_transaction_links (
			id, evm_sweep_leg_execution_id, signed_transaction_intent_id,
			chain_transaction_id, blockchain_id, tx_hash,
			source_address, destination_address, linked_by, linked_at, created_at
		) SELECT gen_random_uuid(), ?, ?, gen_random_uuid(), ?, ?,
		         ?, ?, 'settlement-test', db_time.now, db_time.now
		    FROM (SELECT clock_timestamp() AS now) AS db_time
	`, prepared.ExecutionID, prepared.SignedIntentID,
		fixture.asset.BlockchainID, prepared.TxHash,
		strings.ToLower(*fixture.wallet.Address), sweepTreasuryAddress).Error
	if err == nil {
		t.Fatal("link insert must be refused for a non-broadcast execution")
	}
	// The intent hash and addresses are the fixture's own, so only the non-broadcast status can refuse this.
	if !strings.Contains(err.Error(), "only a broadcast EVM sweep execution can be linked") {
		t.Fatalf("insert was refused for the wrong reason: %v", err)
	}
}

func TestEVMSweepTransactionLinksAreImmutable(t *testing.T) {
	t.Parallel()
	fixture, prepared := seedBroadcastSweep(t)
	seedSweepCanonicalTransaction(t, fixture, prepared.TxHash, "detected")
	if _, err := settleSweepOnce(t, fixture); err != nil {
		t.Fatalf("link the sweep transaction: %v", err)
	}
	for operation, err := range map[string]error{
		"update": fixture.db.Exec(`
			UPDATE evm_sweep_transaction_links SET linked_by = 'forged'
			 WHERE evm_sweep_leg_execution_id = ?`, prepared.ExecutionID).Error,
		"delete": fixture.db.Exec(`
			DELETE FROM evm_sweep_transaction_links
			 WHERE evm_sweep_leg_execution_id = ?`, prepared.ExecutionID).Error,
	} {
		if postgresCode(err) != "55000" ||
			!strings.Contains(err.Error(), "EVM sweep transaction links are immutable") {
			t.Fatalf("link %s error = %v, want 55000 naming the immutability guard", operation, err)
		}
	}
}
