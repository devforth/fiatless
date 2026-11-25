package repositories_test

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"testing"

	"fiatless/internal/confirmationworker"
	"fiatless/internal/evmoutbound"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type payoutBesideSweep struct {
	withdrawalID  uuid.UUID
	transactionID uuid.UUID
}

// A real EVM payout on the sweep's network, claimed, signed and accepted, then seen in the sweep's block.
func broadcastPayoutBesideSweep(t *testing.T, sweep sweepReorgFixture) payoutBesideSweep {
	t.Helper()
	db := sweep.db
	var nativeAssetID uuid.UUID
	if err := db.Raw(`SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'`,
		sweep.blockchainID).Row().Scan(&nativeAssetID); err != nil {
		t.Fatalf("load the native asset: %v", err)
	}
	// The payout lane claims and signs only against a scanner at the head.
	advanceConfirmationCheckpoint(t, db, sweep.checkpointID, sweep.blockPosition+3, sweep.blockPosition+2)
	var latest int64
	if err := db.Raw(`SELECT max(revision) FROM asset_allowlist_revisions WHERE blockchain_id = ?`,
		sweep.blockchainID).Row().Scan(&latest); err != nil {
		t.Fatal(err)
	}
	adoptSweepAllowlistRevision(t, db, outboundAssetFixture{BlockchainID: sweep.blockchainID}, latest)
	claimed, err := claimTreasuryPayout(t, db, outboundAssetFixture{BlockchainID: sweep.blockchainID, NativeAssetID: nativeAssetID})
	if err != nil || claimed == nil {
		t.Fatalf("claim the payout: %+v %v", claimed, err)
	}
	store, err := evmoutbound.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	position := sweep.blockPosition + 2
	prepared, err := store.PrepareSignedAttempt(context.Background(), claimed.Lease, sweepFixtureTreasurySigner(t),
		evmoutbound.SignedAttemptEstimate{
			ObservedPendingNonce: 0, ObservedBlockPosition: &position, GasLimit: 21_000,
			MaxPriorityFeePerGas: big.NewInt(1_000_000_000), MaxFeePerGas: big.NewInt(2_000_000_000),
			ProviderID: "reorg-freeze-node",
		})
	if err != nil {
		t.Fatalf("sign the payout: %v", err)
	}
	if err := store.AcceptBroadcast(context.Background(), prepared, prepared.TxHash); err != nil {
		t.Fatalf("accept the payout's send: %v", err)
	}

	var block struct {
		ID       uuid.UUID `gorm:"column:id"`
		Position int64     `gorm:"column:position"`
		Hash     string    `gorm:"column:block_hash"`
		PolicyID uuid.UUID `gorm:"column:policy_id"`
	}
	if err := db.Raw(`
		SELECT block.id, block.position, block.block_hash, head.policy_id
		  FROM chain_transactions AS sweep_tx
		  JOIN chain_events AS event ON event.chain_transaction_id = sweep_tx.id AND event.status = 'canonical'
		  JOIN chain_blocks AS block ON block.id = event.block_id
		  JOIN confirmation_policy_heads AS head ON head.blockchain_id = sweep_tx.blockchain_id
		 WHERE sweep_tx.id = ? LIMIT 1`, sweep.transactionID).Scan(&block).Error; err != nil || block.ID == uuid.Nil {
		t.Fatalf("load the sweep's block: %+v %v", block, err)
	}
	payout := payoutBesideSweep{withdrawalID: claimed.Lease.WithdrawalID, transactionID: uuid.New()}
	testutil.MustExec(t, db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state,
			succeeded, sender_address, effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count, remaining_confirmation_count, progress_percent,
			required_position, confirmation_calculated_at, scanner_stale, metadata, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, 'detected', TRUE, ?, ?, 1, 'count', 1, 0, 1, 0, ?, now(), FALSE, '{}'::jsonb,
			now(), now())`,
		payout.transactionID, sweep.blockchainID, prepared.TxHash, block.ID, block.Position, block.Hash,
		strings.ToLower(sweepTreasuryAddress), block.PolicyID, block.Position)
	testutil.MustExec(t, db, `
		INSERT INTO chain_events (
			id, blockchain_id, chain_transaction_id, block_id, block_position, block_hash, event_key, tx_id,
			event_kind, source, status, finality, allowlist_revision, event_time, metadata, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'evm_native_transfer', 'node', 'canonical', 'provisional', 1, now(),
			'{}'::jsonb, now(), now())`,
		uuid.New(), sweep.blockchainID, payout.transactionID, block.ID, block.Position, block.Hash,
		"evm:"+prepared.TxHash+":native:root", prepared.TxHash)
	return payout
}

// The scanner's rewind of these transactions in one transaction; it goes in id order, so either may come first.
func rewindTransactions(t *testing.T, db *gorm.DB, transactionIDs ...uuid.UUID) error {
	t.Helper()
	processor, err := confirmationworker.NewProcessor(db, "reorg-freeze-scanner")
	if err != nil {
		t.Fatal(err)
	}
	return db.Transaction(func(tx *gorm.DB) error {
		now := sweepReorgNow(t, db)
		if err := tx.Exec(`
			UPDATE chain_transactions
			   SET state = 'reverted', inclusion_block_id = NULL, inclusion_position = NULL,
			       inclusion_block_hash = NULL, current_confirmation_count = 0,
			       remaining_confirmation_count = required_confirmation_count, progress_percent = 0,
			       required_position = NULL, processed_position = NULL, confirmation_calculated_at = ?,
			       scanner_stale = true, scanner_lag = NULL, reverted_at = ?, updated_at = ?
			 WHERE id IN ?`, now, now, now, transactionIDs).Error; err != nil {
			return err
		}
		for _, transactionID := range transactionIDs {
			if err := processor.ReverseReorgTx(context.Background(), tx, transactionID, now); err != nil {
				return err
			}
		}
		return tx.Model(&models.ChainEvent{}).Where("chain_transaction_id IN ?", transactionIDs).
			Updates(map[string]any{"status": models.ChainEventStatusOrphaned,
				"finality": models.ChainFinalityProvisional, "updated_at": now}).Error
	})
}

type reorgFreezeState struct {
	Payout  string `gorm:"column:payout"`
	Sweep   string `gorm:"column:sweep"`
	Account string `gorm:"column:account"`
}

func readReorgFreezeState(t *testing.T, sweep sweepReorgFixture, payout payoutBesideSweep) reorgFreezeState {
	t.Helper()
	var state reorgFreezeState
	if err := sweep.db.Raw(`
		SELECT COALESCE((SELECT string_agg(status, ',') FROM outbound_canonical_reorg_cases
		                  WHERE withdrawal_id = ?), '-') AS payout,
		       COALESCE((SELECT string_agg(status, ',') FROM evm_sweep_canonical_reorg_cases
		                  WHERE evm_sweep_leg_execution_id = ?), '-') AS sweep,
		       (SELECT status FROM project_asset_accounts WHERE id = ?) AS account`,
		payout.withdrawalID, sweep.executionID, sweep.accountID).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	return state
}

// Both cases freeze the network's native account, in either order or in one rewind, and it thaws only once both end.
func TestAPayoutAndASweepOrphanedOnOneNetworkShareTheFreeze(t *testing.T) {
	t.Parallel()
	type scenario struct{ oneRewind, sweepFreezesFirst, sweepBackFirst bool }
	var scenarios []scenario
	for _, oneRewind := range []bool{true, false} {
		for _, sweepFreezesFirst := range []bool{true, false} {
			for _, sweepBackFirst := range []bool{true, false} {
				scenarios = append(scenarios, scenario{oneRewind, sweepFreezesFirst, sweepBackFirst})
			}
		}
	}
	for _, tc := range scenarios {
		name := fmt.Sprintf("one rewind=%v, the sweep freezes first=%v, the sweep back first=%v",
			tc.oneRewind, tc.sweepFreezesFirst, tc.sweepBackFirst)
		t.Run(name, func(t *testing.T) {
			sweep := settleSweepForReorg(t)
			payout := broadcastPayoutBesideSweep(t, sweep)
			// The scanner and the confirmation lane write as the runtime role.
			testutil.WithPostgresRole(t, sweep.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				lane := sweep
				lane.db = runtime
				order := []uuid.UUID{payout.transactionID, sweep.transactionID}
				if tc.sweepFreezesFirst {
					order[0], order[1] = order[1], order[0]
				}
				if tc.oneRewind {
					if err := rewindTransactions(t, runtime, order...); err != nil {
						t.Fatalf("one rewind over the payout and the sweep: %v", err)
					}
				} else {
					for _, transactionID := range order {
						if err := rewindTransactions(t, runtime, transactionID); err != nil {
							t.Fatalf("the rewind of %s beside the other's open case: %v", transactionID, err)
						}
					}
				}
				if state := readReorgFreezeState(t, sweep, payout); state != (reorgFreezeState{"open", "open", "frozen"}) {
					t.Fatalf("after the rewinds = %+v, want both cases open and the native account frozen", state)
				}

				first, second := payout.transactionID, sweep.transactionID
				want := reorgFreezeState{"resolved", "open", "frozen"}
				if tc.sweepBackFirst {
					first, second = second, first
					want = reorgFreezeState{"open", "resolved", "frozen"}
				}
				reappearTransactionAt(t, lane, first, sweep.blockPosition+4)
				if state := readReorgFreezeState(t, sweep, payout); state != want {
					t.Fatalf("with one case ended = %+v, want %+v: the other case still owns the freeze", state, want)
				}
				reappearTransactionAt(t, lane, second, sweep.blockPosition+5)
			})
			if state := readReorgFreezeState(t, sweep, payout); state != (reorgFreezeState{"resolved", "resolved", "active"}) {
				t.Fatalf("with both cases ended = %+v, want the native account active", state)
			}
		})
	}
}

// A freeze under either reorg word needs an open case of either kind, and an account such a case fences stays frozen.
func TestAReorgFreezeUnderEitherWordNeedsAnOpenCaseOfEitherKind(t *testing.T) {
	t.Parallel()
	sweep := settleSweepForReorg(t)
	setAccount := func(status, reason any) error {
		return sweep.db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec(`
				UPDATE project_asset_accounts
				   SET status = ?, status_reason_code = ?, lock_version = lock_version + 1,
				       updated_at = clock_timestamp()
				 WHERE id = ?`, status, reason, sweep.accountID).Error; err != nil {
				return err
			}
			return tx.Exec("SET CONSTRAINTS ALL IMMEDIATE").Error
		})
	}
	for _, reason := range []string{"outbound_canonical_reorg", "evm_sweep_canonical_reorg"} {
		testutil.RequireRefusal(t, setAccount("frozen", reason), "23514",
			"canonical reorg account freeze requires an unresolved ownership link", "a "+reason+" freeze nobody owns")
	}
	reorgSweepTransaction(t, sweep)
	testutil.RequireRefusal(t, setAccount("active", nil), "55000",
		"account with an unresolved canonical reorg owner must remain fail-closed frozen",
		"thawing an account an open sweep case fences")
}

// A payout's case that ends last must thaw what it owned last, even under the sweep's word.
func TestAPayoutCaseEndingLastMustThawTheSweepsFreeze(t *testing.T) {
	t.Parallel()
	sweep := settleSweepForReorg(t)
	payout := broadcastPayoutBesideSweep(t, sweep)
	if err := rewindTransactions(t, sweep.db, sweep.transactionID); err != nil {
		t.Fatalf("the sweep's rewind: %v", err)
	}
	if err := rewindTransactions(t, sweep.db, payout.transactionID); err != nil {
		t.Fatalf("the payout's rewind: %v", err)
	}
	reappearTransactionAt(t, sweep, sweep.transactionID, sweep.blockPosition+4)
	if state := readReorgFreezeState(t, sweep, payout); state != (reorgFreezeState{"open", "resolved", "frozen"}) {
		t.Fatalf("with the sweep's case ended = %+v, want the payout's case alone holding the freeze", state)
	}
	// The payout's transaction back and confirmed, and its case ended without the thaw.
	err := sweep.db.Transaction(func(tx *gorm.DB) error {
		for _, statement := range []string{
			`UPDATE chain_events SET status = 'canonical', finality = 'confirmed', updated_at = clock_timestamp()
			  WHERE chain_transaction_id = @id`,
			`UPDATE chain_transactions AS transaction
			    SET state = 'confirmed', reverted_at = NULL, confirmed_at = clock_timestamp(),
			        inclusion_block_id = event.block_id, inclusion_position = event.block_position,
			        inclusion_block_hash = event.block_hash, current_confirmation_count = 1,
			        remaining_confirmation_count = 0, progress_percent = 100, scanner_stale = false,
			        confirmation_calculated_at = clock_timestamp(), updated_at = clock_timestamp()
			   FROM chain_events AS event
			  WHERE transaction.id = @id AND event.chain_transaction_id = @id`,
			`UPDATE outbound_canonical_reorg_cases
			    SET status = 'reappeared', reappeared_at = clock_timestamp(), updated_at = clock_timestamp()
			  WHERE withdrawal_id = @withdrawal`,
			`UPDATE outbound_canonical_reorg_cases
			    SET status = 'resolved', resolved_at = clock_timestamp(), updated_at = clock_timestamp()
			  WHERE withdrawal_id = @withdrawal`,
		} {
			if err := tx.Exec(statement, map[string]any{
				"id": payout.transactionID, "withdrawal": payout.withdrawalID,
			}).Error; err != nil {
				return err
			}
		}
		return tx.Exec("SET CONSTRAINTS ALL IMMEDIATE").Error
	})
	testutil.RequireRefusal(t, err, "55000", "a resolved canonical reorg case must thaw the accounts only it froze",
		"a payout's case ending over the sweep's freeze without thawing it")
}
