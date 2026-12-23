package xrploutbound

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/dbclock"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

type Node interface {
	ReserveReader
	// The engine result of the node's dry run of an unsigned payment; "" where the node has no simulate.
	Simulate(ctx context.Context, payment map[string]any) (string, error)
	Submit(ctx context.Context, blob string) (SendOutcome, string, error)
}

// Both lines carry the issuer's NoRipple, so the payment cannot ripple through it: signed, it lands tecPATH_DRY.
const RefusalNoRipple = "issuer_blocks_rippling"

// Dry-run answers the destination causes: that payout fails alone, by what the merchant must change, and the asset
// stays payable.
var destinationRefusals = map[string]struct{ code, message string }{
	"tecNO_DST_INSUF_XRP": {"destination_account_below_reserve", "the destination account does not exist, and a " +
		"payment that creates it must carry at least the network's base reserve"},
	"tecNO_DST": {"destination_account_not_found", "the destination account does not exist, and only an XRP " +
		"payment of at least the network's base reserve creates one"},
	"tecDST_TAG_NEEDED": {"destination_tag_required", "the destination account takes only payments that carry " +
		"a destination tag"},
	"tecNO_PERMISSION": {"destination_refuses_the_sender", "the destination account takes payments only from " +
		"senders it has authorized"},
}

type WorkerConfig struct {
	Owner         string
	NetworkIDs    []uuid.UUID
	LeaseDuration time.Duration
	LedgerWindow  uint32
	FeeDrops      int64
	RetryDelay    time.Duration
	ProviderID    string
}

type Worker struct {
	store  *Store
	node   Node
	signer Signer
	config WorkerConfig
	// Logged once per wait, not once per cycle.
	waitingOnFeeFloor atomic.Bool
}

var ErrInvalidWorker = errors.New("invalid XRPL outbound worker")

func NewWorker(store *Store, node Node, signer Signer, config WorkerConfig) (*Worker, error) {
	if store == nil || node == nil || signer == nil {
		return nil, ErrInvalidWorker
	}
	config, err := config.checked()
	if err != nil {
		return nil, err
	}
	return &Worker{store: store, node: node, signer: signer, config: config}, nil
}

// Either instance's configuration, trimmed.
func (config WorkerConfig) checked() (WorkerConfig, error) {
	config.Owner = strings.TrimSpace(config.Owner)
	config.ProviderID = strings.TrimSpace(config.ProviderID)
	if config.Owner == "" || len(config.Owner) > 255 || config.ProviderID == "" ||
		len(config.NetworkIDs) == 0 || config.LeaseDuration <= 0 ||
		config.RetryDelay < 0 || config.FeeDrops <= 0 {
		return WorkerConfig{}, ErrInvalidWorker
	}
	if config.LedgerWindow == 0 || config.LedgerWindow > maxLedgerWindow {
		return WorkerConfig{}, fmt.Errorf("%w: ledger window must be between 1 and %d",
			ErrInvalidWorker, maxLedgerWindow)
	}
	return config, nil
}

func (w *Worker) ProcessNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	needed, err := w.store.needsTreasuryRead(ctx, w.config.NetworkIDs, w.signer.Address(), true)
	if err != nil || !needed {
		return err
	}
	// Before the claim, so the gate reads this cycle's balances; signing reuses them.
	account, reserve, err := observeReserve(ctx, w.store, w.node, w.signer.Address(), w.config.NetworkIDs)
	if errors.Is(err, ErrLedgerAheadOfScanner) {
		// Unclaimed, so no attempt is spent; each due payout names the wait.
		logScannerWait(w.config.NetworkIDs, err)
		return w.store.markWaiting(ctx, w.config.NetworkIDs, outbound.CheckpointUnavailableCode)
	}
	// Never funded, it holds nothing: a payout waits for funds, unless the ledger cannot cover it anyway.
	unfunded := errors.Is(err, ErrAccountNotFound)
	if err != nil && !unfunded {
		// Unclaimed: a claim spends an attempt, and an unanswered read is not a delivery.
		return fmt.Errorf("read the XRPL treasury: %w", err)
	}
	var unread error
	if unfunded {
		// As the observer reads it with payouts off: 0 of every asset at the ledger the node named.
		recorded := recordAbsentCustody(ctx, w.store, w.signer.Address(), w.config.NetworkIDs, AbsentAt(err))
		if recorded != nil && !errors.Is(recorded, ErrLedgerAheadOfScanner) {
			applog.L().Warn("XRPL treasury custody read failed; payouts continue", "error", recorded)
		}
	} else {
		read, err := observeIssuedCustody(ctx, w.store, w.node, w.signer.Address(), w.config.NetworkIDs)
		if err != nil {
			// Custody alone: it holds back no payout.
			applog.L().Warn("XRPL treasury custody read failed; payouts continue", "error", err)
		}
		// One currency's line or issuer that cannot be read holds back no other payout.
		unread = w.observeTreasuryLines(ctx, read)
	}
	// Under it a payment is queued or refused, and each window it misses would spend an attempt.
	if reserve.FeeFloorDrops > uint64(w.config.FeeDrops) { //nolint:gosec // G115: checked() refused a fee below 1
		return errors.Join(unread, w.waitOutFeeFloor(ctx, reserve.FeeFloorDrops))
	}
	if w.waitingOnFeeFloor.Swap(false) {
		applog.L().Info("the XRPL node's fee floor is back under XRPL_OUTBOUND_FEE_DROPS: payouts go out",
			"network_ids", w.config.NetworkIDs)
	}
	return errors.Join(unread, w.processFundable(ctx, account, unfunded))
}

