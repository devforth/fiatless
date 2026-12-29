package confirmationworker

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/dbclock"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

const lateLinkStream = "live:tron:canonical:v1"

// The visibility link is deliberately absent: a linking lane was down while the tx confirmed.
type lateLinkFixture struct {
	db               *gorm.DB
	blockchainID     uuid.UUID
	assetID          uuid.UUID
	transactionID    uuid.UUID
	ownedEffectID    uuid.UUID
	depositAddress   string
	treasuryAddress  string
	treasuryWalletID uuid.UUID
	metaID           uuid.UUID
}

// The foreign effect never posts: a claim on "unposted" rather than "owned and unposted" would loop forever.
func TestConfirmedTransactionMaterializesAnEffectItsLinkArrivedTooLateFor(t *testing.T) {
	t.Parallel()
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
	requireOwnedArmsAgree(t, fixture.db, fixture.transactionID, nil)

	// Its block told no time.
	mustExec(t, fixture.db, `UPDATE chain_events SET event_time = NULL`)
	linkTransactionToLedger(t, fixture)
	requireOwnedArmsAgree(t, fixture.db, fixture.transactionID, []uuid.UUID{fixture.ownedEffectID})

	if err := processor.ProcessNext(
		t.Context(), fixture.blockchainID, lateLinkStream,
	); err != nil {
		t.Fatalf("materialize after the link appeared: %v", err)
	}

	var posted []struct {
		ChainEffectID uuid.UUID       `gorm:"column:chain_effect_id"`
		AccountID     uuid.UUID       `gorm:"column:ledger_account_id"`
		Direction     string          `gorm:"column:direction"`
		Amount        decimal.Decimal `gorm:"column:amount"`
		Role          string          `gorm:"column:role"`
		EffectiveAt   time.Time       `gorm:"column:effective_at"`
	}
	if err := fixture.db.Raw(`
		SELECT chain_effect_id, ledger_account_id, direction, amount, role, effective_at
		  FROM ledger_postings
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
	if time.Since(posted[0].EffectiveAt) > time.Hour {
		t.Fatalf("a payment whose block told no time is dated %s, want when it posted", posted[0].EffectiveAt)
	}
	if posted[0].Direction != "credit" || posted[0].Role != "chain_effect" ||
		!posted[0].Amount.Equal(decimal.RequireFromString("12.5")) {
		t.Fatalf("posting = %+v, want a 12.5 chain_effect credit", posted[0])
	}

	if err := processor.ProcessNext(
		t.Context(), fixture.blockchainID, lateLinkStream,
	); !errors.Is(err, ErrNoTransaction) {
		t.Fatalf("re-claim after materializing = %v, want ErrNoTransaction", err)
	}
	if count := chainEffectPostings(t, fixture); count != 1 {
		t.Fatalf("chain-effect postings after a third pass = %d, want 1", count)
	}

	// Exactly-once is the database's property: a direct duplicate insert is refused by name.
	err = fixture.db.Exec(`
		INSERT INTO ledger_postings (
			id, ledger_account_id, blockchain_id, chain_asset_id,
			direction, amount, role, source_type, chain_effect_id,
			created_by, effective_at, created_at
		) VALUES (?, ?, ?, ?, 'credit', 12.5::numeric, 'chain_effect',
			'chain_effect', ?, 'late-link-test', now(), now())`,
		uuid.New(), posted[0].AccountID, fixture.blockchainID,
		fixture.assetID, fixture.ownedEffectID).Error
	if err == nil || !strings.Contains(err.Error(), "uq_ledger_postings_effect") {
		t.Fatalf("duplicate effect posting = %v, want uq_ledger_postings_effect", err)
	}
}

// Materialisation's read of the transaction selects what the late work's lateral read of it selects, and want.
func requireOwnedArmsAgree(t *testing.T, db *gorm.DB, transactionID uuid.UUID, want []uuid.UUID) {
	t.Helper()
	var materialised, late []uuid.UUID
	if err := db.Raw(`SELECT effect_id FROM (`+ownedConfirmedEffectsQuery("event.chain_transaction_id = ?")+
		`) AS owned ORDER BY effect_id`, transactionID).Scan(&materialised).Error; err != nil {
		t.Fatalf("read the transaction's owned effects: %v", err)
	}
	if err := db.Raw(`SELECT owned.effect_id FROM (SELECT ?::uuid AS id) AS picked CROSS JOIN LATERAL (`+
		ownedConfirmedEffectsQuery("event.chain_transaction_id = picked.id")+`) AS owned ORDER BY owned.effect_id`,
		transactionID).Scan(&late).Error; err != nil {
		t.Fatalf("read the late work's owned effects: %v", err)
	}
	if !slices.Equal(materialised, late) || !slices.Equal(materialised, want) {
		t.Fatalf("materialisation reads %v, the late work %v; want %v", materialised, late, want)
	}
}

// Half the goroutines bypass the worker's SKIP LOCKED, so the database alone must refuse a second posting.
func TestLateMaterializationPostsOnceUnderConcurrentWorkers(t *testing.T) {
	t.Parallel()
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	linkTransactionToLedger(t, fixture)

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
		done.Go(func() {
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
		})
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

// A transaction holds a row per role, as a payout to a customer address is the payout's and the deposit's: each of its
// effects is still read once and posted once.
func TestATransactionWithTwoRolesPostsEachEffectOnce(t *testing.T) {
	t.Parallel()
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	linkTransactionToLedger(t, fixture)
	mustExec(t, fixture.db, `
		INSERT INTO ledger_chain_transaction_roles (chain_transaction_id, blockchain_id, role, created_at)
		VALUES (?, ?, 'withdrawal', now())`, fixture.transactionID, fixture.blockchainID)
	requireOwnedArmsAgree(t, fixture.db, fixture.transactionID, []uuid.UUID{fixture.ownedEffectID})

	processor, err := NewProcessor(fixture.db, "two-role-test")
	if err != nil {
		t.Fatal(err)
	}
	if err := processor.ProcessNext(t.Context(), fixture.blockchainID, lateLinkStream); err != nil {
		t.Fatalf("materialize the two-role transaction: %v", err)
	}
	if count := chainEffectPostings(t, fixture); count != 1 {
		t.Fatalf("chain-effect postings of a two-role transaction = %d, want 1", count)
	}
}

// Writes the production writer's row, not the compatibility table; a trigger mirrors it.
func linkTransactionToLedger(t *testing.T, fixture lateLinkFixture) {
	t.Helper()
	mustExec(t, fixture.db, `
		INSERT INTO ledger_chain_transaction_roles (
			chain_transaction_id, blockchain_id, role, created_at
		) VALUES (?, ?, 'deposit', now())`,
		fixture.transactionID, fixture.blockchainID)
}

func chainEffectPostings(t *testing.T, fixture lateLinkFixture) int {
	t.Helper()
	var count int
	if err := fixture.db.Raw(`
		SELECT count(*) FROM ledger_postings WHERE source_type = 'chain_effect'
	`).Row().Scan(&count); err != nil {
		t.Fatalf("count the chain-effect postings: %v", err)
	}
	return count
}

func seedConfirmedTransactionWithoutVisibility(t *testing.T) lateLinkFixture {
	t.Helper()
	return seedConfirmedTransactionOn(t, testutil.NewPostgresDB(t))
}

func seedConfirmedTransactionOn(t *testing.T, db *gorm.DB) lateLinkFixture {
	t.Helper()
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	assetID := provisioning.DeriveCanonicalAssetID(blockchainID, "native")
	// Tron base58check is case significant: an ownership predicate that folded case could not match these.
	const (
		treasuryAddress = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
		depositAddress  = "TLyqzVGLV1srkB7dToTAEqgDSfPtXRJZYH"
		foreignAddress  = "TWd4WrZ9wn84f5x1hZhL4DHvk738ns5jwb"
	)

	mustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol)
		VALUES (?, ?, 'Tronix', 'TRX')`, coinID, "trx-"+suffix)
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
			status, created_at, updated_at
		) VALUES (?, ?, 1, ?, ?, now(), 'canonical', now(), now())`,
		blockID, blockchainID, blockHash, "0x"+strings.Repeat("7b", 32))
	mustExec(t, db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id,
			last_block_hash, allowlist_revision, version, observed_position,
			observed_hash, node_heads_observed_at, last_successful_scan_at,
			scanner_stale, scanner_lag, created_at, updated_at
		) VALUES (?, ?, ?, 2, ?, ?, 1, 1, 1, ?, now(), now(), false, 0, now(), now())`,
		uuid.New(), blockchainID, lateLinkStream, blockID, blockHash, blockHash)

	metaID, walletID, treasuryWalletID := uuid.New(), uuid.New(), uuid.New()
	// History stays 'pending', so the treasury branch is closed and only owned effects post.
	testutil.SeedCustodyRoot(t, db, metaID, blockchainID, treasuryAddress)
	mustExec(t, db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path,
			created_at, updated_at)
		VALUES (?, ?, ?, 0, ?, now(), now()), (?, ?, ?, 1, ?, now(), now())`,
		treasuryWalletID, treasuryAddress, metaID, "m/44'/195'/0'/0/0",
		walletID, depositAddress, metaID, "m/44'/195'/0'/0/1")
	mustExec(t, db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, actual_address_type, address, status,
			history_sync_status, history_sync_completed_at, requested_by, created_at, updated_at
		) VALUES (?, ?, ?, ?, 'tron_base58check', ?,
			'active', 'completed', now() - interval '2 minutes',
			'late-link-test',
			now() - interval '3 minutes', now() - interval '2 minutes')`,
		uuid.New(), blockchainID, walletID,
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
			effective_policy_version,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, processed_position,
			scanner_lag, created_at, updated_at
		) VALUES (?, ?, ?, ?, 1, ?, 'detected', true, ?, ?, ?, 0, ?, 0,
			NULL, now(), false, 1, 0, now(), now())`,
		txID, blockchainID, txHash, blockID, blockHash,
		policyID, version, required, required)
	// Confirm via UPDATE: canonicality_generation only advances on a real state transition.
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

	// Distinct amounts, so a posting attributed to the wrong effect cannot pass.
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
		depositAddress: depositAddress, treasuryAddress: treasuryAddress,
		treasuryWalletID: treasuryWalletID, metaID: metaID,
	}
}

func TestALateLinkedTransactionIsAlsoNotified(t *testing.T) {
	t.Parallel()
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	processor, err := NewProcessor(fixture.db, "late-link-notify-test")
	if err != nil {
		t.Fatal(err)
	}
	linkTransactionToLedger(t, fixture)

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
		t.Fatalf("the late-linked transaction has %d confirmation events, want exactly 1", events)
	}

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

// Only owned effects count: the counterparty leg must not appear.
func TestTheConfirmationEventCarriesWhatMoved(t *testing.T) {
	t.Parallel()
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	processor, err := NewProcessor(fixture.db, "confirmed-payload-test")
	if err != nil {
		t.Fatal(err)
	}
	linkTransactionToLedger(t, fixture)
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
		Credits []namedCredit `json:"credits"`
	}
	if err := json.Unmarshal([]byte(payload), &decoded); err != nil {
		t.Fatalf("payload is not decodable: %v (%s)", err, payload)
	}
	if len(decoded.Credits) != 1 {
		t.Fatalf("payload carries %d credits, want the one owned effect's: %s", len(decoded.Credits), payload)
	}
	if decoded.Credits[0].AssetID != fixture.assetID.String() {
		t.Fatalf("payload names asset %s, want %s", decoded.Credits[0].AssetID, fixture.assetID)
	}
	if decoded.Credits[0].Amount == "" || decoded.Credits[0].Amount == "0" {
		t.Fatalf("payload amount is %q, want the effect's amount", decoded.Credits[0].Amount)
	}
}
