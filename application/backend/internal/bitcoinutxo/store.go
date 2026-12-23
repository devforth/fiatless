package bitcoinutxo

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/chainhash"
	chainbitcoin "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin"
)

type Purpose string

const (
	PurposeWithdrawal    Purpose = "withdrawal"
	PurposeConsolidation Purpose = "consolidation"
)

// Largest-first window: locking every coin would make each reservation contend on all of them.
const candidateWindow = 500

// Every selection of `coin`: Core spends a coinbase output only 100 blocks deep, and the scanner's tip is the yardstick.
const MatureCoin = `(NOT coin.coinbase OR EXISTS (
	SELECT 1 FROM chain_sync_checkpoints AS tip
	 WHERE tip.blockchain_id = coin.blockchain_id AND tip.stream = '` + chainbitcoin.Stream + `'
	   AND tip.next_position >= coin.observed_position + 100))`

var (
	ErrReservationNotFound       = errors.New("bitcoin reservation: not found")
	ErrWithdrawalAlreadyReserved = errors.New("bitcoin reservation: withdrawal already has an active reservation")
)

type Store struct {
	db *gorm.DB
}

func NewStore(db *gorm.DB) (*Store, error) {
	if db == nil {
		return nil, errors.New("bitcoin reservation store requires a database")
	}
	return &Store{db: db}, nil
}

type ReserveRequest struct {
	BlockchainID uuid.UUID
	Purpose      Purpose
	// WithdrawalID is required for PurposeWithdrawal and must be nil otherwise.
	WithdrawalID *uuid.UUID

	TargetSat          int64
	RecipientScript    []byte
	ChangeScript       []byte
	FeeRateSatPerVByte int64

	// A withdrawal spends only treasury coins; deposit coins arrive via the sweep, which debits the depositor.
	// Empty means every coin on the network (consolidation).
	SourceAddresses []string

	Owner         string
	LeaseDuration time.Duration
}

type Reservation struct {
	ID             uuid.UUID
	BlockchainID   uuid.UUID
	WithdrawalID   *uuid.UUID
	Purpose        Purpose
	Status         string
	Coins          []Candidate
	ReservedSat    int64
	FeeSat         int64
	ChangeSat      int64
	TargetSat      int64
	FencingToken   int64
	LeaseOwner     string
	LeaseExpiresAt time.Time
}

// SKIP LOCKED: under contention a funded wallet can get ErrInsufficientFunds, meaning retry shortly.
// Reservations serialise; if that bottlenecks, let attachCoins' conditional UPDATE pick the winner.
func (s *Store) Reserve(ctx context.Context, request ReserveRequest) (*Reservation, error) {
	var reservation *Reservation
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		held, err := ReserveTx(tx, request)
		if err != nil {
			return err
		}
		reservation = held
		return nil
	})
	if err != nil {
		return nil, err
	}
	return reservation, nil
}

func ReserveTx(tx *gorm.DB, request ReserveRequest) (*Reservation, error) {
	if tx == nil {
		return nil, errors.New("bitcoin reservation requires a transaction")
	}
	if err := validateReserveRequest(request); err != nil {
		return nil, err
	}
	reservationID := uuid.New()
	var reservation *Reservation

	err := func() error {
		candidates, err := lockAvailableCoins(
			tx, request.BlockchainID, request.SourceAddresses, nil, false, candidateWindow)
		if err != nil {
			return err
		}
		selection, err := Select(SelectionRequest{
			Candidates:         candidates,
			TargetSat:          request.TargetSat,
			RecipientScript:    request.RecipientScript,
			ChangeScript:       request.ChangeScript,
			FeeRateSatPerVByte: request.FeeRateSatPerVByte,
		})
		if err != nil {
			return err
		}

		leaseExpiresAt, fencingToken, err := insertReservation(
			tx, reservationID, request, selection)
		if err != nil {
			return err
		}
		if err := attachCoins(tx, reservationID, request.BlockchainID, selection.Coins); err != nil {
			return err
		}

		reservation = &Reservation{
			ID: reservationID, BlockchainID: request.BlockchainID,
			WithdrawalID: request.WithdrawalID,
			Purpose:      request.Purpose, Status: "active",
			Coins: selection.Coins, ReservedSat: selection.InputSat,
			FeeSat: selection.FeeSat, ChangeSat: selection.ChangeSat,
			TargetSat: request.TargetSat, FencingToken: fencingToken,
			LeaseOwner: request.Owner, LeaseExpiresAt: leaseExpiresAt,
		}
		return nil
	}()
	if err != nil {
		return nil, err
	}
	return reservation, nil
}

