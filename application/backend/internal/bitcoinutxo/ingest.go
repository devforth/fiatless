package bitcoinutxo

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	btcaddress "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Ingester materialises the spendable UTXO set from canonical ingestion.
//
// # Where the data comes from, and why nothing new had to be plumbed
//
// The Bitcoin decoder already writes everything this needs into chain_effects.
// An outpoint's identity IS the effect key — "out:<vout>" for a coin created,
// "in:<prevtxid>:<prevvout>" for one spent — and the address and amount sit
// beside it. So this lane reads durable canonical rows rather than tapping the
// scanner, which means it can be run, stopped, and re-run without the scanner
// knowing or caring.
//
// # Why it runs off CONFIRMATION rather than off block ingestion
//
// A coin enters the set only once its transaction reaches state='confirmed'.
// That does two things, and both matter more than the latency it costs:
//
//   - It removes reorg reversal entirely. A block reorged out before it reached
//     the confirmation policy's depth never created a coin, so there is nothing
//     to un-create and nothing to un-spend. Materialising at ingestion instead
//     would need every creation and spend reversed on rewind — and by then the
//     coin may be RESERVED or already signed, which is not a state a reversal
//     can undo.
//   - It closes a hole in the reservation lane, which selects any coin with
//     status='available' and does not look at depth. Gating entry on
//     confirmation makes "in the set" and "safe to spend" the same statement.
//
// A reorg deeper than the confirmation policy remains the scanner's halt case,
// exactly as on every other chain. This lane inherits that boundary rather than
// inventing a second one — and it is a boundary rather than a hope because the
// Bitcoin runtime refuses to start unless MaxReorgDepth is below the policy, so
// a rewind that would reach a materialised coin exhausts the scanner's search
// and halts it instead of being repaired.
type Ingester struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	params       *chaincfg.Params
	config       IngestConfig
}

type IngestConfig struct {
	// MaxPositionsPerRun bounds one cycle. It is a count of BLOCK POSITIONS, not
	// of transactions, because a position is processed whole: splitting one
	// block's effects across two runs could materialise its creations without
	// its spends and leave a coin briefly available that is already gone.
	MaxPositionsPerRun int64
}

func (c IngestConfig) withDefaults() IngestConfig {
	if c.MaxPositionsPerRun <= 0 {
		c.MaxPositionsPerRun = 100
	}
	return c
}

func NewIngester(
	db *gorm.DB, blockchainID uuid.UUID, params *chaincfg.Params, config IngestConfig,
) (*Ingester, error) {
	if db == nil || blockchainID == uuid.Nil || params == nil {
		return nil, errors.New(
			"bitcoin UTXO ingester requires a database, a blockchain ID and network parameters")
	}
	return &Ingester{
		db: db, blockchainID: blockchainID, params: params,
		config: config.withDefaults(),
	}, nil
}

// IngestResult reports one cycle. The counts exist because a lane that is running
// and finding nothing looks exactly like a lane that is not running.
type IngestResult struct {
	FromPosition int64
	ToPosition   int64
	CoinsCreated int
	CoinsSpent   int
	// Replay reports that this cycle worked the trailing range — imported
	// history below the high-water mark — rather than advancing the high-water
	// mark itself. It is observability, and it is the only way to tell a lane
	// that is catching up on an enrolled wallet from one that is idle.
	Replay bool
}

