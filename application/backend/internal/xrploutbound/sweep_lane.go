package xrploutbound

import (
	"cmp"
	"context"
	"errors"
	"fmt"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/tasks"

	"github.com/google/uuid"
)

// The sweep instance's lease owner; it holds the deposit keys and no treasury key.
const SweepOwner = "fiatless-xrpl-sweep"

// How a sweep ends unsigned and uncharged; the planner plans its wallet again after its quiet period.
const (
	SweepStaleCode         = "sweep_stale"
	DepositKeyMismatchCode = outbound.DepositKeyMismatchCode
)

// The node shows no deposit account: an answer, so each claim spends its attempt and the sweep ends.
const depositNotFoundCode = "deposit_account_not_found"

// The ledger's XRP cannot hold the sweep's fee: the payouts' failure code, here a wait.
const insufficientBalanceCode = "insufficient_balance"

// Only a due sweep to the treasury is named waiting on it: a deferred or spent one keeps why its last attempt ended.
var dueSweep = ` AND candidate.payment_hold_id IS NULL AND ` + outbound.Due("candidate")

// The treasury's AccountRoot flags a sweep, which carries no destination tag and no preauthorization, cannot pass.
const (
	lsfRequireDestTag = 0x00020000
	lsfDepositAuth    = 0x01000000
)

// Why the treasury cannot receive a sweep: the planner's treasury_refuses verdict and the lane's wait, both uncharged.
const (
	TreasuryUnfunded  = "treasury_account_unfunded"
	TreasuryNeedsTag  = "treasury_requires_destination_tag"
	TreasuryNeedsAuth = "treasury_requires_deposit_authorization"
)

// Why the treasury, read with flags or readErr, cannot receive a sweep of amountDrops, "" if it can; a read that failed
// is no answer.
func TreasuryRefusal(flags uint32, readErr error, amountDrops, baseReserveDrops int64) (string, error) {
	switch {
	case errors.Is(readErr, ErrAccountNotFound):
		// Below the base reserve a payment cannot create the account: tecNO_DST_INSUF_XRP, its fee burned.
		if amountDrops < baseReserveDrops {
			return TreasuryUnfunded, nil
		}
		return "", nil
	case readErr != nil:
		return "", readErr
	case flags&lsfRequireDestTag != 0:
		return TreasuryNeedsTag, nil
	case flags&lsfDepositAuth != 0:
		return TreasuryNeedsAuth, nil
	}
	return "", nil
}

// TreasuryRefusal over a due sweep (alias candidate) in SQL, NULL where the treasury takes it, "" when it takes every
// sweep; an unfunded treasury's answer turns on the amount, so it is asked per row.
func treasuryRefusal(flags uint32, readErr error, baseReserveDrops int64) (string, error) {
	if errors.Is(readErr, ErrAccountNotFound) {
		return fmt.Sprintf(`CASE WHEN 1000000 * candidate.amount < %d THEN '%s' END`,
			baseReserveDrops, TreasuryUnfunded), nil
	}
	refusal, err := TreasuryRefusal(flags, readErr, 0, baseReserveDrops)
	if err != nil || refusal == "" {
		return "", err
	}
	return `'` + refusal + `'`, nil
}

// The payout lane's sweep instance: each sweep leaves its deposit address under that address's own key, at that
// account's own sequence and lock, and holds only its fee. It never records or lifts a treasury refusal.
type SweepWorker struct {
	store  *Store
	node   Node
	keys   *DepositKeys
	config WorkerConfig
}

// shortcut: one network per instance, as SweepWorkerConfig builds it; read each network's treasury to serve several.
func NewSweepWorker(store *Store, node Node, keys *DepositKeys, config WorkerConfig) (*SweepWorker, error) {
	if store == nil || node == nil || keys == nil {
		return nil, ErrInvalidWorker
	}
	config, err := config.checked()
	if err != nil {
		return nil, err
	}
	if len(config.NetworkIDs) != 1 {
		return nil, fmt.Errorf("%w: a sweep instance serves one network", ErrInvalidWorker)
	}
	sweeps := *store
	sweeps.sweeps = true
	return &SweepWorker{store: &sweeps, node: node, keys: keys, config: config}, nil
}

