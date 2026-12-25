package bitcoinoutbound

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/bitcoinutxo"
	"github.com/devforth/fiatless/application/backend/internal/blockchains/bitcoin/txsize"
	chainbitcoin "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin"
	"github.com/devforth/fiatless/application/backend/internal/dbclock"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/google/uuid"
)

type Node interface {
	// Never reports rejected for an outcome it could not establish.
	SendRaw(ctx context.Context, wire []byte) (SendOutcome, string, error)
	// "" if the node's mempool would take the signed bytes, else its reason; it never relays them.
	TestMempoolAccept(ctx context.Context, wire []byte) (string, error)
}

type FeeSource interface {
	FeeRate(ctx context.Context) (int64, error)
}

type WorkerConfig struct {
	Owner             string
	NetworkIDs        []uuid.UUID
	LeaseDuration     time.Duration
	CoinLeaseDuration time.Duration
	RetryDelay        time.Duration
	ProviderID        string
}

type Worker struct {
	store  *Store
	node   Node
	fees   FeeSource
	signer *TreasurySigner
	config WorkerConfig
	// What one treasury coin adds to a payout's size; the gate prices coins with it.
	inputVBytes int64
	// A change output back to the treasury, and the least change that is not dust.
	changeVBytes, changeDust int64
	// Per network, where the recovery's mempool reading resumes; only ProcessNext's loop touches it.
	mempoolFrom map[uuid.UUID]*MempoolPosition
	// The node's estimate was above the ceiling at the last read: logged once each way.
	overTheFeeLimit atomic.Bool
	// The network's auto sweep at the last scheduled open.
	sweepOff atomic.Bool
}

var ErrInvalidWorker = errors.New("invalid Bitcoin outbound worker")

func NewWorker(
	store *Store, node Node, fees FeeSource, signer *TreasurySigner, config WorkerConfig,
) (*Worker, error) {
	if store == nil || node == nil || fees == nil || signer == nil {
		return nil, ErrInvalidWorker
	}
	config.Owner = strings.TrimSpace(config.Owner)
	config.ProviderID = strings.TrimSpace(config.ProviderID)
	if config.Owner == "" || len(config.Owner) > 255 || config.ProviderID == "" ||
		len(config.NetworkIDs) == 0 || config.LeaseDuration <= 0 ||
		config.CoinLeaseDuration <= 0 || config.RetryDelay < 0 {
		return nil, ErrInvalidWorker
	}
	// A coin hold shorter than the lease could be reclaimed mid-signing.
	if config.CoinLeaseDuration < config.LeaseDuration {
		return nil, fmt.Errorf(
			"%w: coin lease must be at least the withdrawal lease", ErrInvalidWorker)
	}
	treasuryScript, err := signer.ScriptFor(signer.TreasuryAddress())
	if err != nil {
		return nil, fmt.Errorf("%w: treasury script: %v", ErrInvalidWorker, err)
	}
	return &Worker{
		store: store, node: node, fees: fees, signer: signer, config: config,
		inputVBytes:  int64(txsize.InputVBytes(treasuryScript)),
		changeVBytes: int64(txsize.OutputVBytes(treasuryScript)), changeDust: txsize.DustLimit(treasuryScript),
	}, nil
}

