package evmoutbound

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"fiatless/internal/chainsync/evm/live"
	"fiatless/internal/models"
	"fiatless/pkg/blockchains/ethereum/utils/withdrawal"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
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
)

// NodeRPC is the minimal outbound node capability the worker needs. It is
// satisfied by *pkg/blockchains/ethereum/utils/client.EthereumClient.
type NodeRPC interface {
	PendingNonceAt(ctx context.Context, account common.Address) (uint64, error)
	EstimateGas(ctx context.Context, call ethereum.CallMsg) (uint64, error)
	SuggestGasPrice(ctx context.Context) (*big.Int, error)
	SuggestGasTipCap(ctx context.Context) (*big.Int, error)
	HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error)
	TransactionByHash(ctx context.Context, hash common.Hash) (*types.Transaction, bool, error)
	SendRawTransaction(ctx context.Context, wire []byte) (common.Hash, error)
}

// Network binds one canonical EVM network's node and treasury signer.
type Network struct {
	Provider string
	Node     NodeRPC
	Signer   withdrawal.TransactionSigner
	Policy   NetworkPolicy
}

type WorkerConfig struct {
	Owner              string
	LeaseDuration      time.Duration
	ObservationTimeout time.Duration
	BroadcastTimeout   time.Duration
	RetryDelay         time.Duration
}

// Worker drives claimed withdrawals through prepare -> broadcast against real
// nodes. Confirmation is not polled here: the canonical scanner ingests the
// broadcast transaction and ProcessNextCanonicalWithdrawal settles it.
type Worker struct {
	store              *Store
	networks           map[uuid.UUID]Network
	networkIDs         []uuid.UUID
	owner              string
	leaseDuration      time.Duration
	observationTimeout time.Duration
	broadcastTimeout   time.Duration
	retryDelay         time.Duration
}

func NewWorker(store *Store, owner string, leaseDuration, retryDelay time.Duration, networks map[uuid.UUID]Network) (*Worker, error) {
	observationTimeout := defaultOutboundObservationTimeout
	if halfLease := leaseDuration / 2; halfLease < observationTimeout {
		observationTimeout = halfLease
	}
	return NewWorkerWithConfig(store, WorkerConfig{
		Owner: owner, LeaseDuration: leaseDuration, ObservationTimeout: observationTimeout,
		BroadcastTimeout: defaultOutboundBroadcastTimeout, RetryDelay: retryDelay,
	}, networks)
}

func NewWorkerWithConfig(store *Store, config WorkerConfig, networks map[uuid.UUID]Network) (*Worker, error) {
	config.Owner = strings.TrimSpace(config.Owner)
	if store == nil || !validReconciliationOwner(config.Owner) ||
		config.LeaseDuration <= 0 || config.ObservationTimeout <= 0 ||
		config.ObservationTimeout >= config.LeaseDuration || config.BroadcastTimeout <= 0 ||
		config.LeaseDuration <= outboundPersistenceTimeout ||
		config.BroadcastTimeout >= config.LeaseDuration-outboundPersistenceTimeout ||
		config.BroadcastTimeout >= live.ReorgFenceWaitTimeout-outboundPersistenceTimeout ||
		config.RetryDelay < 0 || len(networks) == 0 {
		return nil, errors.New("invalid EVM withdrawal worker configuration")
	}
	bound := make(map[uuid.UUID]Network, len(networks))
	networkIDs := make([]uuid.UUID, 0, len(networks))
	for id, network := range networks {
		if id == uuid.Nil || network.Node == nil || network.Signer == nil ||
			!providerIDPattern.MatchString(network.Provider) || network.Policy.Validate() != nil {
			return nil, errors.New("invalid EVM withdrawal worker network binding")
		}
		network.Policy = network.Policy.clone()
		bound[id] = network
		networkIDs = append(networkIDs, id)
	}
	return &Worker{
		store: store, networks: bound, networkIDs: networkIDs,
		owner: config.Owner, leaseDuration: config.LeaseDuration,
		observationTimeout: config.ObservationTimeout,
		broadcastTimeout:   config.BroadcastTimeout, retryDelay: config.RetryDelay,
	}, nil
}

