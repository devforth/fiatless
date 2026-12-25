package bitcoinutxo

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/tasks"

	btcaddress "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Coins enter the set only once confirmed: reservation checks the depth of a coinbase coin alone (MatureCoin).
type Ingester struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	params       *chaincfg.Params
	config       IngestConfig
}

type IngestConfig struct {
	// Counts positions, not transactions: a position is processed whole, or a coin could be created without its spend.
	MaxPositionsPerRun int64
	// Bounds the effects a run loads, so a dust storm cannot outgrow its deadline; a lone position is taken whole.
	MaxEffectsPerRun int64
}

func (c IngestConfig) withDefaults() IngestConfig {
	if c.MaxPositionsPerRun <= 0 {
		c.MaxPositionsPerRun = 100
	}
	if c.MaxEffectsPerRun <= 0 {
		c.MaxEffectsPerRun = 20_000
	}
	return c
}

// A cut run wrote nothing, and the next one retries the same window.
var ErrRunCut = errors.New("bitcoin UTXO ingestion run was cut by its deadline before it committed")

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
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			// A run cut waiting for the cursor, which another replica holds, never chose a window.
			window := "before it chose its window"
			if result.ToPosition > 0 {
				window = fmt.Sprintf("positions %d to %d", result.FromPosition,
					max(result.FromPosition, result.ToPosition-1))
			} else if i.cursorMovedRecently(ctx) {
				// The lane moves under another run: a heartbeat, not a failed cycle.
				return IngestResult{}, fmt.Errorf("%w: another run holds the Bitcoin UTXO cursor", tasks.ErrContended)
			}
			return IngestResult{}, fmt.Errorf("%w, %s (see %s): %w", ErrRunCut, window, runCutDoc, err)
		}
		return IngestResult{}, err
	}
	return result, nil
}

// The docs section a cut run names.
const runCutDoc = "https://fiatless.devforth.io/operate/alerts/lanes#a-bitcoin-utxo-ingestion-run-cut-by-its-deadline"

// Past this with no committed run, whatever holds the cursor is no run of ours, and a cut fails the cycle again.
const cursorHeldGrace = 5 * time.Minute

// Read on its own clock: the run's context has expired.
func (i *Ingester) cursorMovedRecently(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	var moved bool
	err := i.db.WithContext(ctx).Raw(`
		SELECT COALESCE(last_run_at > clock_timestamp() - make_interval(secs => ?), FALSE)
		  FROM bitcoin_utxo_ingestion_cursors WHERE blockchain_id = ?
	`, cursorHeldGrace.Seconds(), i.blockchainID).Row().Scan(&moved)
	return err == nil && moved
}