// Adopt, recover and fence first: those rows hold money the claim cannot reach.
func (w *Worker) ProcessNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	w.readRecoveryMempool(ctx)
	// Adoption before recovery: a landed transaction ends the case. Neither failure may stop the lane.
	if _, err := w.store.AdoptLandedTransaction(ctx, w.config.NetworkIDs); err == nil {
		return nil
	} else if !errors.Is(err, ErrNothingLanded) {
		applog.L().Error("bitcoin landed-transaction adoption failed; continuing",
			"error", err)
	}
	if closed, err := w.store.CloseStrandedSends(ctx, w.config.NetworkIDs); err != nil {
		applog.L().Error("bitcoin stranded-send close failed; continuing to claim", "error", err)
	} else if closed > 0 {
		applog.L().Warn("a Bitcoin payout send outlived its worker's lease; its outcome is recorded unknown and "+
			"its bytes go out again under a new claim", "attempts", closed)
	}

	// Fence before the claim so a dead withdrawal stops burning attempts; fencing completes no work, so no early return.
	if _, err := w.store.ParkUnresolvableSigning(
		ctx, w.config.NetworkIDs, w.config.Owner,
	); err != nil && !errors.Is(err, ErrNothingToPark) {
		applog.L().Error("bitcoin operator fencing failed; continuing", "error", err)
	}

	if err := w.resendOffChain(ctx); err != nil {
		applog.L().Error("sending the reorged Bitcoin payouts again failed; continuing to claim", "error", err)
	}

	due, err := w.store.hasDueWork(ctx, w.config.NetworkIDs)
	if err != nil || !due {
		return err
	}
	// Before the claim, so the gate prices this cycle's fee; an unanswered read is not a delivery.
	feeRate, err := w.fees.FeeRate(ctx)
	if errors.Is(err, bitcoinutxo.ErrFeeRateOutOfPolicy) {
		// It ends when fees fall, so the lane does not fail: the payouts name it.
		if !w.overTheFeeLimit.Swap(true) {
			applog.L().Warn("the node prices Bitcoin payouts above BITCOIN_OUTBOUND_MAX_FEE_RATE: they wait, unsigned "+
				"and uncharged", "network_ids", w.config.NetworkIDs, "error", err, "next_step", "they go out once "+
				"the estimate falls; on a test network set BITCOIN_OUTBOUND_CONFIRMATION_TARGET to 144, then recreate "+
				"the api (https://fiatless.devforth.io/operate/alerts/payouts#payoutsoverthefeelimit)")
		}
		return w.store.markOverTheFeeLimit(ctx, w.config.NetworkIDs, true)
	}
	if err != nil {
		return fmt.Errorf("read the Bitcoin fee rate: %w", err)
	}
	if w.overTheFeeLimit.Swap(false) {
		applog.L().Info("the node prices Bitcoin payouts inside BITCOIN_OUTBOUND_MAX_FEE_RATE again: they go out",
			"network_ids", w.config.NetworkIDs)
	}
	if err := w.store.markOverTheFeeLimit(ctx, w.config.NetworkIDs, false); err != nil {
		return err
	}
	gate := feeGate{rate: feeRate, inputVBytes: w.inputVBytes}
	execution, err := w.store.claimFundable(
		ctx, w.config.Owner, w.config.NetworkIDs, w.config.LeaseDuration, gate)
	if errors.Is(err, ErrNoWork) {
		return w.store.markHeldBack(ctx, w.config.NetworkIDs, gate)
	}
	if err != nil {
		return err
	}

	// From here on every failure path must release the claim, or the withdrawal stays in `signing` forever.
	prepared, err := w.store.PrepareSend(ctx, execution.Lease, w.signer,
		SigningRequest{
			FeeRateSatPerVByte: feeRate,
			CoinLeaseDuration:  w.config.CoinLeaseDuration,
			ProviderID:         w.config.ProviderID,
		})
	if err != nil {
		switch {
		case outbound.IsInsufficientBalance(err):
			// A precondition, not a delivery: fail now rather than retry to the same answer.
			return w.store.FailUnsignedClaim(ctx, execution.Lease,
				"insufficient_balance", "insufficient confirmed balance for the payout")
		case errors.Is(err, bitcoinutxo.ErrDustPayment):
			// The destination's script sets the dust limit, so no later claim can pay it.
			return w.store.FailUnsignedClaim(ctx, execution.Lease, CodeAmountBelowDustLimit, amountBelowDustMessage)
		case outbound.IsCheckpointUnavailable(err):
			return errors.Join(err, w.store.lane.DeferUnsignedClaim(
				ctx, execution.Lease, w.config.RetryDelay, outbound.CheckpointUnavailableCode))
		}
		// Contention, not a delivery: the next gate sees what took the coins or froze the account.
		switch {
		case errors.Is(err, bitcoinutxo.ErrInsufficientFunds):
			return w.store.lane.DeferUnsignedClaim(
				ctx, execution.Lease, w.config.RetryDelay, string(CodeTreasuryFundsInsufficient))
		case errors.Is(err, outbound.ErrAccountFrozen):
			return errors.Join(err, w.store.lane.DeferUnsignedClaim(
				ctx, execution.Lease, w.config.RetryDelay, string(CodeAccountFrozen)))
		// A cut is not a failure: its deadline or a stop ended signing. A signing that committed unseen is refused
		// here and left to the stranded-send recovery.
		case ctx.Err() != nil:
			return errors.Join(err, w.store.lane.DeferUnsignedClaim(
				ctx, execution.Lease, w.config.RetryDelay, outbound.SigningInterruptedCode))
		}
		return errors.Join(err, w.release(ctx, execution.Lease, CodeSigningFailed))
	}

	return w.send(ctx, execution.Lease, prepared)
}

