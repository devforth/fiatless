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

// Coins enter the set only once confirmed: reservation selects any `available` coin without checking depth.
type Ingester struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	params       *chaincfg.Params
	config       IngestConfig
}

type IngestConfig struct {
	// Counts positions, not transactions: a position is processed whole, or a coin could be created without its spend.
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

// The counts tell a running-but-idle lane from a stopped one.
type IngestResult struct {
	FromPosition int64
	ToPosition   int64
	CoinsCreated int
	CoinsSpent   int
	Replay       bool
}

// The replay range drains first: a spend only UPDATEs an existing coin, so applying it before the
// coin is created would leave `available` a coin the chain already spent.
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
		// Move replay with next even when empty: replay < next must mean exactly "history is owed".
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

// Ascending whatever order the import found them, so a coin exists before its spend applies.
func (i *Ingester) replay(tx *gorm.DB, cursor cursorPositions) (IngestResult, error) {
	result := IngestResult{FromPosition: cursor.Replay, ToPosition: cursor.Replay, Replay: true}
	// A history page lands `detected` and confirms later; the cursor must not step over it.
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
		result.ToPosition = upper
		return result, i.touchCursor(tx, cursor.Next, upper, 0, 0)
	}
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

// Call inside the transaction that commits the imported rows.
// LEAST, never an assignment: concurrent pages each name their oldest position, and the lane owes the deepest.
func ReplayFrom(tx *gorm.DB, blockchainID uuid.UUID, position int64) error {
	if tx == nil || blockchainID == uuid.Nil || position < 0 {
		return errors.New(
			"bitcoin UTXO replay requires a transaction, a blockchain ID and a non-negative position")
	}
	// History can arrive before the first cycle; a fresh 0/0 cursor owes nothing until the UPDATE lowers it.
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

// Jumps empty stretches: no confirmed transaction there means no coin to create and no spend to apply.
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
	// Never past unconfirmed work: its outputs must apply before anything that spends them.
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
	// Stop at unconfirmed work: the cursor never comes back for coins it skipped.
	if bounds.Barrier != nil && *bounds.Barrier < upper {
		upper = *bounds.Barrier
	}
	if upper < next {
		return next, nil
	}
	return upper, nil
}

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

// Satoshis scale over NUMERIC: a float loses satoshis above 2^53. Addresses compare case-sensitively.
// `owned` is computed, not filtered on: a spend applies regardless, since the UPDATE matches only our coins.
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

// Creations before spends: a tx can spend an output created earlier in the same block.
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
	// Closed after the loop: a reservation is finished only when its last coin is spent.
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

// Must run with the spend: a hold left open would sit `active` holding nothing and over-count solvency.
func closeSpentReservation(tx *gorm.DB, reservationID uuid.UUID) error {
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
		return 0, fmt.Errorf(
			"bitcoin coin %s:%d has a non-positive amount %d",
			effect.TxHash, vout, effect.AmountSat)
	}
	script, err := i.scriptFor(effect.Address)
	if err != nil {
		return 0, err
	}
	// ON CONFLICT DO NOTHING makes re-running a window free, which lets the cursor be imprecise.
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

// Zero rows is ordinary: most inputs were never ours. Matches `available` too: the chain outranks our reservations.
func (i *Ingester) spendCoin(
	tx *gorm.DB, effect effectRow, outpoint spentRef,
) (int, *uuid.UUID, error) {
	var rows []struct {
		ReservationID *uuid.UUID `gorm:"column:spent_by_reservation_id"`
	}
	// Carry the pointer over, not just clear it: settlement reads which reservation spent the coin. SET sees the old row.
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

func (i *Ingester) scriptFor(address string) ([]byte, error) {
	decoded, err := btcaddress.DecodeAddress(address, i.params)
	if err != nil {
		return nil, fmt.Errorf("decode bitcoin address %q: %w", address, err)
	}
	if !decoded.IsForNet(i.params) {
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
