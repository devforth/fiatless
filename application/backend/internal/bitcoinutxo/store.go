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
)

// Purpose is why a reservation exists. It is pinned to the withdrawal link by a
// CHECK in migration 41: a withdrawal reservation must name its withdrawal, a
// consolidation must not.
type Purpose string

const (
	PurposeWithdrawal    Purpose = "withdrawal"
	PurposeConsolidation Purpose = "consolidation"
)

// candidateWindow bounds how many coins one reservation attempt locks.
//
// It is a window, not a limit on the wallet: coins are ordered largest first, so
// the window always contains the coins a payment would actually choose. Locking
// the whole set instead would make every concurrent reservation contend on every
// coin, which is the opposite of what SKIP LOCKED is for.
const candidateWindow = 500

var (
	ErrReservationNotFound = errors.New("bitcoin reservation: not found")
	// ErrReservationNotActive means the reservation reached a terminal state
	// already. It is distinct from not-found because a consumed reservation is
	// evidence that the money moved, and a caller that treats the two alike would
	// retry a payment that already happened.
	ErrReservationNotActive = errors.New("bitcoin reservation: is no longer active")
	// ErrLeaseNotHeld means the caller is not the current holder and the lease has
	// not expired. A stale worker that kept running must not act on a reservation
	// a newer worker has taken over.
	ErrLeaseNotHeld = errors.New("bitcoin reservation: lease is held by another owner")
	// ErrWithdrawalAlreadyReserved means this withdrawal already holds coins.
	// Reserving a second set would commit a second lot of money to a payment that
	// is already funded.
	ErrWithdrawalAlreadyReserved = errors.New("bitcoin reservation: withdrawal already has an active reservation")
	// ErrReservationSigned means a transaction over these coins was already
	// signed, so they cannot be handed back. Migration 42 enforces it; this is
	// only the legible name for the refusal.
	//
	// The recovery is not to retry the release. It is to make the signed
	// transaction unable to land — broadcast a conflicting spend of the same
	// outpoints, wait for canonical ingestion to observe it, then Consume.
	ErrReservationSigned = errors.New("bitcoin reservation: coins were already signed and cannot be released")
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

// ReserveRequest funds one payment out of a network's available coins.
type ReserveRequest struct {
	BlockchainID uuid.UUID
	ProjectID    uuid.UUID
	Purpose      Purpose
	// WithdrawalID is required for PurposeWithdrawal and must be nil otherwise.
	WithdrawalID *uuid.UUID

	TargetSat          int64
	RecipientScript    []byte
	ChangeScript       []byte
	FeeRateSatPerVByte int64

	// SourceAddresses restricts selection to coins paying these addresses.
	//
	// A withdrawal spends the TREASURY, the same as on every other chain here —
	// deposit-wallet coins reach it through the consolidation sweep, which is
	// what debits the deposit and credits the treasury in the ledger. Spending a
	// deposit coin directly would move money the ledger still attributes to the
	// depositor.
	//
	// Empty means every coin on the network, which is what a consolidation sweep
	// wants: it is the thing that gathers them.
	SourceAddresses []string

	Owner         string
	LeaseDuration time.Duration
}

// Reservation is a durable hold on a specific set of outpoints.
type Reservation struct {
	ID             uuid.UUID
	BlockchainID   uuid.UUID
	ProjectID      uuid.UUID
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

// Reserve selects coins and holds them, in one transaction.
//
// # Why the whole thing is one transaction
//
// The reservation row must exist before a coin may point at it (foreign key), and
// its totals are only correct once every coin does. Migration 41 resolves that
// with a DEFERRABLE INITIALLY DEFERRED constraint trigger that checks the totals
// against the coins at COMMIT, which frees the ordering here — but only inside
// one transaction. Split across two and the intermediate state is visible, and a
// reservation claiming value it does not hold becomes reachable by a solvency
// check.
//
// # Why SELECT ... FOR UPDATE SKIP LOCKED
//
// Two workers funding two withdrawals must not both select the same coin. Holding
// a row lock on the candidates from selection through commit makes that
// impossible without a retry loop or an application-level lock.
//
// Be clear about what this does NOT buy: because the window is locked as a whole,
// a second concurrent reservation skips every coin the first is holding and can
// see an empty set. So ErrInsufficientFunds is a possible outcome even when the
// wallet holds plenty — it means "not right now", and the caller's correct
// response is to retry shortly, not to widen the window. In practice the
// transaction is one SELECT and two UPDATEs, so the exclusion window is
// milliseconds and Bitcoin withdrawal rates are nowhere near it.
//
// ponytail: reservations serialise against each other. If that ever becomes the
// bottleneck, drop the read lock and make the conditional UPDATE in attachCoins
// the winner-picker, retrying on a short row count — real concurrency, at the
// cost of a retry loop.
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

// ReserveTx is Reserve inside a transaction the caller already owns.
//
// The outbound lane needs this: a reservation and the signed intent that spends
// it must land together or not at all. If reserving committed separately and the
// signing then failed, the coins would be held by a reservation no transaction
// refers to — recoverable, since an unsigned reservation may still be released,
// but only by a recovery path that has to exist and be correct. One transaction
// removes the state instead of handling it.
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
			tx, request.BlockchainID, request.SourceAddresses, nil, nil)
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
			ProjectID: request.ProjectID, WithdrawalID: request.WithdrawalID,
			Purpose: request.Purpose, Status: "active",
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

// lockAvailableCoins locks the coins a reservation may draw on.
//
// depositWalletsOf, when set, restricts the result to coins sitting at an ACTIVE
// deposit wallet of that project. A consolidation must pass it, because it pays
// ONE treasury output credited to ONE project: a coin belonging to anyone else
// is money this run may not move. Without the restriction the only predicates
// were "on this network, available, and not the treasury's", which admitted
//
//   - another project's deposits, confirmed in the minutes between the run
//     opening and selecting — the window the lane's own waiting creates — and
//     absorbed silently, because the in-flight index is keyed on blockchain_id
//     alone so the other project cannot open a run of its own; and
//   - addresses that are not deposit wallets at all. The ingester also records
//     coins at wallet_meta.main_wallet and chain_signer_bindings.main_address,
//     and those produce no debit when the consolidation materialises — so the
//     run's project would be credited for money nothing was debited for.
//
// The withdrawal path passes nil deliberately: it spends the treasury, which is
// not a deposit wallet.
func lockAvailableCoins(
	tx *gorm.DB, blockchainID uuid.UUID, sourceAddresses, excludeAddresses []string,
	depositWalletsOf *uuid.UUID,
) ([]Candidate, error) {
	var rows []struct {
		ID           uuid.UUID `gorm:"column:id"`
		TxID         string    `gorm:"column:txid"`
		Vout         uint32    `gorm:"column:vout"`
		Address      string    `gorm:"column:address"`
		ScriptPubKey []byte    `gorm:"column:script_pubkey"`
		AmountSat    int64     `gorm:"column:amount_sat"`
	}
	// The address predicate compares EXACTLY. base58check and bech32 are
	// case-significant, so folding here would produce a string no stored address
	// equals and the query would match nothing — a reservation that silently
	// finds no funds on a fully funded treasury.
	// A coin whose creating transaction was REVERTED does not exist on chain.
	//
	// Nothing retires such a coin: bitcoin_utxos has no reorg-aware writer, and
	// the projector that reverses the ledger postings never touches this table.
	// The scanner's depth clamp — MaxReorgDepth below RequiredConfirmations —
	// stops a SINGLE rewind reaching a block whose coins exist, but a successful
	// rewind lowers the checkpoint to the ancestor and clears the halt, while
	// `confirmed` is sticky because the confirmation worker only rewrites
	// detected/confirming rows. A second rewind measured from the new, lower head
	// can therefore revert a transaction that had its full confirmations and a
	// live coin, at a depth the clamp is satisfied by.
	//
	// Selecting one is not a stale read, it is an unspendable transaction: the
	// node rejects it as bad-txns-inputs-missingorspent, the run keeps its coins
	// and retries the same impossible spend, and on Bitcoin a wedged
	// consolidation lane means no withdrawals at all. chain_transaction_id is
	// NOT NULL, so this join drops nothing that a coin legitimately has.
	query := `
		SELECT coin.id, coin.txid, coin.vout, coin.address,
		       coin.script_pubkey, coin.amount_sat
		  FROM bitcoin_utxos AS coin
		  JOIN chain_transactions AS creator
		    ON creator.id = coin.chain_transaction_id
		   AND creator.blockchain_id = coin.blockchain_id
		   AND creator.state <> 'reverted'
		 WHERE coin.blockchain_id = ? AND coin.status = 'available'`
	arguments := []any{blockchainID}
	if depositWalletsOf != nil {
		// EXISTS rather than an address list: a deployment has as many deposit
		// wallets as it has ever handed out, and an IN list of those would be
		// unbounded. The join is the same one that derives a run's project.
		query += `
		   AND EXISTS (
		       SELECT 1
		         FROM wallets AS wallet
		         JOIN deposit_wallets AS deposit
		           ON deposit.wallet_id = wallet.id
		          AND deposit.blockchain_id = coin.blockchain_id
		          AND deposit.status = 'active'
		        WHERE wallet.address = coin.address
		          AND deposit.project_id = ?
		   )`
		arguments = append(arguments, *depositWalletsOf)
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
		 LIMIT ?
		   FOR UPDATE OF coin SKIP LOCKED`
	arguments = append(arguments, candidateWindow)
	if err := tx.Raw(query, arguments...).Scan(&rows).Error; err != nil {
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

// insertReservation writes the hold with its FINAL totals.
//
// They cannot be written as zero and corrected later: the CHECK on this table
// refuses an active reservation with no inputs, and the lifecycle trigger freezes
// the totals while it stays active. The deferred totals trigger then proves at
// commit that these numbers equal the coins actually attached.
func insertReservation(
	tx *gorm.DB, reservationID uuid.UUID, request ReserveRequest, selection Selection,
) (time.Time, int64, error) {
	var result struct {
		LeaseExpiresAt time.Time `gorm:"column:lease_expires_at"`
		FencingToken   int64     `gorm:"column:lease_fencing_token"`
	}
	// clock_timestamp() rather than a Go timestamp: the lease window is compared
	// against the database's clock by every reader of this row, and an app clock
	// running a second fast would hand out leases that are already expired.
	err := tx.Raw(`
		INSERT INTO bitcoin_utxo_reservations (
			id, blockchain_id, project_id, withdrawal_id, purpose, status,
			lease_owner, lease_acquired_at, lease_expires_at, lease_fencing_token,
			reserved_amount_sat, input_count, created_by, created_at, updated_at)
		VALUES (
			?, ?, ?, ?, ?, 'active',
			?, clock_timestamp(), clock_timestamp() + make_interval(secs => ?), 1,
			?, ?, ?, clock_timestamp(), clock_timestamp())
		RETURNING lease_expires_at, lease_fencing_token
	`,
		reservationID, request.BlockchainID, request.ProjectID, request.WithdrawalID,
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

// attachCoins moves the selected coins under the reservation.
//
// The status predicate is retained even though the rows are already locked. The
// row count is the assertion that matters: if it is short, some coin was not in
// the state we selected it in, and continuing would produce a reservation whose
// totals name coins it does not hold. The deferred trigger would catch that at
// commit anyway — this fails earlier and says which count disagreed.
func attachCoins(
	tx *gorm.DB, reservationID, blockchainID uuid.UUID, coins []Candidate,
) error {
	ids := make([]uuid.UUID, 0, len(coins))
	for _, coin := range coins {
		ids = append(ids, coin.ID)
	}
	result := tx.Exec(`
		UPDATE bitcoin_utxos
		   SET status = 'reserved',
		       reserved_by_reservation_id = ?,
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

// ConsumeRequest records that a reservation's coins were actually spent.
type ConsumeRequest struct {
	ReservationID uuid.UUID
	Owner         string
	FencingToken  int64
	// SpendingTxID is 0x-prefixed lowercase, like every hash in this deployment.
	SpendingTxID string
	// ObservedAt is when canonical ingestion saw the spend — the block's time,
	// not now. Recording the moment we happened to process it would make the
	// ledger's account of when money moved depend on our own scheduling.
	ObservedAt time.Time
}

// Consume marks a reservation's coins spent and the reservation itself consumed.
//
// It must be called when the spending transaction is OBSERVED on chain, never
// when it is broadcast. A broadcast that never confirms leaves the coins genuinely
// unspent, and marking them spent would remove real money from the selectable set
// with no way back — `spent` is terminal by trigger.
func (s *Store) Consume(ctx context.Context, request ConsumeRequest) error {
	if request.ReservationID == uuid.Nil {
		return errors.New("bitcoin reservation consume requires a reservation id")
	}
	if !validHash(request.SpendingTxID) {
		return fmt.Errorf(
			"bitcoin reservation consume requires a 0x-prefixed lowercase txid, got %q",
			request.SpendingTxID)
	}
	if request.ObservedAt.IsZero() {
		return errors.New("bitcoin reservation consume requires the observation time")
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		held, err := lockActiveReservation(tx, request.ReservationID)
		if err != nil {
			return err
		}
		if held.LeaseOwner != request.Owner || held.FencingToken != request.FencingToken {
			return fmt.Errorf("%w (held by %q at token %d)",
				ErrLeaseNotHeld, held.LeaseOwner, held.FencingToken)
		}
		// Same carry-over as the ingester's spendCoin: the pointer migration 41
		// forces this statement to clear is the only record of which reservation
		// the coin was committed to, and settlement needs it after the spend.
		result := tx.Exec(`
			UPDATE bitcoin_utxos
			   SET status = 'spent',
			       spent_by_reservation_id = reserved_by_reservation_id,
			       reserved_by_reservation_id = NULL,
			       spent_by_txid = ?,
			       spent_at = ?,
			       updated_at = clock_timestamp()
			 WHERE reserved_by_reservation_id = ? AND status = 'reserved'
		`, request.SpendingTxID, request.ObservedAt.UTC(), request.ReservationID)
		if result.Error != nil {
			return fmt.Errorf("spend bitcoin reservation coins: %w", result.Error)
		}
		if result.RowsAffected != int64(held.InputCount) {
			return fmt.Errorf(
				"bitcoin reservation holds %d coins but spent %d",
				held.InputCount, result.RowsAffected)
		}
		return terminate(tx, request.ReservationID, "consumed", nil, nil)
	})
}

// ReleaseRequest returns a reservation's coins to the available set.
type ReleaseRequest struct {
	ReservationID uuid.UUID
	Owner         string
	FencingToken  int64
	ReasonCode    string
	ReleasedBy    string
	// Reclaim allows releasing a reservation whose lease has EXPIRED without
	// holding it. Without this a crashed worker's reservation would hold coins
	// forever; with it, see the warning on Release.
	Reclaim bool
}

// Release frees a reservation's coins.
//
// # The caller owns the safety property, not this package
//
// Releasing a reservation whose transaction was already BROADCAST is the one way
// this lane can lose money: the coins return to the selectable set, a second
// withdrawal spends them, and if the first transaction then confirms the second
// is invalid forever while its payment is recorded as funded. Nothing in these
// tables records a broadcast, so nothing here can check it.
//
// A caller may therefore only release when it can prove no send exists — the same
// no-send proof the Tron lane requires before retiring an expired attempt. Reclaim
// exists for a crashed worker whose lease expired, and it carries exactly the same
// obligation: an expired lease is evidence that a worker stopped, never evidence
// that it stopped before broadcasting.
func (s *Store) Release(ctx context.Context, request ReleaseRequest) error {
	if request.ReservationID == uuid.Nil {
		return errors.New("bitcoin reservation release requires a reservation id")
	}
	if strings.TrimSpace(request.ReasonCode) == "" ||
		strings.TrimSpace(request.ReleasedBy) == "" {
		// Both are NOT NULL for a released reservation by CHECK, and an
		// unattributable release of customer funds is not something to record
		// with a placeholder.
		return errors.New("bitcoin reservation release requires a reason code and an actor")
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		held, err := lockActiveReservation(tx, request.ReservationID)
		if err != nil {
			return err
		}
		holdsLease := held.LeaseOwner == request.Owner &&
			held.FencingToken == request.FencingToken
		if !holdsLease && !(request.Reclaim && held.LeaseExpired) {
			return fmt.Errorf("%w (held by %q at token %d)",
				ErrLeaseNotHeld, held.LeaseOwner, held.FencingToken)
		}
		result := tx.Exec(`
			UPDATE bitcoin_utxos
			   SET status = 'available',
			       reserved_by_reservation_id = NULL,
			       updated_at = clock_timestamp()
			 WHERE reserved_by_reservation_id = ? AND status = 'reserved'
		`, request.ReservationID)
		if result.Error != nil {
			return fmt.Errorf("release bitcoin reservation coins: %w", result.Error)
		}
		if result.RowsAffected != int64(held.InputCount) {
			return fmt.Errorf(
				"bitcoin reservation holds %d coins but released %d",
				held.InputCount, result.RowsAffected)
		}
		if err := terminate(
			tx, request.ReservationID, "released", &request.ReasonCode, &request.ReleasedBy,
		); err != nil {
			if isPolicyRefusal(err, "cannot be released") {
				return fmt.Errorf("%w: %w", ErrReservationSigned, err)
			}
			return err
		}
		return nil
	})
}

type heldReservation struct {
	LeaseOwner   string `gorm:"column:lease_owner"`
	FencingToken int64  `gorm:"column:lease_fencing_token"`
	InputCount   int    `gorm:"column:input_count"`
	Status       string `gorm:"column:status"`
	LeaseExpired bool   `gorm:"column:lease_expired"`
}

// lockActiveReservation takes the row lock every mutation needs and reports
// expiry as the DATABASE sees it.
//
// lease_expired is computed in SQL against clock_timestamp() rather than compared
// to a Go time: a reclaim decision made against an app clock that drifted would
// take coins away from a worker whose lease is in fact still live.
func lockActiveReservation(tx *gorm.DB, reservationID uuid.UUID) (heldReservation, error) {
	var held heldReservation
	result := tx.Raw(`
		SELECT COALESCE(lease_owner, '') AS lease_owner,
		       lease_fencing_token,
		       input_count,
		       status,
		       (lease_expires_at IS NOT NULL AND lease_expires_at <= clock_timestamp())
		           AS lease_expired
		  FROM bitcoin_utxo_reservations
		 WHERE id = ?
		   FOR UPDATE
	`, reservationID).Scan(&held)
	if result.Error != nil {
		return heldReservation{}, fmt.Errorf("lock bitcoin reservation: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return heldReservation{}, ErrReservationNotFound
	}
	if held.Status != "active" {
		return heldReservation{}, fmt.Errorf("%w (status %s)", ErrReservationNotActive, held.Status)
	}
	return held, nil
}

// terminate moves a reservation to its final state and drops the lease.
//
// The lease columns must all become NULL together: the CHECK in migration 41
// pins them to the status in both directions, so a terminal reservation still
// naming an owner is refused outright rather than lingering as a hold nothing
// will clear.
func terminate(
	tx *gorm.DB, reservationID uuid.UUID, status string, reasonCode, releasedBy *string,
) error {
	result := tx.Exec(`
		UPDATE bitcoin_utxo_reservations
		   SET status = ?,
		       lease_owner = NULL,
		       lease_acquired_at = NULL,
		       lease_expires_at = NULL,
		       release_reason_code = ?,
		       released_by = ?,
		       terminal_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'active'
	`, status, reasonCode, releasedBy, reservationID)
	if result.Error != nil {
		return fmt.Errorf("terminate bitcoin reservation: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrReservationNotActive
	}
	return nil
}

// Load reads a reservation and the coins it currently holds.
//
// A terminal reservation returns no coins, because it holds none — the release
// trigger refuses to let it. Its recorded totals are what it held, which is why
// they are not cleared on termination.
func (s *Store) Load(ctx context.Context, reservationID uuid.UUID) (*Reservation, error) {
	if s == nil || s.db == nil || ctx == nil {
		return nil, errors.New("bitcoin reservation load requires a store and a context")
	}
	return LoadTx(s.db.WithContext(ctx), reservationID)
}

// LoadTx is Load inside a caller's transaction, so a read and the write that
// depends on it commit together. The body is shared rather than restated: two
// readers of one row that could disagree about its coins is the whole hazard.
func LoadTx(tx *gorm.DB, reservationID uuid.UUID) (*Reservation, error) {
	if tx == nil {
		return nil, errors.New("bitcoin reservation load requires a transaction")
	}
	var row struct {
		ID             uuid.UUID  `gorm:"column:id"`
		BlockchainID   uuid.UUID  `gorm:"column:blockchain_id"`
		ProjectID      uuid.UUID  `gorm:"column:project_id"`
		WithdrawalID   *uuid.UUID `gorm:"column:withdrawal_id"`
		Purpose        string     `gorm:"column:purpose"`
		Status         string     `gorm:"column:status"`
		ReservedSat    int64      `gorm:"column:reserved_amount_sat"`
		FencingToken   int64      `gorm:"column:lease_fencing_token"`
		LeaseOwner     string     `gorm:"column:lease_owner"`
		LeaseExpiresAt *time.Time `gorm:"column:lease_expires_at"`
	}
	result := tx.Raw(`
		SELECT id, blockchain_id, project_id, withdrawal_id, purpose, status,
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

	var coinRows []struct {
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
	`, reservationID).Scan(&coinRows).Error; err != nil {
		return nil, fmt.Errorf("load bitcoin reservation coins: %w", err)
	}
	coins := make([]Candidate, 0, len(coinRows))
	for _, coin := range coinRows {
		coins = append(coins, Candidate{
			ID: coin.ID, TxID: coin.TxID, Vout: coin.Vout, Address: coin.Address,
			ScriptPubKey: coin.ScriptPubKey, AmountSat: coin.AmountSat,
		})
	}
	reservation := &Reservation{
		ID: row.ID, BlockchainID: row.BlockchainID, ProjectID: row.ProjectID,
		WithdrawalID: row.WithdrawalID, Purpose: Purpose(row.Purpose),
		Status: row.Status, Coins: coins, ReservedSat: row.ReservedSat,
		FencingToken: row.FencingToken, LeaseOwner: row.LeaseOwner,
	}
	if row.LeaseExpiresAt != nil {
		reservation.LeaseExpiresAt = *row.LeaseExpiresAt
	}
	return reservation, nil
}

func validateReserveRequest(request ReserveRequest) error {
	if request.BlockchainID == uuid.Nil || request.ProjectID == uuid.Nil {
		return errors.New("bitcoin reservation requires a blockchain and a project")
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

// validHash accepts the one spelling this deployment stores. Every chain here,
// Bitcoin included, records hashes 0x-prefixed and lowercase; the CHECK on
// bitcoin_utxos.spent_by_txid enforces it, and admitting a second spelling would
// let one transaction exist under two identities.
func validHash(hash string) bool {
	if len(hash) != 66 || !strings.HasPrefix(hash, "0x") {
		return false
	}
	for _, character := range hash[2:] {
		switch {
		case character >= '0' && character <= '9',
			character >= 'a' && character <= 'f':
		default:
			return false
		}
	}
	return true
}

// isPolicyRefusal recognises a deliberate refusal raised by a trigger.
//
// 55000 is this deployment's ERRCODE for "the database is declining on policy
// grounds", as distinct from a constraint the caller violated by accident. The
// message fragment is matched because a single trigger can refuse for more than
// one reason and only one of them has a distinct Go error worth surfacing.
func isPolicyRefusal(err error, fragment string) bool {
	var databaseError *pgconn.PgError
	if !errors.As(err, &databaseError) {
		return false
	}
	return databaseError.Code == "55000" && strings.Contains(databaseError.Message, fragment)
}

func isUniqueViolation(err error, constraint string) bool {
	var databaseError *pgconn.PgError
	if !errors.As(err, &databaseError) {
		return false
	}
	return databaseError.Code == "23505" && databaseError.ConstraintName == constraint
}

// ActiveForWithdrawalTx returns the reservation a withdrawal already holds, or
// nil when it holds none.
//
// # Why re-signing reuses the same coins rather than reserving again
//
// A rejected broadcast does NOT release the coins. It cannot: the transaction was
// signed, its bytes exist, and on Bitcoin they stay valid for as long as the
// inputs are unspent — so a node's refusal to relay is not proof the transaction
// can never land somewhere else. Migration 42 makes that concrete by refusing to
// release a signed reservation at all.
//
// The recovery is therefore to sign the SAME outpoints again — a higher fee rate,
// a corrected output — which is safe precisely because the chain guarantees only
// one transaction spending them can confirm. Reserving a second, disjoint set
// would produce two transactions that could BOTH confirm, and that is the one
// thing this lane exists to prevent.
func ActiveForWithdrawalTx(
	tx *gorm.DB, blockchainID, withdrawalID uuid.UUID,
) (*Reservation, error) {
	if tx == nil || blockchainID == uuid.Nil || withdrawalID == uuid.Nil {
		return nil, errors.New("bitcoin reservation lookup requires a network and a withdrawal")
	}
	var row struct {
		ID           uuid.UUID `gorm:"column:id"`
		ProjectID    uuid.UUID `gorm:"column:project_id"`
		ReservedSat  int64     `gorm:"column:reserved_amount_sat"`
		FencingToken int64     `gorm:"column:lease_fencing_token"`
		LeaseOwner   string    `gorm:"column:lease_owner"`
	}
	result := tx.Raw(`
		SELECT id, project_id, reserved_amount_sat, lease_fencing_token,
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
		ID: row.ID, BlockchainID: blockchainID, ProjectID: row.ProjectID,
		WithdrawalID: &withdrawalID, Purpose: PurposeWithdrawal, Status: "active",
		Coins: coins, ReservedSat: row.ReservedSat,
		FencingToken: row.FencingToken, LeaseOwner: row.LeaseOwner,
	}, nil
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

// ConsolidationRequest gathers deposit-address coins into the treasury.
type ConsolidationRequest struct {
	BlockchainID uuid.UUID
	ProjectID    uuid.UUID

	// TreasuryScript is where everything goes, and TreasuryAddress is the same
	// destination as the string the coin rows carry. Both are needed: the script
	// pays, the address excludes.
	TreasuryScript  []byte
	TreasuryAddress string

	FeeRateSatPerVByte int64
	// MinimumSweepSat is the floor the output must clear to be worth doing.
	MinimumSweepSat int64

	Owner         string
	LeaseDuration time.Duration
}

// ReserveConsolidation commits every available deposit coin on a network to a
// single sweep into the treasury.
//
// # Why the treasury's own coins are excluded
//
// A sweep that included them would spend the treasury's UTXOs and pay them back
// to the treasury, burning a fee to achieve nothing — and worse, it would put
// the coins a withdrawal is about to spend under a consolidation reservation,
// so the withdrawal would find the treasury empty. The exclusion is not an
// optimisation.
func ReserveConsolidationTx(
	tx *gorm.DB, request ConsolidationRequest,
) (*Reservation, error) {
	if tx == nil {
		return nil, errors.New("bitcoin consolidation requires a transaction")
	}
	if request.BlockchainID == uuid.Nil || request.ProjectID == uuid.Nil {
		return nil, errors.New("bitcoin consolidation requires a blockchain and a project")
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

	candidates, err := lockAvailableCoins(
		tx, request.BlockchainID, nil, []string{request.TreasuryAddress},
		&request.ProjectID)
	if err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		// No deposit coins is the ordinary quiet state, not a fault. It is
		// distinguished from "the coins are not worth sweeping" so a caller can
		// tell an idle lane from a lane that keeps deciding against acting.
		return nil, ErrNothingToConsolidate
	}
	selection, err := Consolidate(
		candidates, request.TreasuryScript,
		request.FeeRateSatPerVByte, request.MinimumSweepSat)
	if err != nil {
		return nil, err
	}

	reservationID := uuid.New()
	reserve := ReserveRequest{
		BlockchainID: request.BlockchainID, ProjectID: request.ProjectID,
		Purpose: PurposeConsolidation, Owner: request.Owner,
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
		ProjectID: request.ProjectID, Purpose: PurposeConsolidation, Status: "active",
		Coins: selection.Coins, ReservedSat: selection.InputSat,
		FeeSat: selection.FeeSat, ChangeSat: 0,
		// The treasury output IS the target here: everything the inputs carry
		// less the fee.
		TargetSat: selection.InputSat - selection.FeeSat, FencingToken: fencingToken,
		LeaseOwner: request.Owner, LeaseExpiresAt: leaseExpiresAt,
	}, nil
}

// ErrNothingToConsolidate means there are no deposit-address coins to sweep.
var ErrNothingToConsolidate = errors.New("bitcoin consolidation: no deposit coins are available")