// recovery-accept's Bitcoin reading; a failure or a pending spender only keeps the recovery open, named, never the lane.
// A treasury too large for its share of the cycle is read on across cycles.
func (w *Worker) readRecoveryMempool(ctx context.Context) {
	reader, ok := w.node.(MempoolReader)
	if !ok {
		return
	}
	// Its share of the cycle, and never more than half of what is left of it.
	budget := mempoolReadingBudget
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)/2)
	}
	reading, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	if w.mempoolFrom == nil {
		w.mempoolFrom = map[uuid.UUID]*MempoolPosition{}
	}
	for _, network := range w.config.NetworkIDs {
		if w.mempoolFrom[network] == nil {
			w.mempoolFrom[network] = &MempoolPosition{}
		}
		spender, err := w.store.ReadRecoveryMempool(reading, network, reader, w.mempoolFrom[network])
		switch {
		case err != nil && reading.Err() != nil && ctx.Err() == nil:
			applog.L().Info("the Bitcoin node's mempool reading for the open recovery used its share of the cycle; "+
				"the next cycle reads on from where it stopped", "blockchain_id", network, "budget", budget,
				"coins_read", w.mempoolFrom[network].read, "outpoints_per_call", w.mempoolFrom[network].pageSize())
		case err != nil:
			applog.L().Error("the Bitcoin node's mempool was not read for the open recovery; it waits and the next "+
				"cycle reads it again", "blockchain_id", network, "error", err)
		case spender != "":
			applog.L().Warn("a transaction the restored database did not sign spends a treasury coin in the Bitcoin "+
				"node's mempool, so the recovery stays open until it confirms: then decide it as recovery-status "+
				"lists it", "blockchain_id", network, "txid", spender)
		}
	}
}

// Only a replica past this worker's lease closes the attempt or moves the payout, so a conflict is its to record.
func (w *Worker) send(ctx context.Context, lease Lease, prepared PreparedTransaction) error {
	_, err := w.store.Broadcast(ctx, prepared, w.config.RetryDelay,
		func(ctx context.Context, wire []byte) (SendOutcome, string, error) {
			// The node's answer to the committed bytes is the send's: a refusal spends the attempt, "not now" waits.
			if err := w.dryRun(ctx, lease, prepared.CoinReservationID, wire); err != nil {
				return SendRejected, "", err
			}
			return w.node.SendRaw(ctx, wire)
		})
	if errors.Is(err, ErrStateConflict) {
		applog.L().Warn("a Bitcoin payout send answered after its worker's lease; another replica already took the "+
			"payout over, so this answer is dropped", "withdrawal", prepared.WithdrawalID, "txid", prepared.TxID)
		return nil
	}
	return err
}

