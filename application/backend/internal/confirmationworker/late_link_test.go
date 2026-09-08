package confirmationworker

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/dbclock"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

const lateLinkStream = "live:tron:canonical:v1"

// lateLinkFixture is a CONFIRMED transaction carrying two effects: one credit
// to a project's deposit wallet, and one debit at an address nobody controls.
// The project visibility link — the last join every ownership branch needs —
// is deliberately absent, which is the state a linking lane leaves behind when
// it is down for the window in which the transaction confirms.
type lateLinkFixture struct {
	db             *gorm.DB
	blockchainID   uuid.UUID
	assetID        uuid.UUID
	transactionID  uuid.UUID
	ownedEffectID  uuid.UUID
	depositAddress string
}

// TestConfirmedTransactionMaterializesAnEffectItsLinkArrivedTooLateFor is the
// regression for a permanent, silent loss.
//
// Effects used to materialize only at the detected→confirmed transition, and
// nothing ever revisited a confirmed transaction. An ownership link that
// appeared one second after confirmation therefore attributed nothing: the
// credit was never posted, no error was raised, and no later pass existed to
// notice. For a sweep that is the treasury's own principal.
//
// The foreign effect in the fixture is load-bearing in the other direction. It
// can never be posted, so a claim predicate that asks "is anything unposted"
// rather than "is anything OWNED and unposted" re-claims this transaction on
// every drain forever, and the worker stops making progress on real work.
func TestConfirmedTransactionMaterializesAnEffectItsLinkArrivedTooLateFor(t *testing.T) {
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	processor, err := NewProcessor(fixture.db, "late-link-test")
	if err != nil {
		t.Fatal(err)
	}

	if err := processor.ProcessNext(
		t.Context(), fixture.blockchainID, lateLinkStream,
	); !errors.Is(err, ErrNoTransaction) {
		t.Fatalf("claim with no ownership link = %v, want ErrNoTransaction", err)
	}
	if count := chainEffectPostings(t, fixture); count != 0 {
		t.Fatalf("chain-effect postings before the link = %d, want 0", count)
	}

	linkTransactionToProject(t, fixture)

	if err := processor.ProcessNext(
		t.Context(), fixture.blockchainID, lateLinkStream,
	); err != nil {
		t.Fatalf("materialize after the link appeared: %v", err)
	}

	var posted []struct {
		ChainEffectID uuid.UUID       `gorm:"column:chain_effect_id"`
		AccountID     uuid.UUID       `gorm:"column:project_asset_account_id"`
		Direction     string          `gorm:"column:direction"`
		Amount        decimal.Decimal `gorm:"column:amount"`
		Role          string          `gorm:"column:role"`
	}
	if err := fixture.db.Raw(`
		SELECT chain_effect_id, project_asset_account_id, direction, amount, role
		  FROM project_asset_postings
		 WHERE source_type = 'chain_effect'
		 ORDER BY chain_effect_id
	`).Scan(&posted).Error; err != nil {
		t.Fatalf("read the materialized postings: %v", err)
	}
	if len(posted) != 1 {
		t.Fatalf("chain-effect postings = %d, want exactly one: %+v", len(posted), posted)
	}
	if posted[0].ChainEffectID != fixture.ownedEffectID {
		t.Fatalf("posted effect = %s, want the owned one %s",
			posted[0].ChainEffectID, fixture.ownedEffectID)
	}
	if posted[0].Direction != "credit" || posted[0].Role != "chain_effect" ||
		!posted[0].Amount.Equal(decimal.RequireFromString("12.5")) {
		t.Fatalf("posting = %+v, want a 12.5 chain_effect credit", posted[0])
	}

	// A third pass must find nothing left to do. The foreign effect is still
	// unposted and must stay that way without keeping the transaction claimable.
	if err := processor.ProcessNext(
		t.Context(), fixture.blockchainID, lateLinkStream,
	); !errors.Is(err, ErrNoTransaction) {
		t.Fatalf("re-claim after materializing = %v, want ErrNoTransaction", err)
	}
	if count := chainEffectPostings(t, fixture); count != 1 {
		t.Fatalf("chain-effect postings after a third pass = %d, want 1", count)
	}

	// Exactly-once is the database's property, not the worker's. A second
	// posting for the same effect is refused by name even when it is written
	// directly, so no path — retry, replica or future caller — can invent one.
	err = fixture.db.Exec(`
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, project_id, blockchain_id, chain_asset_id,
			direction, amount, raw_amount, role, source_type, chain_effect_id,
			created_by, effective_at, created_at
		) VALUES (?, ?, ?, ?, ?, 'credit', 12.5::numeric, '12.5', 'chain_effect',
			'chain_effect', ?, 'late-link-test', now(), now())`,
		uuid.New(), posted[0].AccountID, defaultProjectID, fixture.blockchainID,
		fixture.assetID, fixture.ownedEffectID).Error
	if err == nil || !strings.Contains(err.Error(), "uq_project_asset_postings_effect") {
		t.Fatalf("duplicate effect posting = %v, want uq_project_asset_postings_effect", err)
	}
}

