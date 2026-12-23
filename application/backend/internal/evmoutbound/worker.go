package evmoutbound

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/blockchains/ethereum/utils/withdrawal"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/google/uuid"
)

const (
	defaultOutboundObservationTimeout = 30 * time.Second
	defaultOutboundBroadcastTimeout   = 30 * time.Second
	outboundPersistenceTimeout        = 5 * time.Second

	reconciliationEvidenceInvalidCode       = "reconciliation_evidence_invalid"
	reconciliationLookupFailedCode          = "reconciliation_lookup_failed"
	reconciliationObservedMismatchCode      = "reconciliation_observed_mismatch"
	reconciliationNonceLookupFailedCode     = "reconciliation_nonce_lookup_failed"
	reconciliationNonceAdvancedCode         = "reconciliation_nonce_advanced"
	reconciliationPrepareFailedCode         = "reconciliation_prepare_failed"
	reconciliationSendFailedCode            = "reconciliation_send_failed"
	reconciliationAcceptanceUnknownCode     = "reconciliation_acceptance_unknown"
	reconciliationInterruptedAfterStartCode = "reconciliation_interrupted_after_start"
	reconciliationFeeBelowBaseCode          = "reconciliation_max_fee_below_base_fee"

	// The scanner fell behind or opened its reorg fence between a payout's claim and its signing.
	checkpointUnavailableCode = outbound.CheckpointUnavailableCode
)

type NodeRPC interface {
	PendingNonceAt(ctx context.Context, account common.Address) (uint64, error)
	EstimateGas(ctx context.Context, call ethereum.CallMsg) (uint64, error)
	SuggestGasPrice(ctx context.Context) (*big.Int, error)
	SuggestGasTipCap(ctx context.Context) (*big.Int, error)
	HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error)
	TransactionByHash(ctx context.Context, hash common.Hash) (*types.Transaction, bool, error)
	SendRawTransaction(ctx context.Context, wire []byte) (common.Hash, error)
	BalanceAtCanonicalHash(ctx context.Context, account common.Address, blockHash common.Hash) (*big.Int, error)
	// The nonce at a canonical block, by hash: an evicted send is told from a spent nonce only there.
	CallContext(ctx context.Context, result any, method string, args ...any) error
	ERC20BalanceAtCanonicalHash(
		ctx context.Context, account, contract common.Address, blockHash common.Hash,
	) (*big.Int, error)
}

type Network struct {
	Provider string
	Node     NodeRPC
	// The treasury's key: the treasury instance's alone.
	Signer withdrawal.TransactionSigner
	// The network's deposit keys: the sweep instance signs with them, the treasury's only checks a gas top-up's
	// destination, and without them sends none.
	DepositKeys *DepositKeys
	Policy      NetworkPolicy
	// Its GasPriceOracle predeploy has code: every send also pays an L1 data fee.
	OPStack bool
}

type WorkerConfig struct {
	Owner              string
	LeaseDuration      time.Duration
	ObservationTimeout time.Duration
	BroadcastTimeout   time.Duration
	RetryDelay         time.Duration
	// The deepest reorg the networks' scanner follows: nonce evidence counts only once its block is below it.
	ReorgDepth uint64
	// The sweep instance: deposit keys sign sweeps alone. Otherwise the treasury's key signs payouts and gas top-ups.
	Sweeps bool
}

// Confirmation is not polled here: the canonical scanner ingests the tx and settlement follows.
type Worker struct {
	store              *Store
	networks           map[uuid.UUID]Network
	networkIDs         []uuid.UUID
	owner              string
	leaseDuration      time.Duration
	observationTimeout time.Duration
	broadcastTimeout   time.Duration
	retryDelay         time.Duration
	// How long a ledger's refusal of a never-sent payout holds the network before the case parks.
	parkRefusedSendAfter time.Duration
	reorgDepth           uint64
	// Networks whose cursor check at the confirmed block went unread, warned once until it reads again.
	unreadConfirmed sync.Map
	sweeps          bool
}

const defaultParkRefusedSendAfter = 30 * time.Minute