// ProcessNext claims and drives one withdrawal one step forward. It returns nil
// when there is no ready work.
func (w *Worker) ProcessNext(ctx context.Context) error {
	execution, err := w.store.ClaimForNetworks(ctx, w.owner, w.leaseDuration, w.networkIDs)
	if errors.Is(err, ErrNoWithdrawal) {
		return nil
	}
	if err != nil {
		return err
	}

	network, ok := w.networks[execution.BlockchainID]
	if !ok {
		// ponytail: fail-closed until a per-network allowlist filters claiming.
		return w.store.FailPreBroadcast(ctx, execution.Lease, "network_not_wired", "no outbound RPC worker is wired for this network")
	}
	observationContext, cancelObservation := context.WithTimeout(ctx, w.observationTimeout)
	estimate, err := w.estimate(observationContext, network, execution)
	cancelObservation()
	if err != nil {
		// Only node reads happened; nothing durable. Requeue with backoff.
		cleanupContext, cancel := w.persistenceContext(ctx)
		defer cancel()
		return w.requeue(cleanupContext, execution.Lease, "rpc_estimate_failed")
	}
	renewed, err := w.store.Renew(ctx, execution.Lease, w.leaseDuration)
	if err != nil {
		return err
	}
	execution.Lease = renewed
	prepared, err := w.store.PrepareSignedAttempt(ctx, execution.Lease, network.Signer, estimate)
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
	sendErr := w.store.WithCanonicalSendAuthorization(
		broadcastContext, prepared.canonicalSendRequest(execution.BlockchainID), func(sendContext context.Context) error {
			sendInvoked = true
			var err error
			txHash, err = network.Node.SendRawTransaction(sendContext, prepared.SignedTransactionBytes())
			return err
		},
	)
	cancelBroadcast()
	cleanupContext, cancel := w.persistenceContext(ctx)
	defer cancel()
	if sendErr != nil {
		if !sendInvoked {
			// Database admission proved the node callback was never entered. This
			// is a durable no-send deferral, not an ambiguous RPC outcome.
			transitioned = true
			return w.store.DeferInitialBroadcast(cleanupContext, prepared, w.retryDelay)
		}
		// Never assume the send did not land: signed evidence + holds stay live
		// and reconciliation owns the ambiguous outcome.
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

// SettleNext links one broadcast withdrawal to its canonical chain transaction
// and advances confirmation. It returns nil when there is no settlement work.
func (w *Worker) SettleNext(ctx context.Context) error {
	_, err := w.store.ProcessNextCanonicalWithdrawalForNetworks(ctx, w.owner, w.networkIDs)
	if errors.Is(err, ErrNoCanonicalWithdrawal) {
		return nil
	}
	return err
}

// RecoverExpired reclaims a prepared attempt whose signing lease expired before
// broadcast, routing it to reconciliation. It is a no-op when nothing expired.
func (w *Worker) RecoverExpired(ctx context.Context) error {
	if err := w.store.RecoverExpiredPreparedAttemptForNetworks(ctx, w.owner, w.networkIDs); err != nil {
		return err
	}
	return w.store.RecoverExpiredUnsignedClaimForNetworks(ctx, w.owner, w.networkIDs)
}

// ReconcileNext resolves one ambiguous signed transaction without ever
// rebuilding it. A known hash is accepted as observed; a missing hash is
// eligible only for an exact-byte rebroadcast after the account nonce proves
// it has not advanced beyond the immutable transaction's nonce.
func (w *Worker) ReconcileNext(ctx context.Context) error {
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
	signed, sender, err := reconciliationTransaction(lease, network)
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
	cancelObservation()
	if nonceErr != nil {
		return w.retryReconciliation(ctx, lease, reconciliationNonceLookupFailedCode)
	}
	if pendingNonce > signed.Nonce() {
		return w.retryReconciliation(ctx, lease, reconciliationNonceAdvancedCode)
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
			// The exact rebroadcast never reached the node. Return the case to
			// retry without consuming its bounded reconciliation budget.
			transitioned = true
			return w.store.DeferReconciliationRebroadcast(
				cleanupContext, prepared, w.retryDelay,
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

func reconciliationTransaction(
	lease ReconciliationLease,
	network Network,
) (*types.Transaction, common.Address, error) {
	var signed types.Transaction
	if err := signed.UnmarshalBinary(lease.SignedTransactionBytes()); err != nil ||
		signed.Hash().Hex() != lease.TxHash || signed.ChainId() == nil || signed.ChainId().Sign() <= 0 {
		return nil, common.Address{}, errors.New("invalid immutable EVM reconciliation transaction")
	}
	sender, err := types.Sender(types.LatestSignerForChainID(signed.ChainId()), &signed)
	if err != nil || network.Signer.GetAddress() == nil ||
		common.HexToAddress(network.Signer.GetAddress().String()) != sender {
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

func (w *Worker) estimate(ctx context.Context, network Network, execution *Execution) (SignedAttemptEstimate, error) {
	account := common.HexToAddress(execution.MainAddress)
	header, err := network.Node.HeaderByNumber(ctx, nil)
	if err != nil || header == nil || header.Number == nil || header.Number.Sign() < 0 || !header.Number.IsInt64() {
		return SignedAttemptEstimate{}, errors.New("invalid EVM head observation")
	}
	nonce, err := network.Node.PendingNonceAt(ctx, account)
	if err != nil {
		return SignedAttemptEstimate{}, err
	}
	call, err := outboundCall(execution, account)
	if err != nil {
		return SignedAttemptEstimate{}, err
	}
	feeEstimate, err := EstimateTransferFee(
		ctx, network.Node, network.Policy, execution.FeePolicy, call, header,
	)
	if err != nil {
		return SignedAttemptEstimate{}, err
	}
	position := feeEstimate.ObservedBlockPosition
	estimate := SignedAttemptEstimate{
		ObservedPendingNonce:  nonce,
		ObservedBlockPosition: &position,
		GasLimit:              feeEstimate.GasLimit,
		ProviderID:            network.Provider,
		LegacyGasPrice:        feeEstimate.LegacyGasPrice,
		MaxPriorityFeePerGas:  feeEstimate.MaxPriorityFeePerGas,
		MaxFeePerGas:          feeEstimate.MaxFeePerGas,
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
	case errors.Is(err, ErrInsufficientBalance):
		return w.store.FailPreBroadcast(ctx, lease, "insufficient_balance", "insufficient confirmed balance for withdrawal")
	case errors.Is(err, ErrSigningFailed):
		return w.store.FailPreBroadcast(ctx, lease, "signing_failed", "local transaction signing failed")
	default:
		// Transient (DB contention, lock timeout): requeue with backoff.
		return w.requeue(ctx, lease, "prepare_failed")
	}
}

func (w *Worker) requeue(ctx context.Context, lease Lease, code string) error {
	err := w.store.RetryPreBroadcast(ctx, lease, w.retryDelay, code)
	if errors.Is(err, ErrAttemptsExhausted) {
		return w.store.FailPreBroadcast(ctx, lease, code, "withdrawal preparation attempts exhausted")
	}
	return err
}