// depositWalletsOnly: a main-wallet coin produces no debit when swept, so the treasury would be credited twice.
func lockAvailableCoins(
	tx *gorm.DB, blockchainID uuid.UUID, sourceAddresses, excludeAddresses []string,
	depositWalletsOnly bool, limit int,
) ([]Candidate, error) {
	var rows []struct {
		ID           uuid.UUID `gorm:"column:id"`
		TxID         string    `gorm:"column:txid"`
		Vout         uint32    `gorm:"column:vout"`
		Address      string    `gorm:"column:address"`
		ScriptPubKey []byte    `gorm:"column:script_pubkey"`
		AmountSat    int64     `gorm:"column:amount_sat"`
	}
	query, arguments := availableCoins(blockchainID, sourceAddresses, excludeAddresses, depositWalletsOnly, limit)
	if err := tx.Raw(query+`
		   FOR UPDATE OF coin SKIP LOCKED`, arguments...).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("lock available bitcoin coins: %w", err)
	}
	candidates := make([]Candidate, 0, len(rows))
	for _, row := range rows {
		candidates = append(candidates, Candidate{
			ID: row.ID, TxID: row.TxID, Vout: row.Vout, Address: row.Address,
			ScriptPubKey: row.ScriptPubKey, AmountSat: row.AmountSat,
		})
	}
	return candidates, nil
}

// Whether the coins a consolidation would take now, as ReserveConsolidationTx selects them, reach minimumSat before
// its fee: below it no fee rate makes the run worth sending, so none opens.
func ConsolidationReaches(tx *gorm.DB, blockchainID uuid.UUID, treasuryAddress string, minimumSat int64) (bool, error) {
	query, arguments := availableCoins(blockchainID, nil, []string{treasuryAddress}, true, maxSelectedInputs)
	var reaches bool
	if err := tx.Raw(`SELECT COALESCE(sum(coin.amount_sat), 0) >= ? FROM (`+query+`) AS coin`,
		append([]any{minimumSat}, arguments...)...).Scan(&reaches).Error; err != nil {
		return false, fmt.Errorf("total the bitcoin coins a consolidation would take: %w", err)
	}
	return reaches, nil
}

func availableCoins(
	blockchainID uuid.UUID, sourceAddresses, excludeAddresses []string, depositWalletsOnly bool, limit int,
) (string, []any) {
	// Addresses compare exactly (base58check and bech32 are case-significant).
	// Skips coins whose creating tx was reverted: nothing retires them, and spending one wedges the lane.
	query := `
		SELECT coin.id, coin.txid, coin.vout, coin.address,
		       coin.script_pubkey, coin.amount_sat
		  FROM bitcoin_utxos AS coin
		  -- Fenced, by key alone: stale statistics otherwise read every transaction of the network once per coin.
		  CROSS JOIN LATERAL (
		      SELECT creator.blockchain_id, creator.state FROM chain_transactions AS creator
		       WHERE creator.id = coin.chain_transaction_id
		      OFFSET 0) AS creator
		 WHERE coin.blockchain_id = ? AND coin.status = 'available'
		   AND creator.blockchain_id = coin.blockchain_id AND creator.state <> 'reverted' AND ` + MatureCoin + `
		   -- Never a legacy (P2PKH) coin: the signer refuses it, as its signature would commit to no amount.
		   AND substring(coin.script_pubkey FROM 1 FOR 1) <> '\x76'::bytea`
	arguments := []any{blockchainID}
	if depositWalletsOnly {
		// EXISTS, not an IN list: deposit wallets grow with every address ever handed out.
		query += `
		   AND EXISTS (
		       SELECT 1
		         FROM wallets AS wallet
		         JOIN deposit_wallets AS deposit
		           ON deposit.wallet_id = wallet.id
		          AND deposit.blockchain_id = coin.blockchain_id
		          AND deposit.status = 'active'
		          AND deposit.history_sync_status = 'completed'
		        WHERE wallet.address = coin.address
		   )`
	}
	if len(sourceAddresses) > 0 {
		query += ` AND coin.address IN ?`
		arguments = append(arguments, sourceAddresses)
	}
	if len(excludeAddresses) > 0 {
		query += ` AND coin.address NOT IN ?`
		arguments = append(arguments, excludeAddresses)
	}
	query += `
		 ORDER BY coin.amount_sat DESC, coin.id
		 LIMIT ?`
	return query, append(arguments, limit)
}