func NewWorkerWithConfig(store *Store, config WorkerConfig, networks map[uuid.UUID]Network) (*Worker, error) {
	config.Owner = strings.TrimSpace(config.Owner)
	if store == nil || !validReconciliationOwner(config.Owner) ||
		config.LeaseDuration <= 0 || config.ObservationTimeout <= 0 ||
		config.ObservationTimeout >= config.LeaseDuration || config.BroadcastTimeout <= 0 ||
		config.LeaseDuration <= outboundPersistenceTimeout ||
		config.BroadcastTimeout >= config.LeaseDuration-outboundPersistenceTimeout ||
		config.BroadcastTimeout >= scan.ReorgFenceWaitTimeout-outboundPersistenceTimeout ||
		config.RetryDelay < 0 || config.ReorgDepth == 0 || config.ReorgDepth > math.MaxInt64 || len(networks) == 0 {
		return nil, errors.New("invalid EVM withdrawal worker configuration")
	}
	bound := make(map[uuid.UUID]Network, len(networks))
	networkIDs := make([]uuid.UUID, 0, len(networks))
	episodes := new(NonceTooLowEpisodes)
	for id, network := range networks {
		// Each instance signs with one kind of key: the treasury's, or the network's deposit keys.
		keyed := network.Signer != nil
		if config.Sweeps {
			keyed = network.Signer == nil && network.DepositKeys != nil
		}
		if id == uuid.Nil || network.Node == nil || !keyed ||
			(network.DepositKeys != nil && network.DepositKeys.BlockchainID() != id) ||
			!providerIDPattern.MatchString(network.Provider) || network.Policy.Validate() != nil {
			return nil, errors.New("invalid EVM withdrawal worker network binding")
		}
		network.Policy = network.Policy.clone()
		network.Node = observedNode{NodeRPC: network.Node, episodes: episodes, blockchainID: id}
		bound[id] = network
		networkIDs = append(networkIDs, id)
	}
	return &Worker{
		store: store, networks: bound, networkIDs: networkIDs,
		owner: config.Owner, leaseDuration: config.LeaseDuration,
		observationTimeout: config.ObservationTimeout,
		broadcastTimeout:   config.BroadcastTimeout, retryDelay: config.RetryDelay,
		parkRefusedSendAfter: defaultParkRefusedSendAfter,
		reorgDepth:           config.ReorgDepth, sweeps: config.Sweeps,
	}, nil
}

func (w *Worker) ProcessNext(ctx context.Context) error {
	if w.sweeps {
		return w.processSweep(ctx)
	}
	// Before the claim: a claim spends an attempt, and an unanswered read is not a delivery.
	reading, err := w.readTreasuries(ctx)
	rollup, rollupErr := w.priceRollupFees(ctx, reading)
	nonces, nonceErr := w.readTreasuryNonces(ctx, reading)
	err = errors.Join(err, rollupErr, nonceErr)
	if len(reading) == 0 {
		return err
	}
	// Every cycle, a busy one too, so a wait is named while the treasury is busy and ends after a refill.
	return errors.Join(err, w.store.recordTreasuryHeadroom(ctx, reading),
		w.processFundable(ctx, reading, rollup, nonces))
}

// Before the claim too: an OP-stack network whose L1 fee cannot be held claims nothing.
func (w *Worker) priceRollupFees(ctx context.Context, reading treasuryReading) (map[uuid.UUID]*big.Int, error) {
	networkIDs, _ := reading.ids()
	fees := make(map[uuid.UUID]*big.Int)
	var failed []error
	for _, networkID := range networkIDs {
		network := w.networks[networkID]
		if !network.OPStack {
			continue
		}
		observationContext, cancel := context.WithTimeout(ctx, w.observationTimeout)
		fee, err := RollupFeeCeiling(observationContext, LatestOracle(network.Node), network.Policy)
		cancel()
		if err == nil && fee.Cmp(network.Policy.MaximumTotalFeeAtomic) >= 0 {
			err = errors.New("the L1 data fee alone reaches the total fee ceiling")
		}
		if err != nil {
			reading.drop(networkID)
			failed = append(failed, fmt.Errorf("price the EVM rollup fee of %s: %w", networkID, err))
			continue
		}
		fees[networkID] = fee
	}
	return fees, errors.Join(failed...)
}