// RunOnce advances the lane by one bounded window.
//
// # Why the trailing range is drained FIRST
//
// The lane has two positions (migration 100). next_position is the high-water
// mark and only moves forward; replay_position trails it, is pulled back by the
// history page writer, and marks the range holding imported history whose
// outpoints are not materialised yet.
//
// Draining that range before the high-water mark moves again is a money
// correctness requirement, not a scheduling preference. Marking a coin spent is
// an UPDATE that matches an existing row, so if the high-water lane applied a
// spend at position 5100 while the trailing lane had not yet CREATED the coin
// at position 800, the spend would match nothing, the creation would follow,
// and the set would hold an `available` coin that the chain took years ago —
// offered to the signer as fundable money that does not exist.
func (i *Ingester) RunOnce(ctx context.Context) (IngestResult, error) {
	var result IngestResult
	err := i.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		cursor, err := i.lockCursor(tx)
		if err != nil {
			return err
		}
		if cursor.Replay < cursor.Next {
			result, err = i.replay(tx, cursor)
			return err
		}
		result, err = i.advance(tx, cursor.Next)
		return err
	})
	if err != nil {
		return IngestResult{}, err
	}
	return result, nil
}

// advance is the high-water lane: one bounded window of newly confirmed blocks.
func (i *Ingester) advance(tx *gorm.DB, next int64) (IngestResult, error) {
	result := IngestResult{FromPosition: next, ToPosition: next}
	upper, err := i.windowEnd(tx, next)
	if err != nil {
		return IngestResult{}, err
	}
	result.ToPosition = upper
	if upper <= next {
		// The trailing cursor is moved to the high-water mark even on an empty
		// cycle. The two are equal whenever nothing is owed, which is what makes
		// `replay_position < next_position` mean exactly "history is owed".
		return result, i.touchCursor(tx, next, next, 0, 0)
	}
	effects, err := i.loadEffects(tx, next, upper)
	if err != nil {
		return IngestResult{}, err
	}
	created, spent, err := i.apply(tx, effects)
	if err != nil {
		return IngestResult{}, err
	}
	result.CoinsCreated, result.CoinsSpent = created, spent
	return result, i.touchCursor(tx, upper, upper, created, spent)
}

// replay materialises imported history in [replay_position, next_position).
//
// It walks ASCENDING and it skips straight to the positions that actually hold
// confirmed transactions. The ascent is the correctness property — a coin is
// always created before the block that spent it is applied, whatever order the
// newest-first history import discovered them in. The skip is what keeps the
// cost bounded: a wallet enrolled with a transaction from a hundred thousand
// blocks ago owes this lane the handful of positions it appears in, not a
// hundred thousand empty windows.
func (i *Ingester) replay(tx *gorm.DB, cursor cursorPositions) (IngestResult, error) {
	result := IngestResult{FromPosition: cursor.Replay, ToPosition: cursor.Replay, Replay: true}
	// The same barrier the high-water lane uses. A history page lands
	// `detected` and confirms later, so without it the trailing cursor would
	// step straight over the imported transaction it was pulled back for and
	// never return — the exact silent miss this lane exists to close.
	upper, err := i.replayEnd(tx, cursor.Replay, cursor.Next)
	if err != nil {
		return IngestResult{}, err
	}
	if upper <= cursor.Replay {
		result.ToPosition = cursor.Replay
		return result, i.touchCursor(tx, cursor.Next, cursor.Replay, 0, 0)
	}
	positions, err := i.confirmedPositions(tx, cursor.Replay, upper)
	if err != nil {
		return IngestResult{}, err
	}
	if len(positions) == 0 {
		// Nothing confirmed anywhere in the window, so the whole window is owed
		// nothing and the trailing cursor jumps it in one step.
		result.ToPosition = upper
		return result, i.touchCursor(tx, cursor.Next, upper, 0, 0)
	}
	// The selection is ascending and contiguous in the sense that matters:
	// every confirmed position between the first and last selected one is in
	// the slice, so the span below covers exactly them.
	span := positions[len(positions)-1] + 1
	effects, err := i.loadEffects(tx, positions[0], span)
	if err != nil {
		return IngestResult{}, err
	}
	created, spent, err := i.apply(tx, effects)
	if err != nil {
		return IngestResult{}, err
	}
	result.ToPosition, result.CoinsCreated, result.CoinsSpent = span, created, spent
	return result, i.touchCursor(tx, cursor.Next, span, created, spent)
}

