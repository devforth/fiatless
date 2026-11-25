package evmsweep

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"fiatless/internal/confirmationworker"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// The treasury's walk is complete for both assets, so the confirmation worker opens both gates.
func (f *tronTRC20SweepFixture) openTreasuryBranch(t *testing.T) {
	t.Helper()
	jobID := uuid.New()
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			INSERT INTO history_backfill_jobs (
				id, wallet_id, blockchain_id, job_protocol, deposit_wallet_id, provider, stream, generation,
				frozen_upper_boundary, boundary_captured_at, opaque_cursor, allowlist_revision, status,
				attempt_count, delivery_count, max_attempts, completed_at, created_at, updated_at
			) VALUES (?, ?, ?, 1, NULL, 'tronscan', 'tron_transactions', 1, '{"position": 1}'::jsonb, now(),
				'{}'::jsonb, 1, 'completed', 1, 1, 4, now(), now() - interval '1 hour', now())`,
			jobID, f.treasuryRow, f.blockchainID).Error; err != nil {
			return err
		}
		return tx.Exec(`
			INSERT INTO history_backfill_job_assets (
				history_backfill_job_id, deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision
			) VALUES (?, NULL, ?, ?, 1), (?, NULL, ?, ?, 1)`,
			jobID, f.blockchainID, f.nativeAsset, jobID, f.blockchainID, f.tokenAsset).Error
	}); err != nil {
		t.Fatalf("seed the treasury's walk: %v", err)
	}
	testutil.MustExec(t, f.db, `
		UPDATE wallet_meta SET history_sync_status = 'completed', history_sync_completed_at = now()
		 WHERE id = ?`, f.metaID)
	f.drainConfirmations(t)
	if got := f.scalar(t, `SELECT count(*) FROM treasury_funding_gates WHERE blockchain_id = ?`,
		f.blockchainID); got != 2 {
		t.Fatalf("gates = %d, want the native and the token gate open", got)
	}
}

func (f *tronTRC20SweepFixture) drainConfirmations(t *testing.T) {
	t.Helper()
	processor, err := confirmationworker.NewProcessor(f.db, "treasury-funding-test")
	if err != nil {
		t.Fatal(err)
	}
	for pass := 0; pass < 50; pass++ {
		err := processor.ProcessNext(context.Background(), f.blockchainID, TronProfile.CheckpointStream)
		if errors.Is(err, confirmationworker.ErrNoTransaction) {
			return
		}
		if err != nil {
			t.Fatalf("confirmation pass %d: %v", pass, err)
		}
	}
	t.Fatal("the confirmation worker never ran out of work")
}

// The leg's principal as the decoder stores it: neither side's effect names a wallet.
func (f *tronTRC20SweepFixture) principalLands(t *testing.T, txHash, from, to, amount string, asset uuid.UUID) {
	t.Helper()
	var landed struct {
		ID        uuid.UUID `gorm:"column:id"`
		BlockID   uuid.UUID `gorm:"column:inclusion_block_id"`
		Position  int64     `gorm:"column:inclusion_position"`
		BlockHash string    `gorm:"column:inclusion_block_hash"`
	}
	if err := f.db.Raw(`
		SELECT id, inclusion_block_id, inclusion_position, inclusion_block_hash
		  FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`, f.blockchainID, txHash).
		Scan(&landed).Error; err != nil || landed.ID == uuid.Nil {
		t.Fatalf("find the landed leg %s: %v", txHash, err)
	}
	// The fixture inserts it confirmed; the confirmation that ingestion runs would have counted a generation.
	testutil.WithTriggersDisabled(t, f.db, "chain_transactions", func(tx *gorm.DB) {
		if err := tx.Exec(`UPDATE chain_transactions SET canonicality_generation = 1 WHERE id = ?`,
			landed.ID).Error; err != nil {
			t.Fatalf("count the leg's confirmation: %v", err)
		}
	})
	eventID := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision, event_time
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'tron_transfer', 'node', 'canonical', 'finalized', 1, now())`,
		eventID, f.blockchainID, landed.BlockID, landed.Position, landed.BlockHash, landed.ID,
		"tron:"+txHash+":principal", txHash)
	// Unnamed even where the asset is requested, which migration 105's trigger would name.
	testutil.WithTriggersDisabled(t, f.db, "chain_effects", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO chain_effects (
				id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind
			) VALUES (?, ?, ?, 'from', 0, ?, ?, (-?::numeric), ?, 'balance_delta'),
			         (?, ?, ?, 'to', 1, ?, ?, ?::numeric, ?, 'balance_delta')`,
			uuid.New(), f.blockchainID, eventID, asset, from, amount, "-"+amount,
			uuid.New(), f.blockchainID, eventID, asset, to, amount, amount)
	})
}

func (f *tronTRC20SweepFixture) treasuryIncidents(t *testing.T) int64 {
	t.Helper()
	return f.scalar(t, `SELECT count(*) FROM treasury_incidents WHERE blockchain_id = ?`, f.blockchainID)
}

// Spelled unlike its intent, so from here only the settlement's link says the leg is ours.
func (f *tronTRC20SweepFixture) respell(t *testing.T, txHash string) {
	t.Helper()
	testutil.WithTriggersDisabled(t, f.db, "chain_transactions", func(tx *gorm.DB) {
		result := tx.Exec(`UPDATE chain_transactions SET tx_hash = upper(tx_hash) WHERE blockchain_id = ? AND tx_hash = ?`,
			f.blockchainID, txHash)
		if result.Error != nil || result.RowsAffected != 1 {
			t.Fatalf("respell %s: %d rows, %v", txHash, result.RowsAffected, result.Error)
		}
	})
}

// Signed by our lanes, so the treasury branch must leave both legs alone: before settlement links them by
// their intents, after it by the links, even once the chain's hash is spelled unlike the intent's.
func TestASweepAndItsGasTopUpAreNeverTheTreasuryBranchs(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	f.openTreasuryBranch(t)
	f.reserve(t)

	gasHash := f.broadcastNext(t, "gas_top_up")
	f.topUpLands(t, gasHash)
	f.drainConfirmations(t)
	if got := f.treasuryIncidents(t); got != 0 {
		t.Fatalf("the unlinked top-up raised %d incidents, want none: its intent is ours", got)
	}
	if result := f.settle(t); !result.Settled {
		t.Fatalf("the top-up settled as %+v", result)
	}
	// Linked but not yet posted: the pass that posts its legs reads it with the link alone to go on.
	f.respell(t, gasHash)
	f.drainConfirmations(t)
	if got := f.treasuryIncidents(t); got != 0 {
		t.Fatalf("the linked top-up raised %d incidents, want none", got)
	}

	tokenHash := f.broadcastNext(t, "token_transfer")
	f.advanceHead(t)
	f.confirm(t, tokenHash, f.deposit.Address(), f.depositRowID, trc20FixtureTokenCeilingSun)
	f.principalLands(t, tokenHash, f.deposit.Address(), f.treasury.Address(), "100", f.tokenAsset)
	f.drainConfirmations(t)
	if result := f.settle(t); !result.Settled || !result.ItemSettled {
		t.Fatalf("the token leg settled as %+v", result)
	}
	f.respell(t, tokenHash)
	f.drainConfirmations(t)

	if got := f.treasuryIncidents(t); got != 0 {
		t.Fatalf("the linked legs raised %d incidents, want none", got)
	}
	for _, leg := range []struct{ address, amount string }{
		{f.treasury.Address(), "-0.40042"}, {f.deposit.Address(), "0.40042"},
		{f.deposit.Address(), "-100"}, {f.treasury.Address(), "100"},
	} {
		if got := f.scalar(t, `
			SELECT count(*) FROM project_asset_postings posting
			  JOIN chain_effects effect ON effect.id = posting.chain_effect_id
			 WHERE effect.address = ? AND effect.amount = ?::numeric AND effect.effect_key IN ('from', 'to')`,
			leg.address, leg.amount); got != 1 {
			t.Fatalf("the %s leg at %s posted %d times, want once, by its sweep link", leg.amount, leg.address, got)
		}
	}
}

type outsideLeg struct {
	address, amount string
	fee             bool
}

// A transaction no lane of ours made, confirmed at the head block as ingestion stores it: no effect names a wallet.
func (f *tronTRC20SweepFixture) outsideLands(t *testing.T, legs ...outsideLeg) uuid.UUID {
	t.Helper()
	txHash := strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
	f.confirm(t, txHash, legs[0].address, uuid.Nil, 0)
	var landed struct {
		ID        uuid.UUID `gorm:"column:id"`
		Position  int64     `gorm:"column:inclusion_position"`
		BlockHash string    `gorm:"column:inclusion_block_hash"`
	}
	if err := f.db.Raw(`
		SELECT id, inclusion_position, inclusion_block_hash FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`,
		f.blockchainID, txHash).Scan(&landed).Error; err != nil || landed.ID == uuid.Nil {
		t.Fatalf("find the outside transaction: %v", err)
	}
	eventID := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision, event_time
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'tron_transfer', 'node', 'canonical', 'finalized', 1, now())`,
		eventID, f.blockchainID, f.blockID, landed.Position, landed.BlockHash, landed.ID, "tron:"+txHash+":outside", txHash)
	for index, leg := range legs {
		kind := "balance_delta"
		if leg.fee {
			kind = "fee"
		}
		testutil.MustExec(t, f.db, `
			INSERT INTO chain_effects (
				id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?::numeric, ?, ?)`,
			uuid.New(), f.blockchainID, eventID, "outside:"+string(rune('a'+index)), index, f.nativeAsset,
			leg.address, leg.amount, leg.amount, kind)
	}
	return landed.ID
}

