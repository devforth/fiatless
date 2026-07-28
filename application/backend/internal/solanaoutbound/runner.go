package solanaoutbound

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Node is the network boundary one withdrawal cycle needs.
type Node interface {
	Window(ctx context.Context) (BlockhashWindow, error)
	BlockHeight(ctx context.Context) (uint64, error)
	BlockHeightAt(ctx context.Context, slot uint64) (uint64, error)
	Send(ctx context.Context, encoded string) (SendOutcome, string, error)
	// DestinationAccountRent is what funding the destination's associated token
	// account costs, and zero when it already exists. Only an SPL withdrawal
	// asks.
	DestinationAccountRent(ctx context.Context, owner, mint string) (int64, error)
}

// WorkerConfig bounds one worker.
type WorkerConfig struct {
	Owner         string
	NetworkIDs    []uuid.UUID
	LeaseDuration time.Duration
	FeeLamports   int64
	RetryDelay    time.Duration
	ProviderID    string
}

type Worker struct {
	store  *Store
	node   Node
	signer Signer
	config WorkerConfig
}

var ErrInvalidWorker = errors.New("invalid Solana outbound worker")

func NewWorker(store *Store, node Node, signer Signer, config WorkerConfig) (*Worker, error) {
	if store == nil || node == nil || signer == nil {
		return nil, ErrInvalidWorker
	}
	config.Owner = strings.TrimSpace(config.Owner)
	config.ProviderID = strings.TrimSpace(config.ProviderID)
	if config.Owner == "" || len(config.Owner) > 255 || config.ProviderID == "" ||
		len(config.NetworkIDs) == 0 || config.LeaseDuration <= 0 ||
		config.RetryDelay < 0 || config.FeeLamports <= 0 {
		return nil, ErrInvalidWorker
	}
	return &Worker{store: store, node: node, signer: signer, config: config}, nil
}

// ProcessNext claims one withdrawal, signs it against a fresh blockhash, and
// sends it.
func (w *Worker) ProcessNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	execution, err := w.store.Claim(
		ctx, w.config.Owner, w.config.NetworkIDs, w.config.LeaseDuration)
	if errors.Is(err, ErrNoWork) {
		return nil
	}
	if err != nil {
		return err
	}

	// Asked BEFORE the blockhash, because it is the slow question and the
	// blockhash is the perishable one. Taking a window first and then spending
	// part of its 150 blocks on an account lookup shortens the only budget the
	// send actually has.
	var rent int64
	if execution.Mint != "" {
		rent, err = w.node.DestinationAccountRent(
			ctx, execution.DestinationAddress, execution.Mint)
		if err != nil {
			// Two different situations, and an operator has to be able to tell
			// them apart from the withdrawal row alone: the node could not be
			// asked, which will pass, and the account is not one this lane may
			// transfer into, which will not.
			code := "destination_token_account_unknown"
			if errors.Is(err, ErrDestinationAccountUnusable) {
				code = "destination_token_account_unusable"
			}
			return errors.Join(
				fmt.Errorf("read the Solana destination token account: %w", err),
				w.release(ctx, execution.Lease, code))
		}
	}

	window, err := w.node.Window(ctx)
	if err != nil {
		return errors.Join(
			fmt.Errorf("read a Solana blockhash window: %w", err),
			w.release(ctx, execution.Lease, "blockhash_unavailable"))
	}

	prepared, err := w.store.PrepareSignedTransaction(ctx, execution.Lease, w.signer,
		SigningRequest{
			Window: window, FeeLamports: w.config.FeeLamports,
			ProviderID:                     w.config.ProviderID,
			DestinationAccountRentLamports: rent,
		})
	if err != nil {
		return errors.Join(err, w.release(ctx, execution.Lease, "signing_failed"))
	}
	_, err = w.store.Broadcast(ctx, prepared, w.node.Send)
	return err
}