// Writes final totals: the lifecycle trigger freezes them while active and the deferred trigger checks them at commit.
func insertReservation(
	tx *gorm.DB, reservationID uuid.UUID, request ReserveRequest, selection Selection,
) (time.Time, int64, error) {
	var result struct {
		LeaseExpiresAt time.Time `gorm:"column:lease_expires_at"`
		FencingToken   int64     `gorm:"column:lease_fencing_token"`
	}
	// clock_timestamp(), not a Go timestamp: every reader compares the lease window against the database clock.
	err := tx.Raw(`
		INSERT INTO bitcoin_utxo_reservations (
			id, blockchain_id, withdrawal_id, purpose, status,
			lease_owner, lease_acquired_at, lease_expires_at, lease_fencing_token,
			reserved_amount_sat, input_count, created_by, created_at, updated_at)
		VALUES (
			?, ?, ?, ?, 'active',
			?, clock_timestamp(), clock_timestamp() + make_interval(secs => ?), 1,
			?, ?, ?, clock_timestamp(), clock_timestamp())
		RETURNING lease_expires_at, lease_fencing_token
	`,
		reservationID, request.BlockchainID, request.WithdrawalID,
		string(request.Purpose), request.Owner, request.LeaseDuration.Seconds(),
		selection.InputSat, len(selection.Coins), request.Owner,
	).Scan(&result).Error
	if err != nil {
		if isUniqueViolation(err, "uq_bitcoin_utxo_reservations_active_withdrawal") {
			return time.Time{}, 0, ErrWithdrawalAlreadyReserved
		}
		return time.Time{}, 0, fmt.Errorf("insert bitcoin reservation: %w", err)
	}
	return result.LeaseExpiresAt, result.FencingToken, nil
}

// A short row count means a coin changed state since selection.
func attachCoins(
	tx *gorm.DB, reservationID, blockchainID uuid.UUID, coins []Candidate,
) error {
	ids := make([]uuid.UUID, 0, len(coins))
	for _, coin := range coins {
		ids = append(ids, coin.ID)
	}
	// A stale "missing since" would call the coin gone at once the next time a node misses it.
	result := tx.Exec(`
		UPDATE bitcoin_utxos
		   SET status = 'reserved',
		       reserved_by_reservation_id = ?,
		       node_missing_since_position = NULL,
		       updated_at = clock_timestamp()
		 WHERE id IN ? AND blockchain_id = ? AND status = 'available'
	`, reservationID, ids, blockchainID)
	if result.Error != nil {
		return fmt.Errorf("attach coins to bitcoin reservation: %w", result.Error)
	}
	if result.RowsAffected != int64(len(ids)) {
		return fmt.Errorf(
			"bitcoin reservation selected %d coins but held %d",
			len(ids), result.RowsAffected)
	}
	return nil
}

// A terminal reservation returns no coins; its recorded totals are what it held.
func (s *Store) Load(ctx context.Context, reservationID uuid.UUID) (*Reservation, error) {
	if s == nil || s.db == nil || ctx == nil {
		return nil, errors.New("bitcoin reservation load requires a store and a context")
	}
	return LoadTx(s.db.WithContext(ctx), reservationID)
}