func (w *Worker) processFundable(
	ctx context.Context, reading treasuryReading, rollup map[uuid.UUID]*big.Int, nonces map[uuid.UUID]treasuryNonce,
) error {
	// Only networks whose treasury was read: an unread one claims nothing, uncovered payouts included.
	read, _ := reading.ids()
	// A scanner drain opens past the count on this tick's own grid: wait it out, never past the deferral it replaces.
	deadline := time.Now().Add(min(w.retryDelay/3, MaxScannerWait))
	execution, err := w.store.claimFundable(ctx, w.owner, w.leaseDuration, read, reading)
	waited, behind := false, false
	w.waitOutScanner(ctx, deadline, func() (uuid.UUID, bool) {
		if !errors.Is(err, ErrNoWithdrawal) {
			return uuid.Nil, false
		}
		var networkID uuid.UUID
		networkID, behind = w.store.dueBehindTheScanner(ctx, read)
		waited = waited || behind
		return networkID, behind
	}, func() { execution, err = w.store.claimFundable(ctx, w.owner, w.leaseDuration, read, reading) },
		"step", "claim")
	// The scanner caught up between the last refused claim and the check after it: claim once more.
	if waited && !behind && errors.Is(err, ErrNoWithdrawal) && ctx.Err() == nil {
		execution, err = w.store.claimFundable(ctx, w.owner, w.leaseDuration, read, reading)
	}
	if errors.Is(err, ErrNoWithdrawal) {
		w.store.namePayoutSendHold(ctx)
		return nil
	}
	if err != nil {
		return err
	}

	network, ok := w.networks[execution.BlockchainID]
	if !ok {
		return w.store.FailPreBroadcast(ctx, execution.Lease, "network_not_wired", "no outbound RPC worker is wired for this network")
	}
	if execution.Kind == models.WithdrawalKindGasTopUp {
		if ended, err := w.refuseUnderivedTopUp(ctx, network, execution); ended {
			return err
		}
		there, err := w.gasAlreadyThere(ctx, network, execution)
		if err != nil || there {
			cleanupContext, cancel := w.persistenceContext(ctx)
			defer cancel()
			if err != nil {
				return errors.Join(err, w.store.DeferPreBroadcast(cleanupContext, execution.Lease, w.retryDelay,
					"rpc_estimate_failed"))
			}
			return w.store.FailPreBroadcast(cleanupContext, execution.Lease, outbound.GasAlreadyThereCode,
				"the deposit already holds its sweep's fee, so this gas top-up was not sent")
		}
	}
	if err := w.store.checkLedger(ctx, execution.Lease); err != nil {
		cleanupContext, cancel := w.persistenceContext(ctx)
		defer cancel()
		return w.handlePrepareError(cleanupContext, execution.Lease, err)
	}
	nonce, ok := nonces[execution.BlockchainID]
	if !ok {
		cleanupContext, cancel := w.persistenceContext(ctx)
		defer cancel()
		return w.store.DeferPreBroadcast(cleanupContext, execution.Lease, w.retryDelay, "rpc_estimate_failed")
	}
	observationContext, cancelObservation := context.WithTimeout(ctx, w.observationTimeout)
	estimate, err := w.estimate(observationContext, network, execution, rollup[execution.BlockchainID], nonce)
	cancelObservation()
	if err != nil {
		// Only node reads happened, nothing durable, so a plain requeue is safe.
		cleanupContext, cancel := w.persistenceContext(ctx)
		defer cancel()
		if IsTokenRefusal(err) && execution.AssetStandard == models.AssetStandardEVMERC20 {
			return w.failRefusedToken(ctx, cleanupContext, network, execution)
		}
		if errors.Is(err, ErrTransferRefused) {
			return w.store.RetryPreBroadcast(cleanupContext, execution.Lease, w.retryDelay, "rpc_estimate_refused")
		}
		// Back-pressure: an unanswered read or a price past the ceiling spends no attempt.
		return w.store.DeferPreBroadcast(cleanupContext, execution.Lease, w.retryDelay, "rpc_estimate_failed")
	}
	if execution.AssetStandard == models.AssetStandardEVMERC20 {
		// Only a refusal recorded before this claim: one recorded since may have seen a newer head.
		if _, err := treasurycustody.LiftTransferRefusal(ctx, w.store.db, execution.BlockchainID,
			execution.ChainAssetID, execution.Lease.AcquiredAt); err != nil {
			applog.L().Warn("the EVM token's cleared refusal was not recorded; payouts continue", "error", err)
		}
	}
	return w.signAndSend(ctx, deadline, network, execution, network.Signer, estimate)
}

// A gas top-up needs no approval, so the deposit key itself vouches for its destination: a row alone, which the api's
// database password can write, does not. True once the claim is ended or deferred.
func (w *Worker) refuseUnderivedTopUp(ctx context.Context, network Network, execution *Execution) (bool, error) {
	deposit, sweptAssetID, err := outbound.ToppedUpDeposit(ctx, w.store.db, execution.Lease.WithdrawalID)
	if err == nil {
		deposit.Address = strings.ToLower(execution.DestinationAddress)
		_, err = network.DepositKeys.Signer(ctx, deposit)
	}
	if err == nil {
		return false, nil
	}
	cleanupContext, cancel := w.persistenceContext(ctx)
	defer cancel()
	if errors.Is(err, outbound.ErrDepositKeyMismatch) {
		return true, w.refuseDepositKey(cleanupContext, execution, deposit.WalletID, sweptAssetID)
	}
	return true, errors.Join(err, w.store.DeferPreBroadcast(cleanupContext, execution.Lease, w.retryDelay,
		outbound.SigningInterruptedCode))
}