// ReplayFrom pulls the trailing cursor back so the lane re-examines position and
// everything above it.
//
// It is called by the Bitcoin history page writer INSIDE the transaction that
// commits the imported canonical rows, which is what makes the obligation
// exactly as durable as the rows that created it: a crash cannot leave imported
// history with no record that its outpoints are still owed.
//
// LEAST, never an assignment. Two pages of one wallet's history, or two wallets
// enrolled at once, each name their own oldest position, and the lane owes the
// deepest of them.
func ReplayFrom(tx *gorm.DB, blockchainID uuid.UUID, position int64) error {
	if tx == nil || blockchainID == uuid.Nil || position < 0 {
		return errors.New(
			"bitcoin UTXO replay requires a transaction, a blockchain ID and a non-negative position")
	}
	// The cursor row may not exist yet: history for a pre-cutover wallet can be
	// imported before the ingester's first cycle has ever run. Creating it here
	// starts both positions at 0, which owes nothing and is corrected by the
	// UPDATE below only if position is genuinely lower than what is recorded.
	if err := tx.Exec(`
		INSERT INTO bitcoin_utxo_ingestion_cursors (blockchain_id)
		VALUES (?) ON CONFLICT (blockchain_id) DO NOTHING
	`, blockchainID).Error; err != nil {
		return fmt.Errorf("create bitcoin UTXO cursor: %w", err)
	}
	if err := tx.Exec(`
		UPDATE bitcoin_utxo_ingestion_cursors
		   SET replay_position = ?, updated_at = clock_timestamp()
		 WHERE blockchain_id = ? AND replay_position > ?
	`, position, blockchainID, position).Error; err != nil {
		return fmt.Errorf("pull back the bitcoin UTXO replay cursor: %w", err)
	}
	return nil
}

// cursorPositions is the lane's two positions, read under the row lock.
type cursorPositions struct {
	Next   int64 `gorm:"column:next_position"`
	Replay int64 `gorm:"column:replay_position"`
}