func logSequenceHold(withdrawalID uuid.UUID) {
	applog.L().Warn("an XRPL withdrawal is set aside with its holds: the account it leaves used the sequence of a send "+
		"of it that the scanner never saw land, and no recorded transaction used it", "withdrawal_id", withdrawalID,
		"code", sequenceUsedUnseenCode, "next_step", "find that account's transaction at that sequence on an explorer "+
			"and close the withdrawal's case with Resolve in the console's Cases once it is not this one's; "+
			"if it is, leave the case open: the node dropped it from its ledger "+
			"(https://fiatless.devforth.io/operate/alerts/payouts#outboundreconciliationneedsanoperator)")
}

func logScannerWait(networkIDs []uuid.UUID, err error) {
	applog.L().Warn("an XRPL payout waits, uncharged, for the scanner to read up to its node's validated ledger",
		"network_ids", networkIDs, "error", err,
		"next_step", "it goes out once the scanner catches up (https://fiatless.devforth.io/operate/alerts/scanners#scannerbehindhead); "+
			"if the scanner is at the network's head, XRPL_NODE_URL serves a ledger the network does not have: "+
			"point it at a node you trust")
}

// Unclaimed, so no attempt is spent; each due payout names why it waits.
func (w *Worker) waitOutFeeFloor(ctx context.Context, floor uint64) error {
	if err := w.store.markWaiting(ctx, w.config.NetworkIDs, feeFloorHeldBackCode); err != nil {
		return err
	}
	if !w.waitingOnFeeFloor.Swap(true) {
		applog.L().Warn("the XRPL node's fee floor is above XRPL_OUTBOUND_FEE_DROPS: payouts wait, unclaimed and "+
			"uncharged", "network_ids", w.config.NetworkIDs, "fee_drops", w.config.FeeDrops, "floor_drops", floor,
			"next_step", "they go out once the network's load falls; to send meanwhile, raise XRPL_OUTBOUND_FEE_DROPS "+
				"to at least the floor and recreate the api with the new environment "+
				"(https://fiatless.devforth.io/operate/alerts/payouts#withdrawalsnotleavingthequeue)")
	}
	return nil
}