// The deposit a gas top-up pays already holds its waiting sweep's fee cap at the confirmed block: a twin that landed
// before a restore, or native sent there by someone else. A top-up no sweep waits on is sent as planned.
func (w *Worker) gasAlreadyThere(ctx context.Context, network Network, execution *Execution) (bool, error) {
	cap, waiting, err := outbound.WaitingSweepCap(ctx, w.store.db, execution.Lease.WithdrawalID)
	if err != nil || !waiting {
		return false, err
	}
	var hashes []string
	if err := w.store.db.WithContext(ctx).Raw(`
		SELECT block_hash FROM chain_blocks
		 WHERE blockchain_id = ? AND status = 'canonical' AND position = evm_confirmed_position(blockchain_id)`,
		execution.BlockchainID).Scan(&hashes).Error; err != nil {
		return false, fmt.Errorf("read the confirmed block a gas top-up's deposit is read at: %w", err)
	}
	if len(hashes) != 1 {
		return false, errors.New("no confirmed block to read a gas top-up's deposit at")
	}
	observationContext, cancel := context.WithTimeout(ctx, w.observationTimeout)
	defer cancel()
	native, err := network.Node.BalanceAtCanonicalHash(observationContext,
		common.HexToAddress(execution.DestinationAddress), common.HexToHash(hashes[0]))
	if err != nil || native == nil {
		return false, cmp.Or(err, errors.New("the node returned no balance of a gas top-up's deposit"))
	}
	return native.Cmp(cap) >= 0, nil
}

// Holds, nonce and signature in one transaction, then the send under the canonical gate; never signs twice.
func (w *Worker) signAndSend(
	ctx context.Context, deadline time.Time, network Network, execution *Execution,
	signer withdrawal.TransactionSigner, estimate SignedAttemptEstimate,
) error {
	renewed, err := w.store.Renew(ctx, execution.Lease, w.leaseDuration)
	if err != nil {
		return err
	}
	execution.Lease = renewed
	prepared, err := w.store.PrepareSignedAttempt(ctx, execution.Lease, signer, estimate)
	// The reservation guard refused inside a rolled-back preparation: nothing was signed and the lease holds.
	w.waitOutScanner(ctx, deadline, func() (uuid.UUID, bool) {
		return execution.BlockchainID, errors.Is(err, ErrCanonicalCheckpointUnavailable)
	}, func() { prepared, err = w.store.PrepareSignedAttempt(ctx, execution.Lease, signer, estimate) },
		"step", "reservation", "withdrawal_id", execution.Lease.WithdrawalID)
	if err != nil {
		cleanupContext, cancel := w.persistenceContext(ctx)
		defer cancel()
		return w.handlePrepareError(cleanupContext, execution.Lease, err)
	}

	transitioned := false
	defer func() {
		if transitioned {
			return
		}
		cleanupContext, cancel := w.persistenceContext(ctx)
		defer cancel()
		_ = w.store.MarkBroadcastAmbiguous(cleanupContext, prepared, "worker_interrupted_after_signing")
	}()
	if _, err := w.store.Renew(ctx, execution.Lease, w.leaseDuration); err != nil {
		return err
	}

	broadcastContext, cancelBroadcast := context.WithTimeout(ctx, w.broadcastTimeout)
	var txHash common.Hash
	sendInvoked := false
	send := func() error {
		return w.store.WithCanonicalSendAuthorization(
			broadcastContext, prepared.canonicalSendRequest(execution.BlockchainID), func(sendContext context.Context) error {
				sendInvoked = true
				var err error
				txHash, err = network.Node.SendRawTransaction(sendContext, prepared.SignedTransactionBytes())
				return err
			},
		)
	}
	sendErr := send()
	// The send gate refused before the node was called: the same bytes wait out the drain under the same lease.
	w.waitOutScanner(ctx, deadline, func() (uuid.UUID, bool) {
		return execution.BlockchainID, !sendInvoked && errors.Is(sendErr, ErrCanonicalCheckpointUnavailable)
	}, func() { sendErr = send() }, "step", "send", "withdrawal_id", execution.Lease.WithdrawalID)
	cancelBroadcast()
	cleanupContext, cancel := w.persistenceContext(ctx)
	defer cancel()
	if sendErr != nil {
		if !sendInvoked {
			// Database admission proved the node was never called: a durable no-send deferral, not ambiguous.
			transitioned = true
			return w.store.DeferInitialBroadcast(cleanupContext, prepared, w.retryDelay, sendRefusalCode(sendErr))
		}
		// Never assume the send did not land: signed evidence and holds stay live for reconciliation.
		err = w.store.MarkBroadcastAmbiguous(cleanupContext, prepared, "rpc_send_failed")
		transitioned = err == nil
		return err
	}
	if err := w.store.AcceptBroadcast(cleanupContext, prepared, txHash.Hex()); err != nil {
		err = w.store.MarkBroadcastAmbiguous(cleanupContext, prepared, "provider_ack_persistence_unknown")
		transitioned = err == nil
		return err
	}
	transitioned = true
	return nil
}