func (i *Ingester) lockCursor(tx *gorm.DB) (cursorPositions, error) {
	if err := tx.Exec(`
		INSERT INTO bitcoin_utxo_ingestion_cursors (blockchain_id)
		VALUES (?) ON CONFLICT (blockchain_id) DO NOTHING
	`, i.blockchainID).Error; err != nil {
		return cursorPositions{}, fmt.Errorf("create bitcoin UTXO cursor: %w", err)
	}
	var row cursorPositions
	result := tx.Raw(`
		SELECT next_position, replay_position FROM bitcoin_utxo_ingestion_cursors
		 WHERE blockchain_id = ? FOR UPDATE
	`, i.blockchainID).Scan(&row)
	if result.Error != nil {
		return cursorPositions{}, fmt.Errorf("lock bitcoin UTXO cursor: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return cursorPositions{}, errors.New("bitcoin UTXO cursor vanished after upsert")
	}
	return row, nil
}

// replayEnd bounds the trailing window at the shallowest position still holding
// unconfirmed work, exactly as windowEnd does for the high-water lane, and never
// past the high-water mark itself.
func (i *Ingester) replayEnd(tx *gorm.DB, from, ceiling int64) (int64, error) {
	var bounds struct {
		Barrier *int64 `gorm:"column:barrier"`
	}
	if err := tx.Raw(`
		SELECT min(inclusion_position) AS barrier FROM chain_transactions
		 WHERE blockchain_id = ? AND state IN ('detected', 'confirming')
		   AND inclusion_position >= ?
	`, i.blockchainID, from).Scan(&bounds).Error; err != nil {
		return 0, fmt.Errorf("bound the bitcoin UTXO replay window: %w", err)
	}
	if bounds.Barrier != nil && *bounds.Barrier < ceiling {
		return *bounds.Barrier, nil
	}
	return ceiling, nil
}

// confirmedPositions is the skip: the next bounded run of positions in the
// window that actually hold confirmed transactions, ascending.
func (i *Ingester) confirmedPositions(tx *gorm.DB, from, to int64) ([]int64, error) {
	var positions []int64
	if err := tx.Raw(`
		SELECT DISTINCT inclusion_position FROM chain_transactions
		 WHERE blockchain_id = ? AND state = 'confirmed'
		   AND inclusion_position >= ? AND inclusion_position < ?
		 ORDER BY inclusion_position
		 LIMIT ?
	`, i.blockchainID, from, to, i.config.MaxPositionsPerRun).Scan(&positions).Error; err != nil {
		return nil, fmt.Errorf("select bitcoin UTXO replay positions: %w", err)
	}
	return positions, nil
}

// windowEnd is the exclusive upper bound of positions safe to process now.
//
// Three things bound it, and the smallest wins:
//
//  1. the configured window, so one cycle is bounded;
//  2. one past the deepest CONFIRMED transaction, since nothing beyond it is
//     ready;
//  3. the shallowest transaction still detected or confirming — the BARRIER.
//     Processing past a position that still holds unconfirmed work would advance
//     the cursor over coins that are not materialised yet, and the cursor cannot
//     go backwards to collect them.
//
// 'reverted' is deliberately not a barrier. It is terminal: a reverted
// transaction never created a coin, and treating it as pending would stall the
// lane permanently behind a transaction that is never coming.
func (i *Ingester) windowEnd(tx *gorm.DB, next int64) (int64, error) {
	var bounds struct {
		Frontier *int64 `gorm:"column:frontier"`
		Barrier  *int64 `gorm:"column:barrier"`
	}
	if err := tx.Raw(`
		SELECT
			(SELECT max(inclusion_position) FROM chain_transactions
			  WHERE blockchain_id = ? AND state = 'confirmed') AS frontier,
			(SELECT min(inclusion_position) FROM chain_transactions
			  WHERE blockchain_id = ? AND state IN ('detected', 'confirming')
			    AND inclusion_position >= ?) AS barrier
	`, i.blockchainID, i.blockchainID, next).Scan(&bounds).Error; err != nil {
		return 0, fmt.Errorf("bound the bitcoin UTXO ingestion window: %w", err)
	}
	if bounds.Frontier == nil {
		return next, nil
	}
	upper := *bounds.Frontier + 1
	if capped := next + i.config.MaxPositionsPerRun; capped < upper {
		upper = capped
	}
	if bounds.Barrier != nil && *bounds.Barrier < upper {
		upper = *bounds.Barrier
	}
	if upper < next {
		return next, nil
	}
	return upper, nil
}

// effectRow is one canonical effect with the provenance a coin must record.
type effectRow struct {
	ChainTransactionID uuid.UUID `gorm:"column:chain_transaction_id"`
	TxHash             string    `gorm:"column:tx_hash"`
	BlockID            uuid.UUID `gorm:"column:inclusion_block_id"`
	Position           int64     `gorm:"column:inclusion_position"`
	EffectKey          string    `gorm:"column:effect_key"`
	Address            string    `gorm:"column:address"`
	AmountSat          int64     `gorm:"column:amount_sat"`
	Owned              bool      `gorm:"column:owned"`
}

// loadEffects reads one window of confirmed effects.
//
// The amount is scaled to satoshis in SQL, over NUMERIC, and the query refuses a
// fractional result. Doing it in Go would mean parsing a decimal string; doing it
// in float would lose satoshis above 2^53, which is inside Bitcoin's supply.
//
// `owned` is computed rather than filtered on, because the two effect directions
// need different treatment: a creation is only ours if it pays an address we hold
// a key for, but a SPEND is applied unconditionally — the UPDATE matches only
// outpoints already in our set, which is a stronger and simpler test than any
// address comparison. Addresses are compared EXACTLY: base58check and bech32 are
// case-significant, and folding would produce a string no valid address equals.
func (i *Ingester) loadEffects(tx *gorm.DB, from, to int64) ([]effectRow, error) {
	var rows []effectRow
	if err := tx.Raw(`
		SELECT ct.id AS chain_transaction_id,
		       ct.tx_hash,
		       ct.inclusion_block_id,
		       ct.inclusion_position,
		       ce.effect_key,
		       ce.address,
		       (ce.amount * 100000000)::bigint AS amount_sat,
		       (ce.address IN (
		            SELECT wallet.address
		              FROM wallets AS wallet
		              JOIN wallet_meta AS meta ON meta.id = wallet.meta_id
		             WHERE meta.blockchain_id = ct.blockchain_id
		            UNION ALL
		            SELECT meta.main_wallet
		              FROM wallet_meta AS meta
		             WHERE meta.blockchain_id = ct.blockchain_id
		            UNION ALL
		            -- The bound signer's address, which is what the withdrawal lane
		            -- actually spends from. Nothing in the schema ties
		            -- chain_signer_bindings.main_address to wallet_meta.main_wallet,
		            -- so leaving it out meant a deployment whose two differed would
		            -- materialise no treasury coins at all: every withdrawal would
		            -- report insufficient funds on a fully funded treasury, with no
		            -- error anywhere. Reading it from the same row the signer reads
		            -- makes the two sets agree by construction rather than by luck.
		            SELECT binding.main_address
		              FROM chain_signer_bindings AS binding
		             WHERE binding.blockchain_id = ct.blockchain_id
		               AND binding.activated_at <= clock_timestamp()
		       )) AS owned
		  FROM chain_transactions AS ct
		  JOIN chain_events AS ev
		    ON ev.blockchain_id = ct.blockchain_id
		   AND ev.tx_id = ct.tx_hash
		   AND ev.status = 'canonical'
		  JOIN chain_effects AS ce
		    ON ce.event_id = ev.id AND ce.blockchain_id = ev.blockchain_id
		 WHERE ct.blockchain_id = ?
		   AND ct.state = 'confirmed'
		   AND ct.inclusion_position >= ? AND ct.inclusion_position < ?
		   AND ct.inclusion_block_id IS NOT NULL
		   AND ce.amount * 100000000 = trunc(ce.amount * 100000000)
		 ORDER BY ct.inclusion_position, ct.tx_hash, ce.effect_index
	`, i.blockchainID, from, to).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("load confirmed bitcoin effects: %w", err)
	}
	return rows, nil
}