func (w *Worker) processFundable(ctx context.Context, account AccountState, unfunded bool) error {
	execution, err := w.store.claimFundable(ctx, w.config.Owner, w.config.NetworkIDs,
		w.config.LeaseDuration, w.config.FeeDrops, unfunded)
	if errors.Is(err, ErrNoWork) {
		return w.store.markHeldBack(ctx, w.config.NetworkIDs, w.config.FeeDrops, unfunded)
	}
	if err != nil {
		return err
	}
	// Before anything signs it again or fails it: an earlier send of it may have landed without the scanner seeing it.
	switch check, err := w.store.holdIfSequenceUsed(ctx, execution.Lease, account); {
	case err != nil:
		return errors.Join(err, w.release(ctx, execution.Lease, "signing_failed"))
	case check == sequencePending:
		return w.deferClaim(ctx, execution.Lease, outbound.CheckpointUnavailableCode)
	case check == sequenceHeld:
		logSequenceHold(execution.Lease.WithdrawalID)
		return nil
	}

	// An unfunded account holds no line and pays nothing the node could run.
	if !unfunded {
		if passed, err := w.checkPayment(ctx, *execution); !passed {
			return err
		}
	}

	prepared, err := w.store.PrepareSignedTransaction(ctx, execution.Lease, w.signer,
		SigningRequest{
			Account: account, LedgerWindow: w.config.LedgerWindow,
			FeeDrops: w.config.FeeDrops, ProviderID: w.config.ProviderID,
		})
	if err != nil {
		if outbound.IsInsufficientBalance(err) {
			// A precondition, not a delivery: fail now rather than retry to the same answer.
			return w.store.FailUnsignedClaim(ctx, execution.Lease,
				"insufficient_balance", "insufficient confirmed balance for the payout")
		}
		if refused, ok := errors.AsType[treasuryLineRefused](err); ok {
			return w.store.FailUnsignedClaim(ctx, execution.Lease, string(refused), refused.Error())
		}
		if outbound.IsCheckpointUnavailable(err) {
			return errors.Join(err, w.deferClaim(ctx, execution.Lease, outbound.CheckpointUnavailableCode))
		}
		if errors.Is(err, ErrLedgerAheadOfScanner) {
			logScannerWait(w.config.NetworkIDs, err)
			return w.deferClaim(ctx, execution.Lease, outbound.CheckpointUnavailableCode)
		}
		// A cut is not a failure: its deadline or a stop ended signing, so nothing was signed.
		if ctx.Err() != nil {
			return errors.Join(err, w.deferClaim(ctx, execution.Lease, outbound.SigningInterruptedCode))
		}
		// The bytes the payout already holds: same sequence, same window. They wait, uncharged, for the ledger to move.
		if outbound.IsSameSignedBytes(err) {
			return w.deferClaim(ctx, execution.Lease, validatedLedgerUnchangedCode)
		}
		code := "signing_failed"
		switch {
		case errors.Is(err, ErrReserveUnmet):
			code = reserveHeldBackCode
		case errors.Is(err, ErrIssuedFundsUnmet):
			code = fundsHeldBackCode
		case errors.Is(err, outbound.ErrAccountFrozen):
			code = outbound.AccountFrozenCode
		}
		return errors.Join(err, w.release(ctx, execution.Lease, code))
	}
	_, err = w.store.Broadcast(ctx, prepared, w.config.RetryDelay, w.node.Submit)
	return err
}

// The treasury's own line for every due issued payout, for the gate, unless custody read it; the issuer has none.
func (w *Worker) observeTreasuryLines(ctx context.Context, read map[uuid.UUID]bool) error {
	due, err := w.store.dueIssuedAssets(ctx, w.config.NetworkIDs)
	if err != nil {
		return err
	}
	var failed []error
	for _, asset := range due {
		if asset.Issuer == w.signer.Address() || read[asset.ChainAssetID] {
			continue
		}
		if _, err := observeLine(ctx, w.store, w.node, asset.BlockchainID, asset.ChainAssetID,
			w.signer.Address(), asset.Currency, asset.Issuer); err != nil {
			failed = append(failed, err)
		}
	}
	return errors.Join(failed...)
}

// Fresh lines, then the state's own refusals, then the node's dry run: false means the claim is done.
func (w *Worker) checkPayment(ctx context.Context, execution Execution) (bool, error) {
	lines, err := w.observeIssued(ctx, execution)
	if err != nil {
		// No account holds no line: an answer, so it spends the attempt; a read that failed is back-pressure.
		if errors.Is(err, ErrAccountNotFound) {
			return false, errors.Join(err, w.release(ctx, execution.Lease, "trust_line_account_not_found"))
		}
		return false, errors.Join(err, w.deferClaim(ctx, execution.Lease, "trust_line_unavailable"))
	}
	// A refusal the state names is signing's, under the sequence lock and by that name.
	db := w.store.db.WithContext(ctx)
	if checkIssuedPayment(db, execution, w.config.FeeDrops) != nil ||
		checkReserve(db, execution, w.config.FeeDrops) != nil {
		return true, nil
	}
	if len(lines) == 2 && lines[0].IssuerNoRipple && lines[1].IssuerNoRipple {
		return false, errors.Join(treasurycustody.RecordTransferRefusal(ctx, w.store.db, execution.Lease.BlockchainID,
			execution.Lease.ChainAssetID), w.store.FailUnsignedClaim(ctx, execution.Lease, RefusalNoRipple,
			"the issuer set NoRipple on both the treasury's and the destination's trust line, "+
				"so the payment cannot pass through it"))
	}
	return w.simulate(ctx, execution)
}

func (w *Worker) observeIssued(ctx context.Context, execution Execution) ([]TrustLine, error) {
	if !execution.IsIssued() {
		return nil, nil
	}
	lines := make([]TrustLine, 0, 2)
	for _, address := range []string{execution.SourceAddress, execution.DestinationAddress} {
		line, err := observeLine(ctx, w.store, w.node, execution.Lease.BlockchainID, execution.Lease.ChainAssetID,
			address, execution.IssuedCurrency, execution.IssuedIssuer)
		if err != nil {
			return nil, err
		}
		lines = append(lines, line)
	}
	return lines, nil
}