// TestLateMaterializationPostsOnceUnderConcurrentWorkers races the write
// itself, not just the claim.
//
// Half the goroutines take the production path, where SKIP LOCKED on the
// transaction row already keeps replicas apart. The other half call
// materialization directly in their own transactions, with no such lock
// between them — which is the only arrangement that asks the database rather
// than the worker whether a second posting is possible.
func TestLateMaterializationPostsOnceUnderConcurrentWorkers(t *testing.T) {
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	linkTransactionToProject(t, fixture)

	var transaction models.ChainTransaction
	if err := fixture.db.First(&transaction, "id = ?", fixture.transactionID).Error; err != nil {
		t.Fatalf("load the confirmed transaction: %v", err)
	}

	const workers = 6
	errs := make([]error, workers)
	var start, done sync.WaitGroup
	start.Add(1)
	for index := range workers {
		processor, err := NewProcessor(fixture.db, "late-link-worker-"+string(rune('a'+index)))
		if err != nil {
			t.Fatal(err)
		}
		unlocked := index%2 == 1
		done.Add(1)
		go func() {
			defer done.Done()
			start.Wait()
			if !unlocked {
				errs[index] = processor.ProcessNext(
					context.Background(), fixture.blockchainID, lateLinkStream)
				return
			}
			errs[index] = fixture.db.Transaction(func(tx *gorm.DB) error {
				now, err := dbclock.Wall(tx)
				if err != nil {
					return err
				}
				return processor.materializeConfirmedEffects(
					context.Background(), tx, &transaction, now)
			})
		}()
	}
	start.Done()
	done.Wait()

	materialized := 0
	for index, err := range errs {
		switch {
		case err == nil:
			materialized++
		case errors.Is(err, ErrNoTransaction):
		default:
			t.Fatalf("worker %d: %v", index, err)
		}
	}
	if materialized < workers/2 {
		t.Fatalf("workers that ran materialization = %d, want at least %d",
			materialized, workers/2)
	}
	if count := chainEffectPostings(t, fixture); count != 1 {
		t.Fatalf("chain-effect postings after %d concurrent workers = %d, want 1",
			workers, count)
	}
}

// linkTransactionToProject writes the row the canonical writer writes, not the
// compatibility table the ownership query reads: the arm is only reachable in a
// real deployment if the production writer's own insert satisfies it, and that
// insert is mirrored into the compatibility table by a trigger.
func linkTransactionToProject(t *testing.T, fixture lateLinkFixture) {
	t.Helper()
	mustExec(t, fixture.db, `
		INSERT INTO project_chain_transaction_roles (
			project_id, chain_transaction_id, blockchain_id, role, created_at
		) VALUES (?, ?, ?, 'deposit', now())`,
		defaultProjectID, fixture.transactionID, fixture.blockchainID)
}

func chainEffectPostings(t *testing.T, fixture lateLinkFixture) int {
	t.Helper()
	var count int
	if err := fixture.db.Raw(`
		SELECT count(*) FROM project_asset_postings WHERE source_type = 'chain_effect'
	`).Row().Scan(&count); err != nil {
		t.Fatalf("count the chain-effect postings: %v", err)
	}
	return count
}