// The deepest reorg this lane's nonce evidence must sink below.
func (w *Worker) ReorgDepth() uint64 { return w.reorgDepth }

// The networks whose payouts also hold the L1 data fee.
func (w *Worker) OPStackNetworks() map[uuid.UUID]bool {
	networks := make(map[uuid.UUID]bool)
	for id, network := range w.networks {
		if network.OPStack {
			networks[id] = true
		}
	}
	return networks
}

func (w *Worker) SettleNext(ctx context.Context) error {
	_, err := w.store.ProcessNextCanonicalWithdrawalForNetworks(ctx, w.owner, w.networkIDs)
	if errors.Is(err, ErrNoCanonicalWithdrawal) {
		return nil
	}
	return err
}

// Both every cycle: a prepared attempt's failure must not stop the unsigned recovery.
func (w *Worker) RecoverExpired(ctx context.Context) error {
	return errors.Join(w.store.RecoverExpiredPreparedAttemptForNetworks(ctx, w.owner, w.networkIDs),
		w.store.RecoverExpiredUnsignedClaimForNetworks(ctx, w.owner, w.networkIDs))
}

// The scanner's record first: it answers a case the node cannot, and one already escalated.
func (w *Worker) ReconcileNext(ctx context.Context) error {
	_, adoptErr := w.store.AdoptLandedWithdrawal(ctx, w.owner, w.leaseDuration, w.networkIDs)
	if adoptErr == nil {
		return nil
	}
	if errors.Is(adoptErr, ErrNothingLanded) {
		adoptErr = nil
	}
	// A case adoption refuses must not starve the rest of the network's reconciliation.
	return errors.Join(adoptErr, w.store.closeLandedPayoutFlags(ctx, w.owner, w.networkIDs),
		w.proveConsumedPayoutNonces(ctx), w.reconcileClaimed(ctx), w.rebroadcastEvictedPayouts(ctx),
		w.fillNonceGaps(ctx))
}