func (w *SweepWorker) ProcessNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	treasury, err := w.store.dueSweepTreasury(ctx, w.config.NetworkIDs[0])
	if err != nil || treasury == "" {
		return err
	}
	// Before the claim, so no wait spends an attempt: the ledger's XRP for the fee signing holds, the
	// node's fee floor, then what the treasury refuses.
	covers, err := w.store.nativeCovers(ctx, w.config.NetworkIDs[0], w.config.FeeDrops)
	if err != nil {
		return err
	}
	if !covers {
		return w.store.markWaiting(ctx, w.config.NetworkIDs, insufficientBalanceCode)
	}
	reserve, err := w.node.NetworkReserve(ctx)
	if err != nil {
		return fmt.Errorf("read the XRPL network reserve: %w", err)
	}
	if reserve.FeeFloorDrops > uint64(w.config.FeeDrops) { //nolint:gosec // G115: checked() refused a fee below 1
		return w.store.markWaiting(ctx, w.config.NetworkIDs, feeFloorHeldBackCode)
	}
	account, readErr := w.node.AccountState(ctx, treasury)
	refused, err := treasuryRefusal(account.Flags, readErr, reserve.BaseDrops)
	if err != nil {
		return fmt.Errorf("read the XRPL treasury: %w", err)
	}
	filter := unparked("candidate")
	if refused != "" {
		if err := w.store.markHeld(ctx, w.config.NetworkIDs, refused, dueSweep); err != nil {
			return err
		}
		filter += `
			          AND (candidate.payment_hold_id IS NOT NULL OR ` + refused + ` IS NULL)`
	}
	execution, err := w.store.claim(ctx, w.config.Owner, w.config.NetworkIDs, w.config.LeaseDuration, filter)
	if errors.Is(err, ErrNoWork) {
		return nil
	}
	if err != nil {
		return err
	}
	return w.sign(ctx, *execution, reserve)
}

// After the claim, the deposit's own account: its sequence, and what it holds above its reserve today.
func (w *SweepWorker) sign(ctx context.Context, execution Execution, reserve NetworkReserve) error {
	lease := execution.Lease
	source, err := w.node.AccountState(ctx, execution.SourceAddress)
	switch {
	case errors.Is(err, ErrAccountNotFound):
		return errors.Join(fmt.Errorf("read the XRPL sweep's deposit account: %w", err),
			w.release(ctx, lease, depositNotFoundCode))
	case err != nil:
		// Unanswered: back-pressure, refunded.
		return errors.Join(fmt.Errorf("read the XRPL sweep's deposit account: %w", err),
			w.deferClaim(ctx, lease, "rpc_estimate_failed"))
	}
	// Recorded forward only, as the treasury's is: a reading past the scanner's ledger would hold the row there.
	switch _, err := WindowStart(w.store.db.WithContext(ctx), lease.BlockchainID, source.ValidatedLedger); {
	case errors.Is(err, ErrLedgerAheadOfScanner):
		logScannerWait(w.config.NetworkIDs, err)
		return w.deferClaim(ctx, lease, outbound.CheckpointUnavailableCode)
	case err != nil:
		return errors.Join(err, w.release(ctx, lease, "signing_failed"))
	}
	// The fence under the sequence lock reads it.
	if err := w.store.RecordReserve(ctx, ReserveObservation{
		BlockchainID: lease.BlockchainID, Address: execution.SourceAddress,
		BalanceDrops: source.BalanceDrops, OwnerCount: source.OwnerCount,
		BaseDrops: reserve.BaseDrops, IncrementDrops: reserve.IncrementDrops, ObservedLedger: source.ValidatedLedger,
	}); err != nil {
		return errors.Join(err, w.release(ctx, lease, "signing_failed"))
	}
	// Before anything signs it again or fails it: an earlier send of it may have landed without the scanner seeing it.
	switch check, err := w.store.holdIfSequenceUsed(ctx, lease, source); {
	case err != nil:
		return errors.Join(err, w.release(ctx, lease, "signing_failed"))
	case check == sequencePending:
		return w.deferClaim(ctx, lease, outbound.CheckpointUnavailableCode)
	case check == sequenceHeld:
		logSequenceHold(lease.WithdrawalID)
		return nil
	}
	if execution.HeldPayment {
		if refused, err := w.shopsAddressRefuses(ctx, execution, reserve); refused || err != nil {
			return err
		}
	}
	signer, err := w.keys.Signer(ctx, outbound.DepositKey{
		WalletID: *execution.SourceWalletID, DerivationPath: execution.DerivationPath, Address: execution.SourceAddress,
	})
	switch {
	case errors.Is(err, outbound.ErrDepositKeyMismatch):
		return w.setAside(ctx, execution)
	case err != nil:
		// The derivation refuses only as a mismatch: this is a stop or its deadline.
		return errors.Join(err, w.deferClaim(ctx, lease, outbound.SigningInterruptedCode))
	}
	// No dry run: it would catch only what the treasury and reserve reads above catch; a race past them burns one fee.
	prepared, err := w.store.PrepareSignedTransaction(ctx, lease, signer, SigningRequest{
		Account: source, LedgerWindow: w.config.LedgerWindow, FeeDrops: w.config.FeeDrops,
		ProviderID: w.config.ProviderID,
	})
	if err != nil {
		return w.unsigned(ctx, lease, err)
	}
	_, err = w.store.Broadcast(ctx, prepared, w.config.RetryDelay, w.node.Submit)
	return err
}