// Returns the window with an error too, so a cut run can name it.
func (i *Ingester) advance(tx *gorm.DB, next int64) (IngestResult, error) {
	next, err := i.windowStart(tx, next)
	if err != nil {
		return IngestResult{}, err
	}
	result := IngestResult{FromPosition: next, ToPosition: next}
	upper, err := i.windowEnd(tx, next)
	if err != nil {
		return result, err
	}
	if upper <= next {
		// Move replay with next even when empty: replay < next must mean exactly "history is owed".
		return result, i.touchCursor(tx, next, next, 0, 0)
	}
	if upper, err = i.effectBound(tx, next, upper); err != nil {
		return result, err
	}
	result.ToPosition = upper
	effects, err := i.loadEffects(tx, next, upper)
	if err != nil {
		return result, err
	}
	created, spent, err := i.apply(tx, effects)
	if err != nil {
		return result, err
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
	span, err := i.effectBound(tx, positions[0], positions[len(positions)-1]+1)
	if err != nil {
		return result, err
	}
	result.ToPosition = span
	effects, err := i.loadEffects(tx, positions[0], span)
	if err != nil {
		return result, err
	}
	created, spent, err := i.apply(tx, effects)
	if err != nil {
		return result, err
	}
	result.ToPosition, result.CoinsCreated, result.CoinsSpent = span, created, spent
	return result, i.touchCursor(tx, cursor.Next, span, created, spent)
}

// Call inside the transaction that commits the imported rows.
// LEAST, never an assignment: concurrent pages each name their oldest position, and the lane owes the deepest. Without a
// condition on the position, so it waits for a run in flight that is about to raise it.
func ReplayFrom(tx *gorm.DB, blockchainID uuid.UUID, position int64) error {
	if tx == nil || blockchainID == uuid.Nil || position < 0 {
		return errors.New(
			"bitcoin UTXO replay requires a transaction, a blockchain ID and a non-negative position")
	}
	// History can arrive before the first cycle; a fresh 0/0 cursor owes nothing until the UPDATE lowers it.
	if err := ensureCursor(tx, blockchainID); err != nil {
		return err
	}
	if err := tx.Exec(`
		UPDATE bitcoin_utxo_ingestion_cursors
		   SET replay_position = LEAST(replay_position, ?), updated_at = clock_timestamp()
		 WHERE blockchain_id = ?
	`, position, blockchainID).Error; err != nil {
		return fmt.Errorf("pull back the bitcoin UTXO replay cursor: %w", err)
	}
	return nil
}

// Both cursors, in the transaction of the scanner's rewind: the new branch may hold our transactions below them.
// Without a condition on the position, so it waits for a run in flight that is about to raise them.
func RewindTo(tx *gorm.DB, blockchainID uuid.UUID, position int64) error {
	if err := ensureCursor(tx, blockchainID); err != nil {
		return err
	}
	if err := tx.Exec(`
		UPDATE bitcoin_utxo_ingestion_cursors
		   SET next_position = LEAST(next_position, ?), replay_position = LEAST(replay_position, ?),
		       updated_at = clock_timestamp()
		 WHERE blockchain_id = ?
	`, position, position, blockchainID).Error; err != nil {
		return fmt.Errorf("take the bitcoin UTXO cursor back: %w", err)
	}
	return nil
}

type cursorPositions struct {
	Next   int64 `gorm:"column:next_position"`
	Replay int64 `gorm:"column:replay_position"`
}

func ensureCursor(tx *gorm.DB, blockchainID uuid.UUID) error {
	if err := tx.Exec(`
		INSERT INTO bitcoin_utxo_ingestion_cursors (blockchain_id)
		VALUES (?) ON CONFLICT (blockchain_id) DO NOTHING
	`, blockchainID).Error; err != nil {
		return fmt.Errorf("create bitcoin UTXO cursor: %w", err)
	}
	return nil
}

func (i *Ingester) lockCursor(tx *gorm.DB) (cursorPositions, error) {
	if err := ensureCursor(tx, i.blockchainID); err != nil {
		return cursorPositions{}, err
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

// The first position still unconfirmed, from a network and a position: no window reads past it.
const unconfirmedBarrier = `(SELECT min(inclusion_position) FROM chain_transactions
			  WHERE blockchain_id = ? AND state IN ('detected', 'confirming')
			    AND inclusion_position >= ?)`

func (i *Ingester) replayEnd(tx *gorm.DB, from, ceiling int64) (int64, error) {
	var bounds struct {
		Barrier *int64 `gorm:"column:barrier"`
	}
	if err := tx.Raw(`SELECT `+unconfirmedBarrier+` AS barrier`, i.blockchainID, from).Scan(&bounds).Error; err != nil {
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
			`+unconfirmedBarrier+` AS barrier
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
			`+unconfirmedBarrier+` AS barrier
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

// Ends the window before the position whose effects take the run past MaxEffectsPerRun; the first is taken whole.
func (i *Ingester) effectBound(tx *gorm.DB, from, to int64) (int64, error) {
	var bound struct {
		First *int64 `gorm:"column:first"`
		Cut   *int64 `gorm:"column:cut"`
	}
	if err := tx.Raw(`
		SELECT min(position) AS first, min(position) FILTER (WHERE running > ?) AS cut
		  FROM (SELECT ct.inclusion_position AS position,
		               sum(count(*)) OVER (ORDER BY ct.inclusion_position) AS running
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
		         GROUP BY ct.inclusion_position) AS per_position
	`, i.config.MaxEffectsPerRun, i.blockchainID, from, to).Scan(&bound).Error; err != nil {
		return 0, fmt.Errorf("bound the bitcoin UTXO window by its effects: %w", err)
	}
	switch {
	case bound.Cut == nil:
		return to, nil
	case *bound.Cut == *bound.First:
		return *bound.Cut + 1, nil
	}
	return *bound.Cut, nil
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
	Coinbase           bool      `gorm:"column:coinbase"`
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
		       -- The Bitcoin decoder records no fee for a coinbase alone.
		       ct.fee IS NULL AS coinbase,
		       ce.effect_key,
		       ce.address,
		       (ce.amount * 100000000)::bigint AS amount_sat,
		       -- One index probe per effect: an IN list of every wallet cost each effect a scan of them all.
		       (EXISTS (
		            SELECT 1
		              FROM wallets AS wallet
		              JOIN wallet_meta AS meta ON meta.id = wallet.meta_id
		             WHERE wallet.address = ce.address AND meta.blockchain_id = ct.blockchain_id)
		        -- The treasury, read from the row the withdrawal lane spends by.
		        OR EXISTS (
		            SELECT 1
		              FROM chain_signer_bindings AS binding
		             WHERE binding.main_address = ce.address AND binding.blockchain_id = ct.blockchain_id)) AS owned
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

// Rows per statement: a coin binds at most eleven parameters, far inside the 65535 one statement takes.
const coinBatch = 1000

// Creations before spends: a tx can spend an output created earlier in the same block.
func (i *Ingester) apply(tx *gorm.DB, effects []effectRow) (int, int, error) {
	created, err := i.createCoins(tx, effects)
	if err != nil {
		return 0, 0, err
	}
	spent, touched, err := i.spendCoins(tx, effects)
	if err != nil {
		return 0, 0, err
	}
	// Closed after every spend: a reservation is finished only when its last coin is spent.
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

// ON CONFLICT DO NOTHING makes re-running a window free, which lets the cursor be imprecise.
func (i *Ingester) createCoins(tx *gorm.DB, effects []effectRow) (int, error) {
	created := 0
	rows := make([]string, 0, coinBatch)
	args := make([]any, 0, coinBatch*11)
	flush := func() error {
		if len(rows) == 0 {
			return nil
		}
		result := tx.Exec(`
			INSERT INTO bitcoin_utxos (
				id, blockchain_id, txid, vout, address, script_pubkey, amount_sat,
				observed_block_id, observed_position, chain_transaction_id, coinbase, status
			) VALUES `+strings.Join(rows, ", ")+`
			ON CONFLICT (blockchain_id, txid, vout) DO NOTHING`, args...)
		if result.Error != nil {
			return fmt.Errorf("create bitcoin coin %v:%v and the %d after it: %w",
				args[2], args[3], len(rows)-1, result.Error)
		}
		created += int(result.RowsAffected)
		rows, args = rows[:0], args[:0]
		return nil
	}
	for _, effect := range effects {
		vout, isCreation := creationVout(effect.EffectKey)
		if !isCreation || !effect.Owned {
			continue
		}
		if effect.AmountSat <= 0 {
			return 0, fmt.Errorf(
				"bitcoin coin %s:%d has a non-positive amount %d",
				effect.TxHash, vout, effect.AmountSat)
		}
		script, err := i.scriptFor(effect.Address)
		if err != nil {
			return 0, err
		}
		rows = append(rows, "(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'available')")
		args = append(args, uuid.New(), i.blockchainID, effect.TxHash, vout, effect.Address, script,
			effect.AmountSat, effect.BlockID, effect.Position, effect.ChainTransactionID, effect.Coinbase)
		if len(rows) == coinBatch {
			if err := flush(); err != nil {
				return 0, err
			}
		}
	}
	if err := flush(); err != nil {
		return 0, err
	}
	return created, nil
}

// Zero rows is ordinary: most inputs were never ours. Matches `available` too: the chain outranks our reservations.
// Carries the pointer over, not just clears it: settlement reads which reservation spent the coin. SET sees the old row.
func (i *Ingester) spendCoins(tx *gorm.DB, effects []effectRow) (int, map[uuid.UUID]struct{}, error) {
	spent := 0
	touched := make(map[uuid.UUID]struct{})
	rows := make([]string, 0, coinBatch)
	args := make([]any, 0, coinBatch*3+1)
	flush := func() error {
		if len(rows) == 0 {
			return nil
		}
		var marked []struct {
			ReservationID *uuid.UUID `gorm:"column:spent_by_reservation_id"`
		}
		result := tx.Raw(`
			UPDATE bitcoin_utxos AS coin
			   SET status = 'spent',
			       spent_by_reservation_id = coin.reserved_by_reservation_id,
			       reserved_by_reservation_id = NULL,
			       spent_by_txid = spend.spender,
			       spent_at = clock_timestamp(),
			       updated_at = clock_timestamp()
			  FROM (VALUES `+strings.Join(rows, ", ")+`) AS spend (txid, vout, spender)
			 WHERE coin.blockchain_id = ? AND coin.txid = spend.txid AND coin.vout = spend.vout
			   AND coin.status <> 'spent'
			RETURNING coin.spent_by_reservation_id`, append(args, i.blockchainID)...).Scan(&marked)
		if result.Error != nil {
			return fmt.Errorf("spend bitcoin coin %v:%v and the %d after it: %w",
				args[0], args[1], len(rows)-1, result.Error)
		}
		spent += len(marked)
		for _, coin := range marked {
			if coin.ReservationID != nil {
				touched[*coin.ReservationID] = struct{}{}
			}
		}
		rows, args = rows[:0], args[:0]
		return nil
	}
	for _, effect := range effects {
		outpoint, isSpend := spentOutpoint(effect.EffectKey)
		if !isSpend {
			continue
		}
		rows = append(rows, "(?::text, ?::integer, ?::text)")
		args = append(args, outpoint.txID, int64(outpoint.vout), effect.TxHash)
		if len(rows) == coinBatch {
			if err := flush(); err != nil {
				return 0, nil, err
			}
		}
	}
	if err := flush(); err != nil {
		return 0, nil, err
	}
	return spent, touched, nil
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