func seedConfirmedTransactionWithoutVisibility(t *testing.T) lateLinkFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)

	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	assetID := provisioning.DeriveCanonicalAssetID(blockchainID, "native")
	// Tron base58check, because it is case significant: an ownership predicate
	// that folded case could not match these back.
	const (
		treasuryAddress = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
		depositAddress  = "TLyqzVGLV1srkB7dToTAEqgDSfPtXRJZYH"
		foreignAddress  = "TWd4WrZ9wn84f5x1hZhL4DHvk738ns5jwb"
	)

	mustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol, is_active)
		VALUES (?, ?, 'Tronix', 'TRX', true)`, coinID, "trx-"+suffix)
	mustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Tron', 'TRX', ?, true)`, chainID, "tron-"+suffix, coinID)
	mustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'Late link materialization test', 'TRX', ?)`,
		blockchainID, chainID, string(models.TronTestnetNile))

	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "tron", Reference: "0xcd8690dc",
		NativeDecimals: 6, RequiredConfirmations: 1,
		ProvisioningReason: "late link materialization test", VerificationSource: "test",
	}}, "late-link-test"); err != nil {
		t.Fatalf("provision the canonical Tron configuration: %v", err)
	}

	blockHash := "0x" + strings.Repeat("7a", 32)
	blockID := uuid.New()
	mustExec(t, db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, 1, ?, ?, now(), 'canonical', 'finalized', now(), now())`,
		blockID, blockchainID, blockHash, "0x"+strings.Repeat("7b", 32))
	mustExec(t, db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id,
			last_block_hash, allowlist_revision, version, observed_position,
			observed_hash, node_heads_observed_at, last_successful_scan_at,
			scanner_stale, scanner_lag, created_at, updated_at
		) VALUES (?, ?, ?, 2, ?, ?, 1, 1, 1, ?, now(), now(), false, 0, now(), now())`,
		uuid.New(), blockchainID, lateLinkStream, blockID, blockHash, blockHash)

	metaID, walletID := uuid.New(), uuid.New()
	mustExec(t, db, `
		INSERT INTO wallet_meta (id, main_wallet, blockchain_id)
		VALUES (?, ?, ?)`, metaID, treasuryAddress, blockchainID)
	mustExec(t, db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path,
			created_at, updated_at)
		VALUES (?, ?, ?, 1, ?, now(), now())`,
		walletID, depositAddress, metaID, "m/44'/195'/0'/0/1")
	mustExec(t, db, `
		INSERT INTO deposit_wallets (
			id, project_id, blockchain_id, wallet_id, external_id,
			requested_address_type, actual_address_type, address, status,
			history_sync_status, history_sync_completed_at, max_attempts,
			next_attempt_at, requested_by, completed_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, 'tron_base58check', 'tron_base58check', ?,
			'active', 'completed', now() - interval '2 minutes', 10, NULL,
			'late-link-test', now() - interval '2 minutes',
			now() - interval '3 minutes', now() - interval '2 minutes')`,
		uuid.New(), defaultProjectID, blockchainID, walletID,
		"late-link-"+suffix, depositAddress)

	var policyID uuid.UUID
	var required, version int
	if err := db.Raw(`
		SELECT head.policy_id, policy.required_confirmation_count, policy.version
		  FROM confirmation_policy_heads AS head
		  JOIN confirmation_policies AS policy ON policy.id = head.policy_id
		 WHERE head.blockchain_id = ?
	`, blockchainID).Row().Scan(&policyID, &required, &version); err != nil {
		t.Fatalf("load the confirmation policy head: %v", err)
	}

	txID, eventID, ownedEffectID := uuid.New(), uuid.New(), uuid.New()
	txHash := "0x" + strings.Repeat("3e", 32)
	mustExec(t, db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, succeeded, effective_policy_id,
			effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, processed_position,
			scanner_lag, created_at, updated_at
		) VALUES (?, ?, ?, ?, 1, ?, 'detected', true, ?, ?, 'count', ?, 0, ?, 0,
			NULL, now(), false, 1, 0, now(), now())`,
		txID, blockchainID, txHash, blockID, blockHash,
		policyID, version, required, required)
	// Confirm it the way the worker does, with an UPDATE. canonicality_generation
	// is database-owned and only advances on a real state TRANSITION, so a row
	// inserted straight into `confirmed` has generation 0 — a state production
	// never produces, and one the outbox rightly refuses to describe.
	mustExec(t, db, `
		UPDATE chain_transactions
		   SET state = 'confirmed', confirmed_at = now(),
		       current_confirmation_count = required_confirmation_count,
		       remaining_confirmation_count = 0, progress_percent = 100,
		       confirmation_calculated_at = now(), updated_at = now()
		 WHERE id = ?`, txID)
	mustExec(t, db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash,
			chain_transaction_id, event_key, tx_id, event_kind, source, status,
			finality, allowlist_revision, event_time, created_at, updated_at
		) VALUES (?, ?, ?, 1, ?, ?, ?, ?, 'tron_transfer', 'node',
			'canonical', 'confirmed', 1, now(), now(), now())`,
		eventID, blockchainID, blockID, blockHash, txID,
		"tron:"+txHash+":transfer", txHash)

	// 12.5 in, 3.75 out at an address nobody controls. The two amounts differ so
	// a posting attributed to the wrong effect cannot pass as the right one.
	mustExec(t, db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind
		) VALUES (?, ?, ?, ?, 0, ?, ?, ?, 12.5::numeric, '12500000', 'balance_delta')`,
		ownedEffectID, blockchainID, eventID, "deposit:"+depositAddress,
		assetID, walletID, depositAddress)
	mustExec(t, db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind
		) VALUES (?, ?, ?, ?, 1, ?, NULL, ?, (-3.75)::numeric, '-3750000', 'balance_delta')`,
		uuid.New(), blockchainID, eventID, "sender:"+foreignAddress,
		assetID, foreignAddress)

	return lateLinkFixture{
		db: db, blockchainID: blockchainID, assetID: assetID,
		transactionID: txID, ownedEffectID: ownedEffectID,
		depositAddress: depositAddress,
	}
}

