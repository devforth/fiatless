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

// Ingester materialises the spendable UTXO set from canonical ingestion. The
// Bitcoin decoder already writes each outpoint into chain_effects ("out:<vout>"
// created, "in:<prevtxid>:<prevvout>" spent, with address and amount), so this
// lane reads durable rows and can be stopped and re-run without the scanner
// knowing. A coin enters the set only once its transaction is 'confirmed':
// that removes reorg reversal (a block reorged out before the policy depth
// never created a coin) and makes "in the set" and "safe to spend" the same
// statement, since the reservation lane selects any 'available' coin without
// looking at depth. A deeper reorg is the scanner's halt case; the Bitcoin
// runtime refuses to start unless MaxReorgDepth is below the policy.
type Ingester struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	params       *chaincfg.Params
	config       IngestConfig
}

type IngestConfig struct {
	// MaxPositionsPerRun bounds one cycle in block positions, not transactions:
	// a position is processed whole, or a coin could be created without its spend.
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
	// Replay reports that this cycle worked the trailing range (imported history
	// below the high-water mark) rather than advancing the high-water mark.
	Replay bool
}

// RunOnce advances the lane by one bounded window. next_position is the
// high-water mark and only moves forward; replay_position trails it, is pulled
// back by the history page writer, and marks imported history whose outpoints
// are not materialised yet. The trailing range is drained FIRST: a spend is an
// UPDATE matching an existing row, so applying a spend at the head before the
// trailing lane created the coin would leave an `available` coin the chain
// took long ago.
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
	next, err := i.windowStart(tx, next)
	if err != nil {
		return IngestResult{}, err
	}
	result := IngestResult{FromPosition: next, ToPosition: next}
	upper, err := i.windowEnd(tx, next)
	if err != nil {
		return IngestResult{}, err
	}
	result.ToPosition = upper
	if upper <= next {
		// The trailing cursor moves to the high-water mark even on an empty
		// cycle, so `replay_position < next_position` means exactly "history is owed".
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

// replay materialises imported history in [replay_position, next_position),
// ascending (a coin is created before the block that spent it is applied,
// whatever order the newest-first import discovered them) and skipping to the
// positions that hold confirmed transactions, which bounds the cost.
func (i *Ingester) replay(tx *gorm.DB, cursor cursorPositions) (IngestResult, error) {
	result := IngestResult{FromPosition: cursor.Replay, ToPosition: cursor.Replay, Replay: true}
	// The same barrier the high-water lane uses: a history page lands
	// `detected` and confirms later, and the cursor must not step over it.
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
		// Nothing confirmed in the window: the trailing cursor jumps it in one step.
		result.ToPosition = upper
		return result, i.touchCursor(tx, cursor.Next, upper, 0, 0)
	}
	// Every confirmed position between the first and last selected is in the
	// slice, so the span covers exactly them.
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

// ReplayFrom pulls the trailing cursor back so the lane re-examines position
// and everything above it. The Bitcoin history page writer calls it inside the
// transaction that commits the imported rows, so the obligation is as durable
// as the rows. LEAST, never an assignment: two pages or two wallets each name
// their own oldest position and the lane owes the deepest.
func ReplayFrom(tx *gorm.DB, blockchainID uuid.UUID, position int64) error {
	if tx == nil || blockchainID == uuid.Nil || position < 0 {
		return errors.New(
			"bitcoin UTXO replay requires a transaction, a blockchain ID and a non-negative position")
	}
	// The cursor row may not exist yet (history can be imported before the first
	// cycle); creating it at 0/0 owes nothing until the UPDATE below lowers it.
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

// windowEnd is the exclusive upper bound of positions safe to process now: the
// smallest of the configured window, one past the deepest CONFIRMED
// transaction, and the shallowest transaction still detected or confirming
// (the barrier; the cursor cannot go back to collect coins it skipped).
// 'reverted' is terminal and never a barrier.
// windowStart moves the cursor over positions that hold nothing to do. The
// cursor is a block HEIGHT starting at zero, so a deployment provisioned at the
// chain head has its first deposit hundreds of thousands of positions above it
// with nothing in between, and stepping MaxPositionsPerRun at a time crawls
// that emptiness for hours (16.8 of them on signet, over three days on
// mainnet) while every cycle reports success and creates no coin. The deposit
// is credited in the ledger throughout; it is simply not spendable, because the
// sweep reserves from bitcoin_utxos and nothing was minted there.
//
// The jump is safe by construction: "no confirmed transaction in the stretch"
// is exactly "no coin to create and no spend to apply". It is read from this
// deployment's own durable rows — the lane never asks the node — and it stops
// at the shallowest position still confirming, because a transaction that has
// not confirmed yet holds its place and its outputs must be applied before
// anything that spends them.
func (i *Ingester) windowStart(tx *gorm.DB, next int64) (int64, error) {
	var bounds struct {
		Resume  *int64 `gorm:"column:resume"`
		Barrier *int64 `gorm:"column:barrier"`
	}
	if err := tx.Raw(`
		SELECT
			(SELECT min(inclusion_position) FROM chain_transactions
			  WHERE blockchain_id = ? AND state = 'confirmed'
			    AND inclusion_position >= ?) AS resume,
			(SELECT min(inclusion_position) FROM chain_transactions
			  WHERE blockchain_id = ? AND state IN ('detected', 'confirming')
			    AND inclusion_position >= ?) AS barrier
	`, i.blockchainID, next, i.blockchainID, next).Scan(&bounds).Error; err != nil {
		return 0, fmt.Errorf("find the next bitcoin UTXO position: %w", err)
	}
	start := next
	if bounds.Resume != nil && *bounds.Resume > start {
		start = *bounds.Resume
	}
	// Never past work that has not confirmed: park on it instead and let the
	// window open when it does.
	if bounds.Barrier != nil && *bounds.Barrier < start {
		start = *bounds.Barrier
	}
	return start, nil
}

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

// loadEffects reads one window of confirmed effects. The amount is scaled to
// satoshis in SQL over NUMERIC and a fractional result is refused; a float
// would lose satoshis above 2^53. `owned` is computed rather than filtered on:
// a creation is ours only if it pays an address we hold a key for, but a spend
// is applied unconditionally, since the UPDATE matches only outpoints already
// in the set. Addresses compare exactly (base58check and bech32 are case-significant).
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

// apply materialises creations first and spends second: a transaction can spend
// an output created earlier in the same block, and spends-first would silently
// no-op that case.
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
	// Reservations whose coins this window spent, closed after the loop: a
	// reservation over several coins is finished only when the last is gone.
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
// It belongs to ingestion because observing the spend and retiring the hold are
// one fact: spendCoin clears reserved_by_reservation_id, so a later Consume
// finds no `reserved` coins and the reservation would sit `active` holding
// nothing, over-counting every solvency read. The ledger side of settlement
// still belongs to the outbound lane, which settles on this terminal state.
func closeSpentReservation(tx *gorm.DB, reservationID uuid.UUID) error {
	// Only when nothing is left; one spent coin of three leaves the hold live.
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
		// A creation effect always carries a positive amount; anything else is a
		// decoder bug, not a zero-value coin.
		return 0, fmt.Errorf(
			"bitcoin coin %s:%d has a non-positive amount %d",
			effect.TxHash, vout, effect.AmountSat)
	}
	script, err := i.scriptFor(effect.Address)
	if err != nil {
		return 0, err
	}
	// ON CONFLICT DO NOTHING against the outpoint unique index makes a re-run
	// of the same window free, which is what lets the cursor be imprecise.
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

// spendCoin marks an outpoint spent if we hold it and reports which reservation
// was holding it, so the caller can retire that hold in the same transaction.
// Zero rows is ordinary: most inputs spend coins that were never ours. The
// predicate covers `available` too, because canonical ingestion is the
// authority on what happened regardless of what was reserved.
func (i *Ingester) spendCoin(
	tx *gorm.DB, effect effectRow, outpoint spentRef,
) (int, *uuid.UUID, error) {
	var rows []struct {
		ReservationID *uuid.UUID `gorm:"column:spent_by_reservation_id"`
	}
	// The pointer is carried over, not merely cleared: a spent coin may not keep
	// reserved_by_reservation_id, and settlement reads which reservation the
	// coin was committed to. SET expressions see the row as it was.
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

// touchCursor writes both positions together: the invariant is the relation
// between them (replay < next means history is owed).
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

// scriptFor derives an output's locking script from its address; it is a pure
// function of the address for every standard type, and the signer goes through
// the same path so the two agree.
func (i *Ingester) scriptFor(address string) ([]byte, error) {
	decoded, err := btcaddress.DecodeAddress(address, i.params)
	if err != nil {
		return nil, fmt.Errorf("decode bitcoin address %q: %w", address, err)
	}
	if !decoded.IsForNet(i.params) {
		// A coin at another network's address would count toward the balance
		// while being permanently unspendable.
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

// spentOutpoint reads "in:<prevtxid>:<prevvout>"; the txid contains no colon,
// so splitting on the last colon is unambiguous.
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