// What the treasury is asked before every sweep, asked of the address the shop named: a refusal ends the send unsigned
// under the payouts' code for it.
func (w *SweepWorker) shopsAddressRefuses(ctx context.Context, execution Execution, reserve NetworkReserve) (
	bool, error,
) {
	account, readErr := w.node.AccountState(ctx, execution.DestinationAddress)
	if execution.DestinationTag != nil {
		account.Flags &^= lsfRequireDestTag
	}
	refused, err := TreasuryRefusal(account.Flags, readErr, execution.AmountDrops, reserve.BaseDrops)
	if err != nil {
		return true, errors.Join(fmt.Errorf("read the XRPL account a held payment goes to: %w", err),
			w.deferClaim(ctx, execution.Lease, "rpc_estimate_failed"))
	}
	if refused == "" {
		return false, nil
	}
	refusal := destinationRefusals[map[string]string{
		TreasuryUnfunded: "tecNO_DST_INSUF_XRP", TreasuryNeedsTag: "tecDST_TAG_NEEDED", TreasuryNeedsAuth: "tecNO_PERMISSION",
	}[refused]]
	return true, w.store.FailUnsignedClaim(ctx, execution.Lease, refusal.code,
		refusal.message+", so it was not signed and paid no fee")
}

// A signing that committed nothing goes back, waits or ends, by why.
func (w *SweepWorker) unsigned(ctx context.Context, lease Lease, err error) error {
	switch {
	case errors.Is(err, ErrSweepStale):
		applog.L().Info("an XRPL sweep no longer fits its deposit account: it fails unsigned and its wallet is "+
			"planned again", "withdrawal_id", lease.WithdrawalID, "reason", err)
		return w.store.FailUnsignedClaim(ctx, lease, SweepStaleCode,
			"the deposit account no longer holds the sweep and its fee above its reserve, or the fee passes the "+
				"sweep's ceiling, so it was not signed and paid no fee")
	case outbound.IsInsufficientBalance(err):
		return w.store.FailUnsignedClaim(ctx, lease, insufficientBalanceCode,
			"insufficient confirmed balance for the sweep's fee")
	case outbound.IsCheckpointUnavailable(err):
		return errors.Join(err, w.deferClaim(ctx, lease, outbound.CheckpointUnavailableCode))
	case errors.Is(err, ErrLedgerAheadOfScanner):
		logScannerWait(w.config.NetworkIDs, err)
		return w.deferClaim(ctx, lease, outbound.CheckpointUnavailableCode)
	case ctx.Err() != nil:
		return errors.Join(err, w.deferClaim(ctx, lease, outbound.SigningInterruptedCode))
	case outbound.IsSameSignedBytes(err):
		return w.deferClaim(ctx, lease, validatedLedgerUnchangedCode)
	}
	return errors.Join(err, w.release(ctx, lease, "signing_failed"))
}