func (w *Worker) release(ctx context.Context, lease Lease, code safeErrorCode) error {
	if err := w.store.ReleaseClaim(ctx, lease, w.config.RetryDelay, code); err != nil {
		return fmt.Errorf("release the claim after %s: %w", code, err)
	}
	return nil
}

// The node takes the bytes only later, or did not answer: the send waits about a block, refunded under code, which
// the schema refunds only for a Bitcoin version's own send.
type notNow struct {
	code   string
	reason error
}

func (n notNow) Error() string {
	return "the Bitcoin node takes this payout only later: " + n.reason.Error()
}

func (n notNow) Unwrap() error { return n.reason }

// The node refuses the bytes for good, in its own words.
type nodeRefused string

func (reason nodeRefused) Error() string {
	return "the Bitcoin node refuses the payout: " + string(reason)
}

// The node takes these later: under its fee floor, or once a chain or conflict clears or a coinbase matures.
var notNowReasons = map[string]string{
	"fee not met": codeFeeBelowNodeFloor, "insufficient fee": codeFeeBelowNodeFloor, "mempool full": codeFeeBelowNodeFloor,
	"too-long-mempool-chain": sweepNodeNotReady, "txn-mempool-conflict": sweepNodeNotReady,
	"premature-spend-of-coinbase": sweepNodeNotReady,
}

// The node holds these bytes already, in its mempool or its chain: the send says so.
var heldReasons = []string{"txn-already-in-mempool", "txn-same-nonwitness-data-in-mempool", "txn-already-known"}

// testmempoolaccept's answer for a coin it has not seen (sendrawtransaction says bad-txns-inputs-missingorspent).
const missingInputs = "missing-inputs"

// A coin the node still calls missing this many blocks after it first did is gone, not unseen.
const unseenCoinBlocks = 6

// Gone six blocks after the node first called them missing, unless the scanner holds a spend the UTXO ingester will apply.
func (s *Store) coinsGone(ctx context.Context, reservationID uuid.UUID) (bool, error) {
	if err := s.db.WithContext(ctx).Exec(`
		UPDATE bitcoin_utxos AS coin
		   SET node_missing_since_position = GREATEST(checkpoint.next_position, checkpoint.observed_position + 1),
		       updated_at = clock_timestamp()
		  FROM chain_sync_checkpoints AS checkpoint
		 WHERE checkpoint.blockchain_id = coin.blockchain_id AND checkpoint.stream = ?
		   AND coin.reserved_by_reservation_id = ? AND coin.status = 'reserved'
		   -- A head further off than a payout is claimed under may be the node's lie, which no scan would ever pass.
		   AND public.scanner_lag_within_confirmations(checkpoint.blockchain_id,
		       checkpoint.observed_position - checkpoint.next_position + 1)
		   -- An answer twice the wait old is an earlier episode: the coin may have come back since.
		   AND (coin.node_missing_since_position IS NULL
		        OR checkpoint.next_position - coin.node_missing_since_position >= 2 * ?)`,
		chainbitcoin.Stream, reservationID, unseenCoinBlocks).Error; err != nil {
		return false, fmt.Errorf("record when the node first called the Bitcoin payout's coins missing: %w", err)
	}
	var gone bool
	if err := s.db.WithContext(ctx).Raw(`
		SELECT COALESCE(bool_and(COALESCE(
		           checkpoint.next_position - coin.node_missing_since_position >= ? AND NOT EXISTS (
		               SELECT 1
		                 FROM chain_effects AS spend
		                 JOIN chain_events AS event
		                   ON event.id = spend.event_id AND event.blockchain_id = spend.blockchain_id
		                  AND event.status = 'canonical'
		                 JOIN chain_transactions AS spender
		                   ON spender.blockchain_id = event.blockchain_id AND spender.tx_hash = event.tx_id
		                  AND spender.state <> 'reverted'
		                WHERE spend.blockchain_id = coin.blockchain_id
		                  AND spend.chain_asset_id = native.id AND spend.address = coin.address
		                  AND spend.effect_key = 'in:' || coin.txid || ':' || coin.vout),
		           FALSE)), FALSE)
		  FROM bitcoin_utxos AS coin
		  JOIN chain_assets AS native ON native.blockchain_id = coin.blockchain_id AND native.standard = 'native'
		  JOIN chain_sync_checkpoints AS checkpoint
		    ON checkpoint.blockchain_id = coin.blockchain_id AND checkpoint.stream = ?
		 WHERE coin.reserved_by_reservation_id = ?`,
		unseenCoinBlocks, chainbitcoin.Stream, reservationID).Row().Scan(&gone); err != nil {
		return false, fmt.Errorf("read how long the node has called the Bitcoin payout's coins missing: %w", err)
	}
	return gone, nil
}