// Never rebuilds the transaction. A missing hash may only be rebroadcast byte-exact,
// and only after the account nonce proves it has not advanced past the transaction's.
func (w *Worker) reconcileClaimed(ctx context.Context) error {
	lease, err := w.store.ClaimReconciliationForNetworks(
		ctx, w.owner, w.leaseDuration, w.networkIDs,
	)
	if errors.Is(err, ErrNoReconciliationWork) || errors.Is(err, ErrReconciliationEscalated) {
		return nil
	}
	if err != nil {
		return err
	}

	network, ok := w.networks[lease.BlockchainID]
	if !ok {
		return w.retryReconciliation(ctx, lease, reconciliationEvidenceInvalidCode)
	}
	signed, sender, err := reconciliationTransaction(lease)
	if err != nil {
		return w.retryReconciliation(ctx, lease, reconciliationEvidenceInvalidCode)
	}

	observationContext, cancelObservation := context.WithTimeout(ctx, w.observationTimeout)
	observed, _, lookupErr := network.Node.TransactionByHash(
		observationContext, common.HexToHash(lease.TxHash),
	)
	if lookupErr == nil {
		cancelObservation()
		if !exactObservedReconciliationTransaction(observed, lease) {
			return w.retryReconciliation(ctx, lease, reconciliationObservedMismatchCode)
		}
		cleanupContext, cancel := w.persistenceContext(ctx)
		defer cancel()
		lease, err = w.store.RenewReconciliation(cleanupContext, lease, w.leaseDuration)
		if err != nil {
			return err
		}
		return w.store.ResolveObservedReconciliation(cleanupContext, lease)
	}
	if !errors.Is(lookupErr, ethereum.NotFound) {
		cancelObservation()
		return w.retryReconciliation(ctx, lease, reconciliationLookupFailedCode)
	}

	pendingNonce, nonceErr := network.Node.PendingNonceAt(observationContext, sender)
	if nonceErr != nil {
		cancelObservation()
		return w.retryReconciliation(ctx, lease, reconciliationNonceLookupFailedCode)
	}
	if pendingNonce > signed.Nonce() {
		cancelObservation()
		return w.retryReconciliation(ctx, lease, reconciliationNonceAdvancedCode)
	}
	head, headErr := network.Node.HeaderByNumber(observationContext, nil)
	cancelObservation()
	if headErr != nil || head == nil {
		return w.retryReconciliation(ctx, lease, reconciliationLookupFailedCode)
	}
	// Bytes no block will take are not sent; the retry is refunded, so a spike never runs the budget out.
	if head.BaseFee != nil && signed.GasFeeCap().Cmp(head.BaseFee) < 0 {
		return w.retryReconciliation(ctx, lease, reconciliationFeeBelowBaseCode)
	}

	lease, err = w.store.RenewReconciliation(ctx, lease, w.leaseDuration)
	if err != nil {
		return err
	}
	prepared, err := w.store.PrepareReconciliationRebroadcast(ctx, lease)
	if err != nil {
		return w.retryReconciliation(ctx, lease, reconciliationPrepareFailedCode)
	}
	if !prepared.SendRequired {
		return nil
	}

	transitioned := false
	defer func() {
		if transitioned {
			return
		}
		cleanupContext, cancel := w.persistenceContext(ctx)
		defer cancel()
		_ = w.store.MarkReconciliationRebroadcastAmbiguous(
			cleanupContext, prepared, w.retryDelay, reconciliationInterruptedAfterStartCode,
		)
	}()
	if _, err := w.store.RenewReconciliation(ctx, lease, w.leaseDuration); err != nil {
		return err
	}

	broadcastContext, cancelBroadcast := context.WithTimeout(ctx, w.broadcastTimeout)
	var txHash common.Hash
	sendInvoked := false
	sendErr := w.store.WithCanonicalSendAuthorization(
		broadcastContext, prepared.canonicalSendRequest(), func(sendContext context.Context) error {
			sendInvoked = true
			var err error
			txHash, err = network.Node.SendRawTransaction(
				sendContext, prepared.SignedTransactionBytes(),
			)
			return err
		},
	)
	cancelBroadcast()
	cleanupContext, cancel := w.persistenceContext(ctx)
	defer cancel()
	if sendErr != nil {
		if !sendInvoked {
			// The rebroadcast never reached the node, so the retry consumes no reconciliation attempt.
			transitioned = true
			return w.store.DeferReconciliationRebroadcast(
				cleanupContext, prepared, w.retryDelay, sendRefusalCode(sendErr), w.parkRefusedSendAfter,
			)
		}
		err = w.store.MarkReconciliationRebroadcastAmbiguous(
			cleanupContext, prepared, w.retryDelay, reconciliationSendFailedCode,
		)
		transitioned = err == nil
		return err
	}
	if err := w.store.AcceptReconciliationRebroadcast(cleanupContext, prepared, txHash.Hex()); err != nil {
		err = w.store.MarkReconciliationRebroadcastAmbiguous(
			cleanupContext, prepared, w.retryDelay, reconciliationAcceptanceUnknownCode,
		)
		transitioned = err == nil
		return err
	}
	transitioned = true
	return nil
}

// The bytes' sender is the row's: a sweep's deposit address, every other kind the treasury.
func reconciliationTransaction(lease ReconciliationLease) (*types.Transaction, common.Address, error) {
	var signed types.Transaction
	if err := signed.UnmarshalBinary(lease.SignedTransactionBytes()); err != nil ||
		signed.Hash().Hex() != lease.TxHash || signed.ChainId() == nil || signed.ChainId().Sign() <= 0 {
		return nil, common.Address{}, errors.New("invalid immutable EVM reconciliation transaction")
	}
	sender, err := types.Sender(types.LatestSignerForChainID(signed.ChainId()), &signed)
	if err != nil || !canonicalLowerAddress(lease.SenderAddress) ||
		common.HexToAddress(lease.SenderAddress) != sender {
		return nil, common.Address{}, errors.New("immutable EVM reconciliation signer mismatch")
	}
	return &signed, sender, nil
}