// The native ledger: every posting, or only the chain-effect postings at one address.
func (f *tronTRC20SweepFixture) nativeLedger(t *testing.T, address string) decimal.Decimal {
	t.Helper()
	var balance decimal.Decimal
	if err := f.db.Raw(`
		SELECT COALESCE(sum(CASE posting.direction WHEN 'credit' THEN posting.amount ELSE -posting.amount END), 0)
		  FROM project_asset_postings posting
		  LEFT JOIN chain_effects effect ON effect.id = posting.chain_effect_id
		 WHERE posting.chain_asset_id = ? AND (? = '' OR effect.address = ?)`,
		f.nativeAsset, address, address).Row().Scan(&balance); err != nil {
		t.Fatalf("read the native ledger: %v", err)
	}
	return balance
}

// The skeptic's probe: the token leg burns 0.3 of the 0.40042 TRX top-up, so the ledger counts 0.10042 at the
// token-only deposit. An outside key holder then moves it into the treasury: the deposit's side posts with the
// treasury's, and the ledger moves by the fee, as custody does, never by the +0.09042 the treasury gained.
func TestARecoveredGasLeftoverMovesTheLedgerByItsFee(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	f.openTreasuryBranch(t)
	f.reserve(t)
	gasHash := f.broadcastNext(t, "gas_top_up")
	f.topUpLands(t, gasHash)
	if result := f.settle(t); !result.Settled {
		t.Fatalf("the top-up settled as %+v", result)
	}
	tokenHash := f.broadcastNext(t, "token_transfer")
	f.advanceHead(t)
	f.confirm(t, tokenHash, f.deposit.Address(), f.depositRowID, 300_000)
	f.principalLands(t, tokenHash, f.deposit.Address(), f.treasury.Address(), "100", f.tokenAsset)
	if result := f.settle(t); !result.Settled || !result.ItemSettled {
		t.Fatalf("the token leg settled as %+v", result)
	}
	f.drainConfirmations(t)
	if got := f.nativeLedger(t, f.deposit.Address()); !got.Equal(decimal.RequireFromString("0.10042")) {
		t.Fatalf("the deposit's counted TRX = %s, want the 0.10042 leftover, or the probe proves nothing", got)
	}

	before := f.nativeLedger(t, "")
	f.advanceHead(t)
	recovery := f.outsideLands(t,
		outsideLeg{address: f.deposit.Address(), amount: "-0.09042"},
		outsideLeg{address: f.treasury.Address(), amount: "0.09042"},
		outsideLeg{address: f.deposit.Address(), amount: "-0.01", fee: true})
	f.drainConfirmations(t)

	if got := f.nativeLedger(t, "").Sub(before); !got.Equal(decimal.RequireFromString("-0.01")) {
		t.Fatalf("the recovery moved the ledger by %s, want the -0.01 fee custody lost", got)
	}
	var posted []string
	if err := f.db.Raw(`
		SELECT effect.address || ' ' || posting.direction || ' ' || trim_scale(posting.amount)::text
		  FROM project_asset_postings posting
		  JOIN chain_effects effect ON effect.id = posting.chain_effect_id
		  JOIN chain_events event ON event.id = effect.event_id
		 WHERE event.chain_transaction_id = ? ORDER BY effect.effect_index`, recovery).Scan(&posted).Error; err != nil {
		t.Fatal(err)
	}
	if want := []string{
		f.deposit.Address() + " debit 0.09042", f.treasury.Address() + " credit 0.09042",
		f.deposit.Address() + " debit 0.01",
	}; !slices.Equal(posted, want) {
		t.Fatalf("recovery postings = %q, want %q", posted, want)
	}
	if got := f.treasuryIncidents(t); got != 0 {
		t.Fatalf("the recovery raised %d incidents, want none: the treasury was credited", got)
	}
}
