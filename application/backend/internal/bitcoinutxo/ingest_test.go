package bitcoinutxo

import (
	"context"
	"fmt"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/google/uuid"
)

// Real addresses: the ingester decodes them to derive the locking script.
const (
	ownedAddress   = "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx"
	foreignAddress = "tb1qrp33g0q5c5txsp9arysrx4k6zdkfs4nce4xj0gdcccefvpysxf3qccfmv3"
)

type ingestFixture struct {
	fixture
	nextPosition int64
}

func newIngestFixture(t *testing.T) *ingestFixture {
	t.Helper()
	f := &ingestFixture{fixture: newFixture(t), nextPosition: 10}

	metaID := uuid.New()
	testutil.SeedCustodyRoot(t, f.db, metaID, f.blockchainID, ownedAddress)
	return f
}

func (f *ingestFixture) ingester(t *testing.T) *Ingester {
	t.Helper()
	ingester, err := NewIngester(f.db, f.blockchainID, &chaincfg.TestNet3Params, IngestConfig{})
	if err != nil {
		t.Fatalf("build the ingester: %v", err)
	}
	return ingester
}

func (f *ingestFixture) transaction(
	t *testing.T, txByte string, state string, effects map[string]string,
) (uuid.UUID, int64) {
	t.Helper()
	position := f.nextPosition
	f.nextPosition++
	txHash := strings.Repeat(txByte, 32)
	blockHash := strings.Repeat(txByte, 31) + "bb"

	blockID := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, now(), 'canonical', now(), now())`,
		blockID, f.blockchainID, position, blockHash, strings.Repeat("22", 32))

	var policyHead struct {
		PolicyID uuid.UUID `gorm:"column:policy_id"`
	}
	if err := f.db.Raw(`
		SELECT policy_id FROM confirmation_policy_heads WHERE blockchain_id = ?
	`, f.blockchainID).Scan(&policyHead).Error; err != nil {
		t.Fatalf("load the confirmation policy head: %v", err)
	}

	txID := uuid.New()
	var (
		required, current, remaining, progress int
		confirmedAt, revertedAt                any
		blockRef, positionRef, hashRef         any
	)
	// The decoder records a fee for every transaction but a coinbase, which "coinbase" writes confirmed.
	fee, rawFee := any("0.00001"), any("1000")
	if state == "coinbase" {
		state, fee, rawFee = "confirmed", nil, nil
	}
	blockRef, positionRef, hashRef = blockID, position, blockHash
	switch state {
	case "confirmed":
		required, current, remaining, progress = 1, 1, 0, 100
		confirmedAt = "now()"
	case "detected":
		required, current, remaining, progress = 1, 0, 1, 0
	case "reverted":
		required, current, remaining, progress = 1, 0, 1, 0
		revertedAt = "now()"
		blockRef, positionRef, hashRef = nil, nil, nil
	default:
		t.Fatalf("unhandled transaction state %q", state)
	}
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, effective_policy_id,
			effective_policy_version,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent,
			confirmed_at, reverted_at, fee, raw_fee,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?,
			CASE WHEN ?::text IS NULL THEN NULL ELSE now() END,
			CASE WHEN ?::text IS NULL THEN NULL ELSE now() END,
			?::numeric, ?, now(), false, now(), now())`,
		txID, f.blockchainID, txHash, blockRef, positionRef, hashRef, state,
		policyHead.PolicyID, required, current, remaining, progress,
		confirmedAt, revertedAt, fee, rawFee)

	var assetID uuid.UUID
	if err := f.db.Raw(`
		SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'
	`, f.blockchainID).Row().Scan(&assetID); err != nil {
		t.Fatalf("load the native asset: %v", err)
	}

	eventBlock, eventPosition, eventHash := any(blockID), any(position), any(blockHash)
	if state == "reverted" {
		eventBlock, eventPosition, eventHash = nil, nil, nil
	}
	eventID := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, event_key,
			tx_id, event_kind, source, status, finality, allowlist_revision,
			event_time, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, 'bitcoin_transfer', ?, 'canonical',
			'finalized', 1, now(), now(), now())`,
		eventID, f.blockchainID, eventBlock, eventPosition, eventHash, txHash, txHash,
		map[bool]string{true: "indexer", false: "node"}[state == "reverted"])

	index := 0
	for effectKey, addressAndAmount := range effects {
		parts := strings.SplitN(addressAndAmount, "|", 2)
		testutil.MustExec(t, f.db, `
			INSERT INTO chain_effects (
				id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
				address, amount, raw_amount, kind
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?::numeric, ?, 'balance_delta')`,
			uuid.New(), f.blockchainID, eventID, effectKey, index, assetID,
			parts[0], parts[1], parts[1])
		index++
	}
	return txID, position
}

func TestIngestionMaterialisesOnlyOurConfirmedCoins(t *testing.T) {
	f := newIngestFixture(t)
	txID, position := f.transaction(t, "aa", "confirmed", map[string]string{
		"out:0": ownedAddress + "|0.005",
		"out:1": foreignAddress + "|0.003",
	})

	result, err := f.ingester(t).RunOnce(context.Background())
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if result.CoinsCreated != 1 {
		t.Fatalf("created %d coins, want exactly ours", result.CoinsCreated)
	}

	var coin struct {
		TxID               string    `gorm:"column:txid"`
		Vout               int       `gorm:"column:vout"`
		Address            string    `gorm:"column:address"`
		AmountSat          int64     `gorm:"column:amount_sat"`
		Status             string    `gorm:"column:status"`
		Position           int64     `gorm:"column:observed_position"`
		ChainTransactionID uuid.UUID `gorm:"column:chain_transaction_id"`
		ScriptLength       int       `gorm:"column:script_length"`
	}
	if err := f.db.Raw(`
		SELECT txid, vout, address, amount_sat, status, observed_position,
		       chain_transaction_id, octet_length(script_pubkey) AS script_length
		  FROM bitcoin_utxos WHERE blockchain_id = ?`, f.blockchainID).
		Scan(&coin).Error; err != nil {
		t.Fatalf("read the coin: %v", err)
	}
	if coin.Address != ownedAddress || coin.Vout != 0 {
		t.Fatalf("materialised %s:%d, want our out:0", coin.Address, coin.Vout)
	}
	if coin.AmountSat != 500_000 {
		t.Fatalf("amount = %d sat, want 500000", coin.AmountSat)
	}
	if coin.Status != "available" || coin.ChainTransactionID != txID ||
		coin.Position != position {
		t.Fatalf("coin provenance is wrong: %+v", coin)
	}
	if coin.ScriptLength != 22 {
		t.Fatalf("derived script is %d bytes, want a 22 byte P2WPKH", coin.ScriptLength)
	}

	reservation, err := NewStore(f.db)
	if err != nil {
		t.Fatalf("build the store: %v", err)
	}
	held, err := reservation.Reserve(context.Background(), f.consolidationRequest(400_000, "worker"))
	if err != nil {
		t.Fatalf("the materialised coin was not spendable: %v", err)
	}
	if len(held.Coins) != 1 {
		t.Fatalf("reserved %d coins", len(held.Coins))
	}
}

func TestAnUnconfirmedTransactionIsABarrier(t *testing.T) {
	f := newIngestFixture(t)
	f.transaction(t, "aa", "detected", map[string]string{"out:0": ownedAddress + "|0.005"})
	f.transaction(t, "bb", "confirmed", map[string]string{"out:0": ownedAddress + "|0.007"})

	ingester := f.ingester(t)
	result, err := ingester.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if result.CoinsCreated != 0 {
		t.Fatalf("created %d coins past an unconfirmed barrier", result.CoinsCreated)
	}
	if got := f.coinCount(t); got != 0 {
		t.Fatalf("coins = %d, want none while the barrier stands", got)
	}

	testutil.MustExec(t, f.db, `
		UPDATE chain_transactions
		   SET state = 'confirmed', current_confirmation_count = 1,
		       remaining_confirmation_count = 0, progress_percent = 100,
		       confirmed_at = now()
		 WHERE blockchain_id = ? AND state = 'detected'`, f.blockchainID)
	if _, err := ingester.RunOnce(context.Background()); err != nil {
		t.Fatalf("ingest after the barrier lifted: %v", err)
	}
	if got := f.coinCount(t); got != 2 {
		t.Fatalf("coins = %d, want both", got)
	}
}

func TestARevertedTransactionDoesNotStallTheLane(t *testing.T) {
	f := newIngestFixture(t)
	f.transaction(t, "aa", "reverted", map[string]string{"out:0": ownedAddress + "|0.005"})
	f.transaction(t, "bb", "confirmed", map[string]string{"out:0": ownedAddress + "|0.007"})

	if _, err := f.ingester(t).RunOnce(context.Background()); err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if got := f.coinCount(t); got != 1 {
		t.Fatalf("coins = %d, want only the confirmed one", got)
	}
}

// Includes a spend of an output created in the same window.
func TestASpendMarksOurCoinSpent(t *testing.T) {
	f := newIngestFixture(t)
	fundingHash := strings.Repeat("aa", 32)
	f.transaction(t, "aa", "confirmed", map[string]string{"out:0": ownedAddress + "|0.005"})
	f.transaction(t, "bb", "confirmed", map[string]string{
		fmt.Sprintf("in:%s:0", fundingHash): ownedAddress + "|-0.005",
		"out:0":                             ownedAddress + "|0.004",
	})

	result, err := f.ingester(t).RunOnce(context.Background())
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if result.CoinsCreated != 2 || result.CoinsSpent != 1 {
		t.Fatalf("created %d and spent %d, want 2 and 1",
			result.CoinsCreated, result.CoinsSpent)
	}

	var spent struct {
		Status      string  `gorm:"column:status"`
		SpentByTxID *string `gorm:"column:spent_by_txid"`
	}
	if err := f.db.Raw(`
		SELECT status, spent_by_txid FROM bitcoin_utxos
		 WHERE blockchain_id = ? AND txid = ? AND vout = 0`,
		f.blockchainID, fundingHash).Scan(&spent).Error; err != nil {
		t.Fatalf("read the spent coin: %v", err)
	}
	if spent.Status != "spent" || spent.SpentByTxID == nil ||
		*spent.SpentByTxID != strings.Repeat("bb", 32) {
		t.Fatalf("funding coin is %s spent by %v", spent.Status, spent.SpentByTxID)
	}
	if got := f.availableCount(t); got != 1 {
		t.Fatalf("available coins = %d, want just the change", got)
	}
}

func TestReRunningIsIdempotent(t *testing.T) {
	f := newIngestFixture(t)
	f.transaction(t, "aa", "confirmed", map[string]string{"out:0": ownedAddress + "|0.005"})

	ingester := f.ingester(t)
	if _, err := ingester.RunOnce(context.Background()); err != nil {
		t.Fatalf("first ingest: %v", err)
	}
	second, err := ingester.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("second ingest: %v", err)
	}
	if second.CoinsCreated != 0 {
		t.Fatalf("a re-run created %d coins", second.CoinsCreated)
	}
	if got := f.coinCount(t); got != 1 {
		t.Fatalf("coins = %d after two runs, want 1", got)
	}
}

// Only this lane writes the cursor: a run with nothing new, a late unconfirmed payment below it and a replay from the
// start each leave it where it was, and no run but the replay reads a position again.
func TestTheCursorNeverMovesBack(t *testing.T) {
	f := newIngestFixture(t)
	// Shorter than the chain, so a window that starts too low ends below the cursor.
	ingester, err := NewIngester(f.db, f.blockchainID, &chaincfg.TestNet3Params, IngestConfig{MaxPositionsPerRun: 10})
	if err != nil {
		t.Fatalf("build the ingester: %v", err)
	}
	f.at(t, 100, "aa", "confirmed", map[string]string{"out:0": ownedAddress + "|0.005"})
	f.drain(t, ingester)
	held := func(after string) {
		t.Helper()
		for run := range 3 {
			result, err := ingester.RunOnce(context.Background())
			if err != nil {
				t.Fatalf("run %d after %s: %v", run+1, after, err)
			}
			if next := f.cursor(t).Next; next != 101 || !result.Replay && result.FromPosition != 101 {
				t.Fatalf("run %d after %s: the cursor is at %d and the run read from %d (replay %t), want both at 101",
					run+1, after, next, result.FromPosition, result.Replay)
			}
		}
	}
	held("nothing new")
	f.at(t, 40, "dd", "detected", map[string]string{"out:0": ownedAddress + "|0.009"})
	held("an unconfirmed payment below the cursor")
	f.at(t, 30, "bb", "confirmed", map[string]string{"out:0": ownedAddress + "|0.007"})
	if err := ReplayFrom(f.db, f.blockchainID, 0); err != nil {
		t.Fatalf("register the replay: %v", err)
	}
	held("a replay that waits at that payment")
}

func (f *ingestFixture) coinCount(t *testing.T) int64 {
	t.Helper()
	return f.count(t, `SELECT count(*) FROM bitcoin_utxos WHERE blockchain_id = ?`)
}

func (f *ingestFixture) availableCount(t *testing.T) int64 {
	t.Helper()
	return f.count(t,
		`SELECT count(*) FROM bitcoin_utxos WHERE blockchain_id = ? AND status = 'available'`)
}

func (f *ingestFixture) count(t *testing.T, query string) int64 {
	t.Helper()
	var total int64
	if err := f.db.Raw(query, f.blockchainID).Row().Scan(&total); err != nil {
		t.Fatalf("count: %v", err)
	}
	return total
}

func TestObservingTheSpendRetiresTheReservation(t *testing.T) {
	f := newIngestFixture(t)
	f.transaction(t, "aa", "confirmed", map[string]string{"out:0": ownedAddress + "|0.005"})
	if _, err := f.ingester(t).RunOnce(context.Background()); err != nil {
		t.Fatalf("materialise the coin: %v", err)
	}

	store, err := NewStore(f.db)
	if err != nil {
		t.Fatalf("build the store: %v", err)
	}
	held, err := store.Reserve(context.Background(), f.consolidationRequest(400_000, "worker-1"))
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}

	fundingHash := strings.Repeat("aa", 32)
	f.transaction(t, "bb", "confirmed", map[string]string{
		fmt.Sprintf("in:%s:0", fundingHash): ownedAddress + "|-0.005",
	})
	if _, err := f.ingester(t).RunOnce(context.Background()); err != nil {
		t.Fatalf("ingest the spend: %v", err)
	}

	var status string
	if err := f.db.Raw(`
		SELECT status FROM bitcoin_utxo_reservations WHERE id = ?
	`, held.ID).Row().Scan(&status); err != nil {
		t.Fatalf("read the reservation: %v", err)
	}
	if status != "consumed" {
		t.Fatalf("reservation is %q after its coins were spent, want consumed", status)
	}
	if got := f.count(t, `
		SELECT count(*) FROM bitcoin_utxo_reservations
		 WHERE blockchain_id = ? AND status = 'active'`); got != 0 {
		t.Fatalf("active reservations = %d, want none", got)
	}
}

func TestAPartlySpentReservationStaysLive(t *testing.T) {
	f := newIngestFixture(t)
	f.transaction(t, "aa", "confirmed", map[string]string{"out:0": ownedAddress + "|0.003"})
	f.transaction(t, "cc", "confirmed", map[string]string{"out:0": ownedAddress + "|0.004"})
	if _, err := f.ingester(t).RunOnce(context.Background()); err != nil {
		t.Fatalf("materialise the coins: %v", err)
	}

	store, err := NewStore(f.db)
	if err != nil {
		t.Fatalf("build the store: %v", err)
	}
	// 600_000 sat needs both coins.
	held, err := store.Reserve(context.Background(), f.consolidationRequest(600_000, "worker-1"))
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if len(held.Coins) != 2 {
		t.Fatalf("expected both coins reserved, got %d", len(held.Coins))
	}

	f.transaction(t, "bb", "confirmed", map[string]string{
		fmt.Sprintf("in:%s:0", strings.Repeat("aa", 32)): ownedAddress + "|-0.003",
	})
	if _, err := f.ingester(t).RunOnce(context.Background()); err != nil {
		t.Fatalf("ingest the partial spend: %v", err)
	}

	var status string
	if err := f.db.Raw(`
		SELECT status FROM bitcoin_utxo_reservations WHERE id = ?
	`, held.ID).Row().Scan(&status); err != nil {
		t.Fatalf("read the reservation: %v", err)
	}
	if status != "active" {
		t.Fatalf("reservation is %q while it still holds a coin, want active", status)
	}
}

func (f *ingestFixture) cursorNext(t *testing.T) int64 {
	t.Helper()
	return f.count(t, `SELECT next_position FROM bitcoin_utxo_ingestion_cursors
	                    WHERE blockchain_id = ?`)
}

func TestTheLaneJumpsTheEmptyStretchToTheFirstCoin(t *testing.T) {
	f := newIngestFixture(t)
	// Far past one MaxPositionsPerRun window.
	f.nextPosition = 5000
	_, position := f.transaction(t, "aa", "confirmed", map[string]string{
		"out:0": ownedAddress + "|0.005",
	})

	ingester := f.ingester(t)
	// The first cycle consumes the fixture's own position 1; the second is under test.
	if _, err := ingester.RunOnce(context.Background()); err != nil {
		t.Fatalf("ingest the fixture's own position: %v", err)
	}
	if got := f.cursorNext(t); got >= position {
		t.Fatalf("the first cycle already reached %d, so this proves nothing", got)
	}
	result, err := ingester.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if result.CoinsCreated != 1 {
		t.Fatalf("one cycle created %d coins with the only transaction at position %d; "+
			"the lane is still stepping through empty positions", result.CoinsCreated, position)
	}
	if got := f.coinCount(t); got != 1 {
		t.Fatalf("coins = %d, want the deposit", got)
	}
	if got := f.cursorNext(t); got <= position {
		t.Fatalf("cursor stopped at %d, want past the transaction at %d", got, position)
	}
}

func TestTheJumpStopsAtUnconfirmedWork(t *testing.T) {
	f := newIngestFixture(t)
	f.nextPosition = 5000
	_, pending := f.transaction(t, "aa", "detected", map[string]string{
		"out:0": ownedAddress + "|0.005",
	})
	f.nextPosition = 9000
	f.transaction(t, "bb", "confirmed", map[string]string{
		"out:0": ownedAddress + "|0.007",
	})

	ingester := f.ingester(t)
	// Clear the fixture's position 1 first, so the only way forward is a jump.
	if _, err := ingester.RunOnce(context.Background()); err != nil {
		t.Fatalf("ingest the fixture's own position: %v", err)
	}
	if got := f.cursorNext(t); got >= pending {
		t.Fatalf("the first cycle already reached %d, so this proves nothing", got)
	}

	result, err := ingester.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if result.CoinsCreated != 0 {
		t.Fatalf("created %d coins past an unconfirmed barrier", result.CoinsCreated)
	}
	if got := f.cursorNext(t); got > pending {
		t.Fatalf("cursor reached %d, past the transaction still confirming at %d", got, pending)
	}
	if got := f.coinCount(t); got != 0 {
		t.Fatalf("coins = %d, want none while the barrier stands", got)
	}

	testutil.MustExec(t, f.db, `
		UPDATE chain_transactions
		   SET state = 'confirmed', current_confirmation_count = 1,
		       remaining_confirmation_count = 0, progress_percent = 100,
		       confirmed_at = now()
		 WHERE blockchain_id = ? AND state = 'detected'`, f.blockchainID)
	for range 2 {
		if _, err := ingester.RunOnce(context.Background()); err != nil {
			t.Fatalf("ingest after the barrier lifted: %v", err)
		}
	}
	if got := f.coinCount(t); got != 2 {
		t.Fatalf("coins = %d, want both once nothing blocks the way", got)
	}
}