// TestALateLinkedProjectIsAlsoNotified. The credit alone is not the whole
// obligation: the confirmation event was emitted when the transaction
// confirmed, for whoever was visible THEN, so a project whose ownership link
// arrived afterwards got the money in its ledger and no notification that
// anything happened. Re-emitting is safe because the outbox deduplicates per
// transaction, status, scope and project.
func TestALateLinkedProjectIsAlsoNotified(t *testing.T) {
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	processor, err := NewProcessor(fixture.db, "late-link-notify-test")
	if err != nil {
		t.Fatal(err)
	}
	linkTransactionToProject(t, fixture)

	if err := processor.ProcessNext(
		t.Context(), fixture.blockchainID, lateLinkStream,
	); err != nil {
		t.Fatalf("materialize after the link appeared: %v", err)
	}

	var events int64
	if err := fixture.db.Raw(`
		SELECT count(*) FROM outbox_events
		 WHERE aggregate_id = ? AND event_type = 'transaction.confirmed'
	`, fixture.transactionID.String()).Scan(&events).Error; err != nil {
		t.Fatal(err)
	}
	if events != 1 {
		t.Fatalf("the late-linked project has %d confirmation events, want exactly 1", events)
	}

	// Running again must not emit a second one.
	_ = processor.ProcessNext(t.Context(), fixture.blockchainID, lateLinkStream)
	if err := fixture.db.Raw(`
		SELECT count(*) FROM outbox_events
		 WHERE aggregate_id = ? AND event_type = 'transaction.confirmed'
	`, fixture.transactionID.String()).Scan(&events).Error; err != nil {
		t.Fatal(err)
	}
	if events != 1 {
		t.Fatalf("a second pass emitted %d events, want the outbox to deduplicate", events)
	}
}

// TestTheConfirmationEventCarriesWhatMoved. A merchant that receives
// transaction.confirmed and still has to call back to learn the amount is
// making exactly the round trip the event exists to remove. The amounts are
// scoped to the receiving project, because two projects can own different
// effects of one transaction and neither may see the other's.
func TestTheConfirmationEventCarriesWhatMoved(t *testing.T) {
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	processor, err := NewProcessor(fixture.db, "confirmed-payload-test")
	if err != nil {
		t.Fatal(err)
	}
	linkTransactionToProject(t, fixture)
	if err := processor.ProcessNext(
		t.Context(), fixture.blockchainID, lateLinkStream,
	); err != nil {
		t.Fatalf("materialize: %v", err)
	}

	var payload string
	if err := fixture.db.Raw(`
		SELECT payload::text FROM outbox_events
		 WHERE aggregate_id = ? AND event_type = 'transaction.confirmed'
	`, fixture.transactionID.String()).Scan(&payload).Error; err != nil {
		t.Fatal(err)
	}
	if payload == "" {
		t.Fatal("no confirmation event was emitted")
	}
	var decoded struct {
		Amounts []struct {
			ChainAssetID string `json:"chain_asset_id"`
			Amount       string `json:"amount"`
		} `json:"amounts"`
	}
	if err := json.Unmarshal([]byte(payload), &decoded); err != nil {
		t.Fatalf("payload is not decodable: %v (%s)", err, payload)
	}
	if len(decoded.Amounts) != 1 {
		t.Fatalf("payload carries %d amounts, want the one owned effect: %s",
			len(decoded.Amounts), payload)
	}
	if decoded.Amounts[0].ChainAssetID != fixture.assetID.String() {
		t.Fatalf("payload names asset %s, want %s",
			decoded.Amounts[0].ChainAssetID, fixture.assetID)
	}
	if decoded.Amounts[0].Amount == "" || decoded.Amounts[0].Amount == "0" {
		t.Fatalf("payload amount is %q, want the effect's amount", decoded.Amounts[0].Amount)
	}
}