// apply materialises creations first and spends second.
//
// The order is load-bearing WITHIN a window: a transaction can spend an output
// created by an earlier transaction in the same block, so the coin has to exist
// before the spend can find it. Doing spends first would silently no-op that
// case and leave a spent coin sitting in the set as available.
func (i *Ingester) apply(tx *gorm.DB, effects []effectRow) (int, int, error) {
	created := 0
	for _, effect := range effects {
		vout, isCreation := creationVout(effect.EffectKey)
		if !isCreation || !effect.Owned {
			continue
		}
		inserted, err := i.createCoin(tx, effect, vout)
		if err != nil {
			return 0, 0, err
		}
		created += inserted
	}

	spent := 0
	// Reservations whose coins this window spent. They are closed after the loop
	// rather than inside it, because a reservation holding several coins is only
	// finished once the last of them is gone.
	touched := make(map[uuid.UUID]struct{})
	for _, effect := range effects {
		outpoint, isSpend := spentOutpoint(effect.EffectKey)
		if !isSpend {
			continue
		}
		marked, reservationID, err := i.spendCoin(tx, effect, outpoint)
		if err != nil {
			return 0, 0, err
		}
		spent += marked
		if reservationID != nil {
			touched[*reservationID] = struct{}{}
		}
	}
	for reservationID := range touched {
		if err := closeSpentReservation(tx, reservationID); err != nil {
			return 0, 0, err
		}
	}
	return created, spent, nil
}