// Bounds the node's check of one send.
const dryRunTimeout = 20 * time.Second

// Each send of a version, committed with its coins and holds, first goes past the node's mempool, which never relays
// it: nil sends it, an error is the send's refusal.
func (w *Worker) dryRun(ctx context.Context, lease Lease, reservationID uuid.UUID, wire []byte) error {
	checked, cancel := context.WithTimeout(ctx, dryRunTimeout)
	defer cancel()
	seen, clockErr := dbclock.Wall(w.store.db.WithContext(ctx))
	reason, err := w.node.TestMempoolAccept(checked, wire)
	var refusal *chainbitcoin.RPCError
	switch {
	// Core's rpcwhitelist withholds a method with a bare 403; either way the send decides, as before.
	case errors.As(err, &refusal) && requestRefusals[refusal.Code],
		err != nil && strings.Contains(err.Error(), "node returned HTTP 403"):
		applog.L().Warn("the Bitcoin node will not run testmempoolaccept; the payout goes to the send unchecked",
			"error", err)
		return nil
	case errors.As(err, &refusal) && bytesRefusals[refusal.Code]:
		return w.refused(ctx, lease, refusal.Error())
	case err != nil:
		return notNow{code: sweepNodeNotReady, reason: err}
	case reason == "" || slices.ContainsFunc(heldReasons, func(held string) bool { return strings.Contains(reason, held) }):
		// A version the node would take clears its asset's refusal.
		_, err := treasurycustody.LiftTransferRefusal(ctx, w.store.db, lease.BlockchainID, lease.ChainAssetID, seen)
		if err := cmp.Or(clockErr, err); err != nil {
			applog.L().Warn("the Bitcoin payout's cleared refusal was not recorded; payouts continue", "error", err)
		}
		return nil
	}
	answer := fmt.Errorf("testmempoolaccept answered %s", reason)
	if strings.Contains(reason, missingInputs) {
		gone, err := w.store.coinsGone(ctx, reservationID)
		if err != nil || !gone {
			return notNow{code: sweepNodeNotReady, reason: errors.Join(answer, err)}
		}
		return w.refused(ctx, lease, reason)
	}
	for wait, code := range notNowReasons {
		if strings.Contains(reason, wait) {
			return notNow{code: code, reason: answer}
		}
	}
	return w.refused(ctx, lease, reason)
}

// The asset reads unpayable until a dry run passes; the payout keeps its coins, as the bytes may still be mined.
func (w *Worker) refused(ctx context.Context, lease Lease, answer string) error {
	applog.L().Warn("the Bitcoin node refuses a payout's signed bytes; it keeps its coins and spends an attempt",
		"withdrawal_id", lease.WithdrawalID, "network_id", lease.BlockchainID, "answer", answer)
	if err := treasurycustody.RecordTransferRefusal(
		ctx, w.store.db, lease.BlockchainID, lease.ChainAssetID); err != nil {
		applog.L().Warn("the Bitcoin asset's refusal was not recorded; the payout still waits", "error", err)
	}
	return nodeRefused(answer)
}