func exactObservedReconciliationTransaction(
	observed *types.Transaction,
	lease ReconciliationLease,
) bool {
	if observed == nil || observed.Hash().Hex() != lease.TxHash {
		return false
	}
	wire, err := observed.MarshalBinary()
	return err == nil && bytes.Equal(wire, lease.SignedTransactionBytes())
}

func (w *Worker) retryReconciliation(
	ctx context.Context,
	lease ReconciliationLease,
	code string,
) error {
	cleanupContext, cancel := w.persistenceContext(ctx)
	defer cancel()
	return w.store.RetryReconciliation(cleanupContext, lease, w.retryDelay, code)
}

func (w *Worker) estimate(
	ctx context.Context, network Network, execution *Execution, rollupFee *big.Int, nonce treasuryNonce,
) (SignedAttemptEstimate, error) {
	if network.OPStack != (rollupFee != nil) {
		return SignedAttemptEstimate{}, errors.New("EVM rollup fee does not match the network")
	}
	account := common.HexToAddress(execution.Sender())
	header, err := network.Node.HeaderByNumber(ctx, nil)
	if err != nil || header == nil || header.Number == nil || header.Number.Sign() < 0 || !header.Number.IsInt64() {
		return SignedAttemptEstimate{}, errors.New("invalid EVM head observation")
	}
	call, err := outboundCall(execution, account)
	if err != nil {
		return SignedAttemptEstimate{}, err
	}
	policy := network.Policy
	if execution.AssetStandard == models.AssetStandardEVMERC20 {
		policy = policy.ForTokenTransfer(0)
	}
	feeEstimate, err := EstimateTransferFee(
		ctx, network.Node, policy, execution.FeePolicy, call, header,
	)
	if err != nil {
		return SignedAttemptEstimate{}, err
	}
	// The total fee ceiling bounds the whole hold, so the treasury gate that assumed it still covers the send.
	if rollupFee != nil && new(big.Int).Add(feeEstimate.MaximumFeeAtomic, rollupFee).
		Cmp(network.Policy.MaximumTotalFeeAtomic) > 0 {
		return SignedAttemptEstimate{}, errors.New("EVM total fee with its L1 data fee exceeds configured ceiling")
	}
	estimate := SignedAttemptEstimate{
		ObservedPendingNonce: nonce.pending,
		SpentThrough:         nonce.spent,
		GasLimit:             feeEstimate.GasLimit,
		ProviderID:           network.Provider,
		LegacyGasPrice:       feeEstimate.LegacyGasPrice,
		MaxPriorityFeePerGas: feeEstimate.MaxPriorityFeePerGas,
		MaxFeePerGas:         feeEstimate.MaxFeePerGas,
		RollupFeeAtomic:      rollupFee,
	}
	return estimate, nil
}

func outboundCall(execution *Execution, sender common.Address) (ethereum.CallMsg, error) {
	destination, err := canonicalDestination(execution.DestinationAddress)
	if err != nil {
		return ethereum.CallMsg{}, errors.New("invalid durable EVM destination")
	}
	amount, ok := new(big.Int).SetString(execution.AmountAtomic, 10)
	if !ok || !positiveUint256Value(amount) {
		return ethereum.CallMsg{}, errors.New("invalid durable EVM amount")
	}
	switch execution.AssetStandard {
	case models.AssetStandardNative:
		return ethereum.CallMsg{From: sender, To: &destination, Value: amount}, nil
	case models.AssetStandardEVMERC20:
		if execution.AssetContract == nil {
			return ethereum.CallMsg{}, errors.New("missing durable ERC-20 contract")
		}
		contract, contractErr := canonicalContract(*execution.AssetContract)
		if contractErr != nil {
			return ethereum.CallMsg{}, errors.New("invalid durable ERC-20 contract")
		}
		return ethereum.CallMsg{
			From: sender, To: &contract, Value: new(big.Int),
			Data: erc20TransferData(destination, amount),
		}, nil
	default:
		return ethereum.CallMsg{}, fmt.Errorf("unsupported durable EVM asset standard %q", execution.AssetStandard)
	}
}

func (w *Worker) persistenceContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), outboundPersistenceTimeout)
}