func LoadTx(tx *gorm.DB, reservationID uuid.UUID) (*Reservation, error) {
	if tx == nil {
		return nil, errors.New("bitcoin reservation load requires a transaction")
	}
	var row struct {
		ID             uuid.UUID  `gorm:"column:id"`
		BlockchainID   uuid.UUID  `gorm:"column:blockchain_id"`
		WithdrawalID   *uuid.UUID `gorm:"column:withdrawal_id"`
		Purpose        string     `gorm:"column:purpose"`
		Status         string     `gorm:"column:status"`
		ReservedSat    int64      `gorm:"column:reserved_amount_sat"`
		FencingToken   int64      `gorm:"column:lease_fencing_token"`
		LeaseOwner     string     `gorm:"column:lease_owner"`
		LeaseExpiresAt *time.Time `gorm:"column:lease_expires_at"`
	}
	result := tx.Raw(`
		SELECT id, blockchain_id, withdrawal_id, purpose, status,
		       reserved_amount_sat, lease_fencing_token,
		       COALESCE(lease_owner, '') AS lease_owner, lease_expires_at
		  FROM bitcoin_utxo_reservations
		 WHERE id = ?
	`, reservationID).Scan(&row)
	if result.Error != nil {
		return nil, fmt.Errorf("load bitcoin reservation: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return nil, ErrReservationNotFound
	}

	coins, err := loadReservedCoins(tx, reservationID)
	if err != nil {
		return nil, err
	}
	reservation := &Reservation{
		ID: row.ID, BlockchainID: row.BlockchainID, WithdrawalID: row.WithdrawalID, Purpose: Purpose(row.Purpose),
		Status: row.Status, Coins: coins, ReservedSat: row.ReservedSat,
		FencingToken: row.FencingToken, LeaseOwner: row.LeaseOwner,
	}
	if row.LeaseExpiresAt != nil {
		reservation.LeaseExpiresAt = *row.LeaseExpiresAt
	}
	return reservation, nil
}

func validateReserveRequest(request ReserveRequest) error {
	if request.BlockchainID == uuid.Nil {
		return errors.New("bitcoin reservation requires a blockchain")
	}
	switch request.Purpose {
	case PurposeWithdrawal:
		if request.WithdrawalID == nil || *request.WithdrawalID == uuid.Nil {
			return errors.New("a withdrawal reservation must name its withdrawal")
		}
	case PurposeConsolidation:
		if request.WithdrawalID != nil {
			return errors.New("a consolidation reservation must not name a withdrawal")
		}
	default:
		return fmt.Errorf("unknown bitcoin reservation purpose %q", request.Purpose)
	}
	if strings.TrimSpace(request.Owner) == "" || len(request.Owner) > 255 {
		return errors.New("bitcoin reservation requires a lease owner of 1 to 255 characters")
	}
	if request.LeaseDuration <= 0 {
		return errors.New("bitcoin reservation requires a positive lease duration")
	}
	return nil
}

// The CHECK on bitcoin_utxos.spent_by_txid requires this spelling, the one the decoder writes.
func validHash(hash string) bool {
	return chainhash.ValidTransaction(chainhash.Bitcoin, hash)
}

func isUniqueViolation(err error, constraint string) bool {
	var databaseError *pgconn.PgError
	if !errors.As(err, &databaseError) {
		return false
	}
	return databaseError.Code == "23505" && databaseError.ConstraintName == constraint
}

// A rejected broadcast keeps its coins: re-signing must reuse the SAME outpoints.
// A second, disjoint reservation could produce two transactions that both confirm.
func ActiveForWithdrawalTx(
	tx *gorm.DB, blockchainID, withdrawalID uuid.UUID,
) (*Reservation, error) {
	if tx == nil || blockchainID == uuid.Nil || withdrawalID == uuid.Nil {
		return nil, errors.New("bitcoin reservation lookup requires a network and a withdrawal")
	}
	var row struct {
		ID           uuid.UUID `gorm:"column:id"`
		ReservedSat  int64     `gorm:"column:reserved_amount_sat"`
		FencingToken int64     `gorm:"column:lease_fencing_token"`
		LeaseOwner   string    `gorm:"column:lease_owner"`
	}
	result := tx.Raw(`
		SELECT id, reserved_amount_sat, lease_fencing_token,
		       COALESCE(lease_owner, '') AS lease_owner
		  FROM bitcoin_utxo_reservations
		 WHERE blockchain_id = ? AND withdrawal_id = ? AND status = 'active'
		   FOR UPDATE
	`, blockchainID, withdrawalID).Scan(&row)
	if result.Error != nil {
		return nil, fmt.Errorf("load the withdrawal's bitcoin reservation: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return nil, nil
	}
	coins, err := loadReservedCoins(tx, row.ID)
	if err != nil {
		return nil, err
	}
	return &Reservation{
		ID: row.ID, BlockchainID: blockchainID, WithdrawalID: &withdrawalID, Purpose: PurposeWithdrawal, Status: "active",
		Coins: coins, ReservedSat: row.ReservedSat,
		FencingToken: row.FencingToken, LeaseOwner: row.LeaseOwner,
	}, nil
}

// The coins still reserved go back to the treasury, before the reservation: a released one may hold none. One whose
// coins were all spent is consumed already, and stays so. It answers how many coins went back.
func ReleaseTx(tx *gorm.DB, reservationID uuid.UUID, owner, code string) (int64, error) {
	coins := tx.Exec(`
		UPDATE bitcoin_utxos SET status = 'available', reserved_by_reservation_id = NULL, updated_at = clock_timestamp()
		 WHERE reserved_by_reservation_id = ? AND status = 'reserved'`, reservationID)
	if coins.Error != nil {
		return 0, fmt.Errorf("return the unspent coins: %w", coins.Error)
	}
	if err := tx.Exec(`
		UPDATE bitcoin_utxo_reservations
		   SET status = 'released', lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       release_reason_code = ?, released_by = ?, terminal_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'active'`, code, owner, reservationID).Error; err != nil {
		return 0, fmt.Errorf("release the coin reservation: %w", err)
	}
	return coins.RowsAffected, nil
}

func loadReservedCoins(tx *gorm.DB, reservationID uuid.UUID) ([]Candidate, error) {
	var rows []struct {
		ID           uuid.UUID `gorm:"column:id"`
		TxID         string    `gorm:"column:txid"`
		Vout         uint32    `gorm:"column:vout"`
		Address      string    `gorm:"column:address"`
		ScriptPubKey []byte    `gorm:"column:script_pubkey"`
		AmountSat    int64     `gorm:"column:amount_sat"`
	}
	if err := tx.Raw(`
		SELECT id, txid, vout, address, script_pubkey, amount_sat
		  FROM bitcoin_utxos
		 WHERE reserved_by_reservation_id = ?
		 ORDER BY amount_sat DESC, id
	`, reservationID).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("load reserved bitcoin coins: %w", err)
	}
	coins := make([]Candidate, 0, len(rows))
	for _, row := range rows {
		coins = append(coins, Candidate{
			ID: row.ID, TxID: row.TxID, Vout: row.Vout, Address: row.Address,
			ScriptPubKey: row.ScriptPubKey, AmountSat: row.AmountSat,
		})
	}
	return coins, nil
}

type ConsolidationRequest struct {
	BlockchainID uuid.UUID

	TreasuryScript  []byte
	TreasuryAddress string

	FeeRateSatPerVByte int64
	MinimumSweepSat    int64

	Owner         string
	LeaseDuration time.Duration
}

// Excludes treasury coins: sweeping them pays a fee to move nothing and locks coins a withdrawal needs.
func ReserveConsolidationTx(
	tx *gorm.DB, request ConsolidationRequest,
) (*Reservation, error) {
	if tx == nil {
		return nil, errors.New("bitcoin consolidation requires a transaction")
	}
	if request.BlockchainID == uuid.Nil {
		return nil, errors.New("bitcoin consolidation requires a blockchain")
	}
	if len(request.TreasuryScript) == 0 || strings.TrimSpace(request.TreasuryAddress) == "" {
		return nil, errors.New("bitcoin consolidation requires a treasury script and address")
	}
	if strings.TrimSpace(request.Owner) == "" || len(request.Owner) > 255 {
		return nil, errors.New("bitcoin consolidation requires a lease owner of 1 to 255 characters")
	}
	if request.LeaseDuration <= 0 {
		return nil, errors.New("bitcoin consolidation requires a positive lease duration")
	}

	// At most one transaction's inputs, largest first: the rest wait for the next run.
	candidates, err := lockAvailableCoins(
		tx, request.BlockchainID, nil, []string{request.TreasuryAddress}, true, maxSelectedInputs)
	if err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, ErrNothingToConsolidate
	}
	worth := worthSpending(candidates, request.FeeRateSatPerVByte)
	if len(worth) == 0 {
		return nil, fmt.Errorf("%w: every available coin costs more to spend than it holds",
			ErrNotWorthSweeping)
	}
	selection, err := Consolidate(
		worth, request.TreasuryScript, request.FeeRateSatPerVByte, request.MinimumSweepSat)
	if err != nil {
		return nil, err
	}

	reservationID := uuid.New()
	reserve := ReserveRequest{
		BlockchainID: request.BlockchainID, Purpose: PurposeConsolidation, Owner: request.Owner,
		LeaseDuration: request.LeaseDuration,
	}
	leaseExpiresAt, fencingToken, err := insertReservation(
		tx, reservationID, reserve, selection)
	if err != nil {
		return nil, err
	}
	if err := attachCoins(tx, reservationID, request.BlockchainID, selection.Coins); err != nil {
		return nil, err
	}
	return &Reservation{
		ID: reservationID, BlockchainID: request.BlockchainID,
		Purpose: PurposeConsolidation, Status: "active",
		Coins: selection.Coins, ReservedSat: selection.InputSat,
		FeeSat: selection.FeeSat, ChangeSat: 0,
		TargetSat: selection.InputSat - selection.FeeSat, FencingToken: fencingToken,
		LeaseOwner: request.Owner, LeaseExpiresAt: leaseExpiresAt,
	}, nil
}

var ErrNothingToConsolidate = errors.New("bitcoin consolidation: no deposit coins are available")