// closeSpentReservation retires a reservation whose coins have all been spent.
//
// # Why this belongs to ingestion and not to a settlement lane
//
// Observing the spend and retiring the hold are ONE fact, and splitting them was
// a real defect: spendCoin clears reserved_by_reservation_id (migration 41 pins
// the pointer to the status, so a spent coin cannot keep one), and Consume then
// looked for coins that were still `reserved` and found none. Since ingestion is
// what makes a spend observable, it always got there first — so Consume could
// never succeed, and the reservation sat `active` holding nothing, over-counting
// every solvency read and blocking its withdrawal from ever reserving again.
//
// Closing it here makes the two writes atomic. The ledger side of settlement
// still belongs to the outbound lane; what it settles ON is this terminal state,
// which is durable and observable.
func closeSpentReservation(tx *gorm.DB, reservationID uuid.UUID) error {
	// Only when nothing is left. A reservation over three coins that has seen one
	// spent is still live, and retiring it would release the hold on the other two.
	result := tx.Exec(`
		UPDATE bitcoin_utxo_reservations AS reservation
		   SET status = 'consumed',
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       terminal_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE reservation.id = ? AND reservation.status = 'active'
		   AND NOT EXISTS (
		       SELECT 1 FROM bitcoin_utxos AS coin
		        WHERE coin.reserved_by_reservation_id = reservation.id
		   )
	`, reservationID)
	if result.Error != nil {
		return fmt.Errorf("close spent bitcoin reservation %s: %w", reservationID, result.Error)
	}
	return nil
}

func (i *Ingester) createCoin(tx *gorm.DB, effect effectRow, vout uint32) (int, error) {
	if effect.AmountSat <= 0 {
		// A creation effect always carries a positive amount; a non-positive one
		// means the effect key and the sign disagree, which is a decoder bug
		// rather than something to file away as a zero-value coin.
		return 0, fmt.Errorf(
			"bitcoin coin %s:%d has a non-positive amount %d",
			effect.TxHash, vout, effect.AmountSat)
	}
	script, err := i.scriptFor(effect.Address)
	if err != nil {
		return 0, err
	}
	// ON CONFLICT DO NOTHING against the outpoint unique index is what makes a
	// re-run of the same window free. It is not defensive: the cursor is allowed
	// to be imprecise precisely because this is idempotent.
	result := tx.Exec(`
		INSERT INTO bitcoin_utxos (
			id, blockchain_id, txid, vout, address, script_pubkey, amount_sat,
			observed_block_id, observed_position, chain_transaction_id, status
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'available')
		ON CONFLICT (blockchain_id, txid, vout) DO NOTHING
	`, uuid.New(), i.blockchainID, effect.TxHash, vout, effect.Address, script,
		effect.AmountSat, effect.BlockID, effect.Position, effect.ChainTransactionID)
	if result.Error != nil {
		return 0, fmt.Errorf("create bitcoin coin %s:%d: %w", effect.TxHash, vout, result.Error)
	}
	return int(result.RowsAffected), nil
}

// spendCoin marks an outpoint spent if we hold it.
//
// Zero rows is the ordinary case and not an error: most inputs on the chain spend
// coins that were never ours. The predicate also covers `available` rather than
// only `reserved`, because canonical ingestion is the authority on what happened
// regardless of what this system reserved — a co-signed script may be spent by
// somebody else entirely.
// spendCoin marks an outpoint spent and reports which reservation, if any, was
// holding it — so the caller can retire that hold in the same transaction.
func (i *Ingester) spendCoin(
	tx *gorm.DB, effect effectRow, outpoint spentRef,
) (int, *uuid.UUID, error) {
	var rows []struct {
		ReservationID *uuid.UUID `gorm:"column:spent_by_reservation_id"`
	}
	// The pointer is CARRIED OVER, not merely cleared. Migration 41 pins
	// reserved_by_reservation_id to the status, so a spent coin may not keep one
	// — and the fact it held is permanent evidence settlement reads: which
	// reservation this coin was committed to when the chain took it. Every SET
	// expression is evaluated against the row as it was, so the copy sees the
	// pointer the same statement clears, and RETURNING then reads it back.
	result := tx.Raw(`
		UPDATE bitcoin_utxos
		   SET status = 'spent',
		       spent_by_reservation_id = reserved_by_reservation_id,
		       reserved_by_reservation_id = NULL,
		       spent_by_txid = ?,
		       spent_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE blockchain_id = ? AND txid = ? AND vout = ? AND status <> 'spent'
		RETURNING spent_by_reservation_id
	`, effect.TxHash, i.blockchainID, outpoint.txID, outpoint.vout).Scan(&rows)
	if result.Error != nil {
		return 0, nil, fmt.Errorf("spend bitcoin coin %s:%d: %w",
			outpoint.txID, outpoint.vout, result.Error)
	}
	if len(rows) == 0 {
		return 0, nil, nil
	}
	return len(rows), rows[0].ReservationID, nil
}