// Signs nothing: the sweep ends unsigned and its wallet's asset is set aside at once; others go on.
func (w *SweepWorker) setAside(ctx context.Context, execution Execution) error {
	lease := execution.Lease
	applog.L().Error("a deposit wallet's key derives another address than the one recorded: its sweep is not signed "+
		"and its asset is set aside for an operator", "network_id", lease.BlockchainID,
		"deposit_wallet_id", *execution.SourceWalletID, "asset_id", lease.ChainAssetID)
	if err := w.store.FailUnsignedClaim(ctx, lease, DepositKeyMismatchCode,
		"the deposit wallet's key does not derive its recorded address, so the sweep was not signed"); err != nil {
		return err
	}
	ctx, cancel := outbound.RecordContext(ctx)
	defer cancel()
	return quarantine.SetAside(w.store.db.WithContext(ctx), quarantine.Item{
		Lane: quarantine.SweepItem, ID: *execution.SourceWalletID, BlockchainID: lease.BlockchainID,
		ChainAssetID: &lease.ChainAssetID,
	}, DepositKeyMismatchCode)
}

func (w *SweepWorker) release(ctx context.Context, lease Lease, code string) error {
	if err := w.store.ReleaseClaim(ctx, lease, w.config.RetryDelay, code); err != nil {
		return fmt.Errorf("release the sweep claim after %s: %w", code, err)
	}
	return nil
}

// Back-pressure: nothing was sent, so the claim goes back with its attempt refunded.
func (w *SweepWorker) deferClaim(ctx context.Context, lease Lease, code string) error {
	if err := w.store.lane.DeferUnsignedClaim(ctx, lease, w.config.RetryDelay, code); err != nil {
		return fmt.Errorf("defer the sweep claim after %s: %w", code, err)
	}
	return nil
}

// Whether the ledger's XRP, posted less every active hold, can hold a fee of feeDrops: once per cycle, not per row.
func (s *Store) nativeCovers(ctx context.Context, networkID uuid.UUID, feeDrops int64) (bool, error) {
	var covers bool
	if err := s.db.WithContext(ctx).Raw(`SELECT COALESCE((SELECT sum(holdable.atomic) FROM (`+
		sqlfrag.NativeHoldable("account.blockchain_id = ?")+`) AS holdable), 0) >= ?`, networkID, feeDrops).
		Row().Scan(&covers); err != nil {
		return false, fmt.Errorf("read what the ledger's XRP can hold: %w", err)
	}
	return covers, nil
}

// The network's bound treasury while a sweep of it is due, "" otherwise: an idle cycle asks the node nothing.
func (s *Store) dueSweepTreasury(ctx context.Context, networkID uuid.UUID) (string, error) {
	var treasury []string
	if err := s.db.WithContext(ctx).Raw(`
		SELECT signer.main_address FROM chain_signer_bindings AS signer
		 WHERE signer.blockchain_id = ? AND EXISTS (
		       SELECT 1 FROM withdrawals AS due
		        WHERE due.blockchain_id = signer.blockchain_id AND `+outbound.Due("due")+s.ownKinds("due")+unparked("due")+`)`,
		networkID).Scan(&treasury).Error; err != nil {
		return "", fmt.Errorf("look for a due XRPL sweep: %w", err)
	}
	if len(treasury) != 1 {
		return "", nil
	}
	return treasury[0], nil
}

func (config TaskConfig) SweepWorkerConfig(networkID uuid.UUID) WorkerConfig {
	sweeps := config.WorkerConfig(networkID)
	sweeps.Owner = SweepOwner
	return sweeps
}

// Named apart from the treasury instance's, so both run; each recovers its own kinds, and settles any.
func (w *SweepWorker) Tasks(config TaskConfig) []tasks.Task {
	if w == nil {
		return nil
	}
	return outbound.Tasks(outbound.Loops{
		Chain:            "xrpl-sweep",
		BroadcastTimeout: LeaseDuration + broadcastTimeout,
		PollInterval:     cmp.Or(config.PollInterval, pollInterval),
		ProcessNext:      w.ProcessNext, Recover: w.Recover, Settle: w.SettleNext,
	})
}

// A sweep's earlier sends are judged at its deposit account's sequence.
func (w *SweepWorker) Recover(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	err := w.store.Recover(ctx, w.config.Owner, w.config.NetworkIDs, w.config.RetryDelay, w.node.AccountState)
	if errors.Is(err, ErrNothingToRecover) {
		return nil
	}
	return err
}

func (w *SweepWorker) SettleNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	err := w.store.SettleNext(ctx, w.config.Owner)
	if errors.Is(err, ErrNothingToSettle) {
		return nil
	}
	return err
}