// A payment the node would include and fail burns its fee for nothing, so it fails unsigned instead.
func (w *Worker) simulate(ctx context.Context, execution Execution) (bool, error) {
	payment := withdrawalPayment(execution, w.config.FeeDrops, 0, 0)
	// The node fills the sequence, and no ledger bounds a dry run.
	delete(payment, "Sequence")
	delete(payment, "LastLedgerSequence")
	seen, clockErr := dbclock.Wall(w.store.db.WithContext(ctx))
	result, err := w.node.Simulate(ctx, payment)
	switch {
	case err != nil:
		return false, errors.Join(fmt.Errorf("simulate the XRPL payment: %w", err),
			w.deferClaim(ctx, execution.Lease, "rpc_estimate_failed"))
	case result == "":
		applog.L().Warn("the XRPL node will not run simulate; the payout is signed unchecked",
			"withdrawal_id", execution.Lease.WithdrawalID, "network_id", execution.Lease.BlockchainID)
		return true, nil
	case result == "tesSUCCESS":
		_, err := treasurycustody.LiftTransferRefusal(ctx, w.store.db, execution.Lease.BlockchainID,
			execution.Lease.ChainAssetID, seen)
		if err := cmp.Or(clockErr, err); err != nil {
			applog.L().Warn("the XRPL asset's cleared refusal was not recorded; payouts continue", "error", err)
		}
		return true, nil
	// Not now: a retry, a local refusal such as the fee under load, or a sequence the open ledger moved past.
	case strings.HasPrefix(result, "ter"), strings.HasPrefix(result, "tel"), result == "tefPAST_SEQ":
		return false, errors.Join(fmt.Errorf("XRPL simulate answered %s; the payout waits", result),
			w.store.lane.DeferUnsignedClaim(ctx, execution.Lease, outbound.NotNowRetryDelay, "rpc_estimate_failed"))
	case result == "tecUNFUNDED_PAYMENT":
		// A spend since the gate's reading took the XRP: a wait for funds, as the fence names it.
		return false, w.release(ctx, execution.Lease, reserveHeldBackCode)
	}
	if refusal, ok := destinationRefusals[result]; ok {
		applog.L().Info("the XRPL node refuses a payout for its destination; it fails unsigned",
			"withdrawal_id", execution.Lease.WithdrawalID, "answer", result)
		return false, w.store.FailUnsignedClaim(ctx, execution.Lease, refusal.code,
			refusal.message+", so it was not signed and paid no fee")
	}
	code, message, err := treasurycustody.NodeRefusal(ctx, w.store.db, execution.Lease.WithdrawalID,
		execution.Lease.BlockchainID, execution.Lease.ChainAssetID, "XRPL simulate answered "+result)
	return false, errors.Join(err, w.store.FailUnsignedClaim(ctx, execution.Lease, code, message))
}

func observeLine(
	ctx context.Context, store *Store, node ReserveReader, blockchainID, chainAssetID uuid.UUID,
	address, currency, issuer string,
) (TrustLine, error) {
	line, err := node.TrustLine(ctx, address, currency, issuer)
	if err != nil {
		return TrustLine{}, fmt.Errorf("read the XRPL trust line of %s: %w", address, err)
	}
	// Recorded forward only: a line read past the scanner's ledger would hold the row there.
	if _, err := WindowStart(store.db.WithContext(ctx), blockchainID, line.ObservedLedger); err != nil {
		return TrustLine{}, err
	}
	if !line.Present {
		// Written as zero, not skipped: "no line" must overwrite a row that says there is one.
		line.Limit, line.Balance = "0", "0"
	}
	return line, store.RecordTrustLine(ctx, TrustLineObservation{
		BlockchainID: blockchainID, Address: address, ChainAssetID: chainAssetID,
		Limit: line.Limit, Balance: line.Balance,
		Frozen: line.Frozen, PeerFrozen: line.PeerFrozen,
		Authorized: line.Authorized, ObservedLedger: line.ObservedLedger,
		IssuerGlobalFreeze: line.IssuerGlobalFreeze, IssuerTransferRate: line.IssuerTransferRate,
	})
}

func (w *Worker) release(ctx context.Context, lease Lease, code string) error {
	if err := w.store.ReleaseClaim(ctx, lease, w.config.RetryDelay, code); err != nil {
		return fmt.Errorf("release the claim after %s: %w", code, err)
	}
	return nil
}

// Back-pressure: the node did not answer, so the claim goes back with its attempt refunded.
func (w *Worker) deferClaim(ctx context.Context, lease Lease, code string) error {
	if err := w.store.lane.DeferUnsignedClaim(ctx, lease, w.config.RetryDelay, code); err != nil {
		return fmt.Errorf("defer the claim after %s: %w", code, err)
	}
	return nil
}