// RecoverExpired resolves one signed withdrawal that never reached `broadcast`.
//
// Adoption is tried first, and the order is the point: a transaction that landed
// is resolved by its own hash, which is definitive, while the expiry path below
// resolves the opposite case from an absence. Asking the definitive question
// first means a landed transaction never depends on a timeout.
func (w *Worker) RecoverExpired(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	err := w.store.AdoptLanded(ctx, w.config.NetworkIDs)
	if err == nil {
		return nil
	}
	if !errors.Is(err, ErrStillLive) {
		return err
	}
	// The height comes from the node, never from a stored value: the whole proof
	// rests on it, and a stale one would call a live transaction dead.
	height, err := w.node.BlockHeight(ctx)
	if err != nil {
		return fmt.Errorf("read the Solana block height: %w", err)
	}
	if height == 0 {
		return errors.New("Solana node reported block height zero")
	}
	ingested, err := w.ingestionHorizon(ctx)
	if errors.Is(err, ErrStillLive) {
		// No usable watermark, so nothing about inclusion is knowable yet.
		return nil
	}
	if err != nil {
		return err
	}
	err = w.store.RecoverExpired(
		ctx, w.config.Owner, w.config.NetworkIDs, height, ingested, w.config.RetryDelay)
	if errors.Is(err, ErrStillLive) {
		return nil
	}
	return err
}

// ingestionHorizon states the scanner's slot watermark in block heights, which
// is the counter an expiry is written in.
//
// The two reads are ordered: the slot is taken from the database first and the
// node is asked about THAT slot. Reading the node first would measure a height
// the scanner may not have reached.
func (w *Worker) ingestionHorizon(ctx context.Context) (IngestionHorizon, error) {
	slot, err := w.store.IngestedSlot(ctx, w.config.NetworkIDs)
	if err != nil {
		return IngestionHorizon{}, err
	}
	height, err := w.node.BlockHeightAt(ctx, slot)
	if err != nil {
		return IngestionHorizon{}, fmt.Errorf(
			"read the Solana block height at ingested slot %d: %w", slot, err)
	}
	return IngestionHorizon{Slot: slot, BlockHeight: height}, nil
}

// release returns a claim to the queue.
//
// # Why this cannot be left to RecoverExpired
//
// Recovery joins solana_transaction_intents: it resolves a withdrawal by proving
// every intent's blockhash has aged out. A claim that failed BEFORE an intent was
// written has no such row, so recovery cannot see it and Claim only matches
// `queued` — the withdrawal would sit in `signing` forever, holding its
// reservations, with nothing scheduled that could ever free it.
func (w *Worker) release(ctx context.Context, lease Lease, code string) error {
	if err := w.store.ReleaseClaim(ctx, lease, w.config.RetryDelay, code); err != nil {
		return fmt.Errorf("release the claim after %s: %w", code, err)
	}
	return nil
}

// ReleaseClaim returns a claimed withdrawal to the queue after a signing that
// never produced a transaction.
func (s *Store) ReleaseClaim(
	ctx context.Context, lease Lease, retryDelay time.Duration, code string,
) error {
	if s == nil || s.db == nil || ctx == nil || lease.WithdrawalID == uuid.Nil {
		return ErrInvalidStore
	}
	if strings.TrimSpace(code) == "" {
		return fmt.Errorf("%w: a safe error code is required", ErrInvalidStore)
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Refuse if an intent exists. Requeueing then would let a second signing
		// take a fresh blockhash while the first transaction is still includable —
		// exactly the double-pay this chain has no nonce to prevent. Recovery, not
		// this path, resolves that case.
		var intents int64
		if err := tx.Raw(`
			SELECT count(*) FROM solana_transaction_intents WHERE withdrawal_id = ?
		`, lease.WithdrawalID).Scan(&intents).Error; err != nil {
			return fmt.Errorf("count the Solana intents: %w", err)
		}
		if intents > 0 {
			return ErrStillLive
		}
		result := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'queued',
			       next_attempt_at = clock_timestamp() + make_interval(secs => ? / 1000000.0),
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			       last_error = ?, last_error_at = clock_timestamp(),
			       updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?
		`, retryDelay.Microseconds(), code, lease.WithdrawalID, lease.FencingToken)
		if result.Error != nil {
			return fmt.Errorf("release the Solana withdrawal claim: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrStateConflict
		}
		return nil
	})
}
