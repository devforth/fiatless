package bitcoinutxo

import (
	"context"
	"fiatless/internal/testutil"
	"fmt"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/google/uuid"
)

// ownedAddress is a real testnet P2WPKH address. It must be real: the ingester
// derives each coin's locking script by decoding the address, so a synthetic
// string would fail at exactly the step under test.
const (
	ownedAddress   = "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx"
	foreignAddress = "tb1qrp33g0q5c5txsp9arysrx4k6zdkfs4nce4xj0gdcccefvpysxf3qccfmv3"
)

// ingestFixture extends the reservation fixture with the canonical rows the
// ingester actually reads: a wallet that makes an address ours, and confirmed
// transactions carrying effects.
type ingestFixture struct {
	fixture
	nextPosition int64
}

func newIngestFixture(t *testing.T) *ingestFixture {
	t.Helper()
	f := &ingestFixture{fixture: newFixture(t), nextPosition: 10}

	// wallet_meta.main_wallet is the treasury and wallets.address are the
	// deposit addresses. BOTH are ours: the treasury funds withdrawals, so a set
	// containing only deposit addresses could never pay one.
	metaID := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO wallet_meta (id, main_wallet, last_index, blockchain_id)
		VALUES (?, ?, 0, ?)`, metaID, ownedAddress, f.blockchainID)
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

// confirmTransaction writes a canonical transaction at the next block position
// with the effects given, in the state given.
func (f *ingestFixture) transaction(
	t *testing.T, txByte string, state string, effects map[string]string,
) (uuid.UUID, int64) {
	t.Helper()
	position := f.nextPosition
	f.nextPosition++
	txHash := "0x" + strings.Repeat(txByte, 32)
	blockHash := "0x" + strings.Repeat(txByte, 31) + "bb"

	blockID := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'finalized', now(), now())`,
		blockID, f.blockchainID, position, blockHash, "0x"+strings.Repeat("22", 32))

	var policyHead struct {
		PolicyID uuid.UUID `gorm:"column:policy_id"`
	}
	if err := f.db.Raw(`
		SELECT policy_id FROM confirmation_policy_heads WHERE blockchain_id = ?
	`, f.blockchainID).Scan(&policyHead).Error; err != nil {
		t.Fatalf("load the confirmation policy head: %v", err)
	}

	// Each state has its own consistent shape, enforced by
	// ck_chain_transactions_confirmation_state, _state_timestamps and _inclusion.
	// Notably a REVERTED transaction carries no inclusion at all — which is why
	// it can never be a barrier: it holds no position to block.
	txID := uuid.New()
	var (
		required, current, remaining, progress int
		confirmedAt, revertedAt                any
		blockRef, positionRef, hashRef         any
	)
	blockRef, positionRef, hashRef = blockID, position, blockHash
	switch state {
	case "confirmed":
		required, current, remaining, progress = 1, 1, 0, 100
		confirmedAt = "now()"
	case "detected":
		// The realistic "included but not yet confirmed" state. 'confirming' is
		// unreachable under this fixture's one-confirmation policy — it needs
		// current > 0 AND current < required — and the snapshot must match the
		// effective policy version, so it cannot be faked per transaction.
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
			effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent,
			confirmed_at, reverted_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, 'count', ?, ?, ?, ?,
			CASE WHEN ?::text IS NULL THEN NULL ELSE now() END,
			CASE WHEN ?::text IS NULL THEN NULL ELSE now() END,
			now(), false, now(), now())`,
		txID, f.blockchainID, txHash, blockRef, positionRef, hashRef, state,
		policyHead.PolicyID, required, current, remaining, progress,
		confirmedAt, revertedAt)

	var assetID uuid.UUID
	if err := f.db.Raw(`
		SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'
	`, f.blockchainID).Row().Scan(&assetID); err != nil {
		t.Fatalf("load the native asset: %v", err)
	}

	// The event mirrors the transaction's inclusion: a reverted transaction sits
	// in no block, so its event names none either.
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

// TestIngestionMaterialisesOnlyOurConfirmedCoins is the whole point of the lane.
//
// Without it the reservation lane is a silent no-op: Reserve returns
// ErrInsufficientFunds forever because nothing ever mints a coin, and that looks
// exactly like a wallet with no money.
func TestIngestionMaterialisesOnlyOurConfirmedCoins(t *testing.T) {
	f := newIngestFixture(t)
	txID, position := f.transaction(t, "aa", "confirmed", map[string]string{
		"out:0": ownedAddress + "|0.005",
		// A sibling output to somebody else. It is in the same transaction and
		// the same event; only the address separates it from ours.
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
	// 0.005 BTC is 500000 satoshis. A scale error here would be invisible in
	// every other assertion.
	if coin.AmountSat != 500_000 {
		t.Fatalf("amount = %d sat, want 500000", coin.AmountSat)
	}
	if coin.Status != "available" || coin.ChainTransactionID != txID ||
		coin.Position != position {
		t.Fatalf("coin provenance is wrong: %+v", coin)
	}
	// A P2WPKH script is 22 bytes: OP_0 <20-byte hash>. Deriving it from the
	// address is what lets the selector price the input and the signer spend it.
	if coin.ScriptLength != 22 {
		t.Fatalf("derived script is %d bytes, want a 22 byte P2WPKH", coin.ScriptLength)
	}

	// And it is genuinely selectable, not merely a row.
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

// TestAnUnconfirmedTransactionIsABarrier.
//
// The cursor cannot go backwards, so advancing past a position that still holds
// unconfirmed work would lose those coins permanently — they would be confirmed
// later, at a position the lane has already passed, and nothing would ever look
// there again. No error, no alarm, just money that never became spendable.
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

	// Once it confirms, BOTH coins materialise — including the one that was
	// beyond the barrier all along.
	// The whole confirmed shape, not just the state column: the confirmation
	// CHECKs pin the counts and timestamps to it in both directions.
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

// TestARevertedTransactionDoesNotStallTheLane. 'reverted' is terminal — the
// transaction is never coming — so treating it as pending would park the cursor
// behind it forever while deposits pile up beyond.
func TestARevertedTransactionDoesNotStallTheLane(t *testing.T) {
	f := newIngestFixture(t)
	f.transaction(t, "aa", "reverted", map[string]string{"out:0": ownedAddress + "|0.005"})
	f.transaction(t, "bb", "confirmed", map[string]string{"out:0": ownedAddress + "|0.007"})

	if _, err := f.ingester(t).RunOnce(context.Background()); err != nil {
		t.Fatalf("ingest: %v", err)
	}
	// Exactly one: the reverted transaction never created a coin, and the
	// confirmed one behind it was still reached.
	if got := f.coinCount(t); got != 1 {
		t.Fatalf("coins = %d, want only the confirmed one", got)
	}
}

// TestASpendMarksOurCoinSpent, including the same-window case where one
// transaction spends an output another created in the same batch. That ordering
// is why creations are applied before spends; reversed, the spend would silently
// find nothing and leave a gone coin sitting in the set as available.
func TestASpendMarksOurCoinSpent(t *testing.T) {
	f := newIngestFixture(t)
	fundingHash := "0x" + strings.Repeat("aa", 32)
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
		*spent.SpentByTxID != "0x"+strings.Repeat("bb", 32) {
		t.Fatalf("funding coin is %s spent by %v", spent.Status, spent.SpentByTxID)
	}
	// The change output is still spendable, so the net set is one coin.
	if got := f.availableCount(t); got != 1 {
		t.Fatalf("available coins = %d, want just the change", got)
	}
}

// TestReRunningIsIdempotent. The cursor is allowed to be imprecise only because
// this holds; if a re-run duplicated coins, one outpoint would be two rows and
// the whole reservation lane's identity invariant would be gone.
func TestReRunningIsIdempotent(t *testing.T) {
	f := newIngestFixture(t)
	f.transaction(t, "aa", "confirmed", map[string]string{"out:0": ownedAddress + "|0.005"})

	ingester := f.ingester(t)
	if _, err := ingester.RunOnce(context.Background()); err != nil {
		t.Fatalf("first ingest: %v", err)
	}
	// Rewind is refused by the schema, so re-processing is forced the way it
	// happens in practice: the same window, examined again.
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

// TestTheCursorCannotRewind. A cursor that could be reset re-walks the whole
// chain every cycle, which presents as a lane that never catches up — with no
// error anywhere.
func TestTheCursorCannotRewind(t *testing.T) {
	f := newIngestFixture(t)
	f.transaction(t, "aa", "confirmed", map[string]string{"out:0": ownedAddress + "|0.005"})
	if _, err := f.ingester(t).RunOnce(context.Background()); err != nil {
		t.Fatalf("ingest: %v", err)
	}
	err := f.db.Exec(`
		UPDATE bitcoin_utxo_ingestion_cursors SET next_position = 0
		 WHERE blockchain_id = ?`, f.blockchainID).Error
	if err == nil || !strings.Contains(err.Error(), "cannot move backwards") {
		t.Fatalf("expected a rewind refusal, got %v", err)
	}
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

// TestObservingTheSpendRetiresTheReservation is the regression test for a
// collision that made settlement unreachable.
//
// spendCoin clears reserved_by_reservation_id — it must, because migration 41
// pins the pointer to the status and a spent coin may not keep one. Consume then
// looked for coins still `reserved` and found none. Since ingestion is what makes
// a spend observable, it ALWAYS got there first: not a race, the normal path,
// every time. The reservation was left `active` holding zero coins, where its
// reserved_amount_sat over-counts every solvency read and
// uq_bitcoin_utxo_reservations_active_withdrawal blocks its withdrawal from ever
// holding coins again.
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

	// Canonical ingestion now observes a transaction spending that coin.
	fundingHash := "0x" + strings.Repeat("aa", 32)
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
	// And the withdrawal-side uniqueness is free again: an active reservation
	// holding nothing would block this network's next one forever.
	if got := f.count(t, `
		SELECT count(*) FROM bitcoin_utxo_reservations
		 WHERE blockchain_id = ? AND status = 'active'`); got != 0 {
		t.Fatalf("active reservations = %d, want none", got)
	}
}

// TestAPartlySpentReservationStaysLive. A reservation over several coins that has
// seen one spent is still holding the rest; retiring it there would release the
// hold on coins no transaction has touched.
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

	// Only one of the two is spent.
	f.transaction(t, "bb", "confirmed", map[string]string{
		fmt.Sprintf("in:%s:0", "0x"+strings.Repeat("aa", 32)): ownedAddress + "|-0.003",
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

// cursorNext reads the lane's high-water mark.
func (f *ingestFixture) cursorNext(t *testing.T) int64 {
	t.Helper()
	return f.count(t, `SELECT next_position FROM bitcoin_utxo_ingestion_cursors
	                    WHERE blockchain_id = ?`)
}

// TestTheLaneJumpsTheEmptyStretchToTheFirstCoin.
//
// The cursor is a block height starting at zero, and the window is bounded by
// MaxPositionsPerRun. A deployment provisioned at the chain head therefore has
// its first deposit thousands of positions above the cursor with NOTHING in
// between, and the lane walked that emptiness a hundred positions at a time.
//
// Measured on signet: the cursor was at 120,800 with the deposit at 322,279,
// moving 200 positions a minute — 16.8 hours before the coin could be seen, and
// every one of those cycles reported success with zero coins created. On
// mainnet the same cold start is over three days. The deposit is credited in
// the ledger the whole time; it is simply not spendable, because the sweep
// reserves from bitcoin_utxos and nothing had been minted there.
//
// Skipping a stretch that holds no confirmed transaction is safe by
// construction: there is no coin to create and no spend to apply, which is
// exactly what "no rows in the window" means.
func TestTheLaneJumpsTheEmptyStretchToTheFirstCoin(t *testing.T) {
	f := newIngestFixture(t)
	// Far past one window of MaxPositionsPerRun, and past fifty of them.
	f.nextPosition = 5000
	_, position := f.transaction(t, "aa", "confirmed", map[string]string{
		"out:0": ownedAddress + "|0.005",
	})

	ingester := f.ingester(t)
	// The fixture seeds its own confirmed transaction at position 1, so the
	// first cycle consumes that. The SECOND is the one under test: from there
	// to the deposit is nothing but empty positions.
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

// TestTheJumpStopsAtUnconfirmedWork is the half that keeps the jump honest.
//
// Skipping empty positions must not skip positions that merely have nothing
// CONFIRMED yet: a transaction still confirming holds its place, and jumping
// over it would mint the coins beyond it first and leave its own outputs to be
// applied after a spend that depends on them.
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
	// Clear the fixture's own position first, so the cycle under test starts
	// ABOVE it and the only way forward is a jump.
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

	// And once it confirms, both are reached.
	testutil.MustExec(t, f.db, `
		UPDATE chain_transactions
		   SET state = 'confirmed', current_confirmation_count = 1,
		       remaining_confirmation_count = 0, progress_percent = 100,
		       confirmed_at = now()
		 WHERE blockchain_id = ? AND state = 'detected'`, f.blockchainID)
	for cycle := 0; cycle < 2; cycle++ {
		if _, err := ingester.RunOnce(context.Background()); err != nil {
			t.Fatalf("ingest after the barrier lifted: %v", err)
		}
	}
	if got := f.coinCount(t); got != 2 {
		t.Fatalf("coins = %d, want both once nothing blocks the way", got)
	}
}