// touchCursor writes both positions. They are written together because the
// invariant that matters is the RELATION between them — replay < next means
// history is owed — and a writer that could move one without the other would be
// able to state that silently.
func (i *Ingester) touchCursor(tx *gorm.DB, next, replay int64, created, spent int) error {
	return tx.Exec(`
		UPDATE bitcoin_utxo_ingestion_cursors
		   SET next_position = ?,
		       replay_position = ?,
		       last_run_at = clock_timestamp(),
		       coins_created = coins_created + ?,
		       coins_spent = coins_spent + ?,
		       updated_at = clock_timestamp()
		 WHERE blockchain_id = ?
	`, next, replay, created, spent, i.blockchainID).Error
}

// scriptFor derives an output's locking script from its address.
//
// The script is not carried through canonical ingestion, and it does not need to
// be: for every standard address type it is a pure function of the address, and
// an address whose script cannot be derived is a coin this deployment could not
// spend anyway. Deriving it here also guarantees the reservation lane and the
// signer agree, since both go through this same path.
func (i *Ingester) scriptFor(address string) ([]byte, error) {
	decoded, err := btcaddress.DecodeAddress(address, i.params)
	if err != nil {
		return nil, fmt.Errorf("decode bitcoin address %q: %w", address, err)
	}
	if !decoded.IsForNet(i.params) {
		// An address for another network would produce a script we hold no key
		// for, and a coin under it would be permanently unspendable while
		// counting toward the balance.
		return nil, fmt.Errorf("bitcoin address %q is not for network %s",
			address, i.params.Name)
	}
	script, err := txscript.PayToAddrScript(decoded)
	if err != nil {
		return nil, fmt.Errorf("build script for bitcoin address %q: %w", address, err)
	}
	return script, nil
}

type spentRef struct {
	txID string
	vout uint32
}

// creationVout reads "out:<vout>", the effect key the Bitcoin decoder writes for
// a created output.
func creationVout(effectKey string) (uint32, bool) {
	rest, found := strings.CutPrefix(effectKey, "out:")
	if !found {
		return 0, false
	}
	index, err := strconv.ParseUint(rest, 10, 32)
	if err != nil {
		return 0, false
	}
	return uint32(index), true
}

// spentOutpoint reads "in:<prevtxid>:<prevvout>".
//
// The txid is 0x-prefixed and contains no colon, so splitting on the LAST colon
// is unambiguous.
func spentOutpoint(effectKey string) (spentRef, bool) {
	rest, found := strings.CutPrefix(effectKey, "in:")
	if !found {
		return spentRef{}, false
	}
	separator := strings.LastIndex(rest, ":")
	if separator <= 0 {
		return spentRef{}, false
	}
	txID := rest[:separator]
	index, err := strconv.ParseUint(rest[separator+1:], 10, 32)
	if err != nil || !validHash(txID) {
		return spentRef{}, false
	}
	return spentRef{txID: txID, vout: uint32(index)}, true
}