func (w *Worker) handlePrepareError(ctx context.Context, lease Lease, err error) error {
	switch {
	case errors.Is(err, ErrNonceDrift):
		// The gate's nonce reading no longer holds under the lock: nothing was sent, so the next tick reads again.
		return w.store.DeferPreBroadcast(ctx, lease, w.retryDelay, "rpc_estimate_failed")
	case errors.Is(err, ErrInsufficientBalance):
		return w.store.FailPreBroadcast(ctx, lease, "insufficient_balance", "insufficient confirmed balance for the payout")
	// Back-pressure since the claim, which saw neither: the attempt is refunded.
	case errors.Is(err, ErrCanonicalCheckpointUnavailable):
		return w.store.DeferPreBroadcast(ctx, lease, w.retryDelay, checkpointUnavailableCode)
	case errors.Is(err, outbound.ErrAccountFrozen):
		return w.store.DeferPreBroadcast(ctx, lease, w.retryDelay, outbound.AccountFrozenCode)
	case errors.Is(err, ErrSweepFeeAboveCeiling):
		return w.store.DeferPreBroadcast(ctx, lease, w.retryDelay, outbound.FeeAboveLimitCode)
	case errors.Is(err, ErrSigningFailed):
		return w.store.FailPreBroadcast(ctx, lease, "signing_failed", "local transaction signing failed")
	default:
		// Transient (DB contention, lock timeout): requeue with backoff.
		return w.store.RetryPreBroadcast(ctx, lease, w.retryDelay, "prepare_failed")
	}
}

// A token whose transfer reverts fails by name at once; its retries would revert alike and spend every attempt.
func (w *Worker) failRefusedToken(ctx, cleanupContext context.Context, network Network, execution *Execution) error {
	call, err := outboundCall(execution, common.HexToAddress(execution.MainAddress))
	if err != nil {
		return w.store.RetryPreBroadcast(cleanupContext, execution.Lease, w.retryDelay, "rpc_estimate_refused")
	}
	probeContext, cancel := context.WithTimeout(ctx, w.observationTimeout)
	defer cancel()
	wait, probe := refusalAtHead(probeContext, network.Node, call, execution.AmountAtomic)
	if wait != "" {
		return w.store.DeferPreBroadcast(cleanupContext, execution.Lease, w.retryDelay, wait)
	}
	code, message, err := treasurycustody.TokenRefusal(cleanupContext, w.store.db, execution.BlockchainID,
		execution.ChainAssetID, probe != nil, execution.Lease.AcquiredAt)
	return errors.Join(err, w.store.FailPreBroadcast(cleanupContext, execution.Lease, code, message))
}

// Asked again at one canonical head, so a spend or a refill since the estimate never reads as the token's refusal: the
// code the payout waits on, or none and the treasury's own transfer's answer.
func refusalAtHead(ctx context.Context, node NodeRPC, call ethereum.CallMsg, amountAtomic string) (string, error) {
	head, err := node.HeaderByNumber(ctx, nil)
	if err != nil || head == nil {
		return "rpc_estimate_failed", nil
	}
	transfer := func(data []byte) error {
		var answer hexutil.Bytes
		return node.CallContext(ctx, &answer, "eth_call", map[string]any{
			"from": call.From, "to": call.To, "input": hexutil.Bytes(data),
		}, gethrpc.BlockNumberOrHashWithHash(head.Hash(), true))
	}
	held, err := node.ERC20BalanceAtCanonicalHash(ctx, call.From, *call.To, head.Hash())
	amount, _ := new(big.Int).SetString(amountAtomic, 10)
	switch {
	case err != nil || held == nil:
		return "rpc_estimate_failed", nil
	// The gate read the confirmed block: a treasury short at the head waits as the gate would.
	case held.Cmp(amount) < 0:
		return treasuryHeldBackCode, nil
	case !IsTokenRefusal(transfer(call.Data)):
		return "rpc_estimate_failed", nil
	}
	// The treasury's transfer to itself tells its own refusal (a blacklist, a pause) from the destination's or the amount's.
	probe := transfer(erc20TransferData(call.From, big.NewInt(1)))
	if probe != nil && !IsTokenRefusal(probe) {
		return "rpc_estimate_failed", nil
	}
	return "", probe
}

// A revert (code 3), or an assert: Ethereum USDT's SafeMath fails on INVALID, which geth answers "invalid opcode:
// INVALID" and reth -32003 "EVM error: InvalidFEOpcode". Hardhat and Ganache answer a revert -32603 "VM Exception
// while processing transaction: ...", Hardhat also "Transaction reverted without a reason string".
func IsTokenRefusal(err error) bool {
	var rpcErr gethrpc.Error
	if !errors.As(err, &rpcErr) {
		return false
	}
	message := strings.ToLower(rpcErr.Error())
	return rpcErr.ErrorCode() == 3 || strings.Contains(message, "execution reverted") ||
		strings.Contains(message, "invalid opcode") || strings.Contains(message, "invalidfeopcode") ||
		strings.Contains(message, "vm exception") || strings.Contains(message, "transaction reverted")
}
