package evmsweep

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"

	"fiatless/internal/chainsync/evm/live"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	sweepWorkerPersistenceMargin = 5 * time.Second

	sweepReconciliationNodeIdentityCode = "reconciliation_node_identity_invalid"
	sweepReconciliationLookupFailedCode = "reconciliation_lookup_failed"
)

var (
	ErrInvalidSweepWorker     = errors.New("invalid EVM sweep worker configuration")
	ErrSweepWorkerNode        = errors.New("EVM sweep worker node request failed")
	ErrSweepWorkerNodeDrift   = errors.New("EVM sweep worker node identity drifted")
	ErrSweepWorkerHashDrift   = errors.New("EVM sweep worker provider hash drifted")
	ErrSweepWorkerUnwired     = errors.New("EVM sweep worker network is not wired")
	ErrSweepWorkerObservation = errors.New(
		"EVM sweep worker observation authority is unavailable",
	)
)

// SweepWorkerNode is the complete and deliberately small network boundary for
// the uncomposed sweep worker. Receipt and confirmation reads remain owned by
// canonical ingestion.
type SweepWorkerNode interface {
	ChainID(context.Context) (*big.Int, error)
	HeaderByNumber(context.Context, *big.Int) (*types.Header, error)
	PendingNonceAt(context.Context, common.Address) (uint64, error)
	TransactionByHash(
		context.Context,
		common.Hash,
	) (*types.Transaction, bool, error)
	SendRawTransaction(context.Context, []byte) (common.Hash, error)
}

// SweepPlanningViews are the four read-only node bindings the front half of the
// lane needs: it observes a balance, then prices the transfer that would move it.
//
// They are mandatory rather than optional. A worker holding only the back half
// claims preparation work that nothing creates, which is indistinguishable at
// runtime from a lane with nothing to sweep — the failure mode this codebase has
// shipped most often.
type SweepPlanningViews struct {
	NativeObservation NativeObservationNetwork
	ERC20Observation  ERC20ObservationNetwork
	NativePlanning    NativePlanningNetwork
	ERC20Planning     ERC20PlanningNetwork
}

// boundTo reports whether every view names the exact network the back half is
// bound to. Observing one network and pricing on another would quote a fee at
// the wrong chain's gas prices.
func (views SweepPlanningViews) boundTo(blockchainID uuid.UUID, chainID int64, provider string) bool {
	return views.NativeObservation.blockchainID == blockchainID &&
		views.NativeObservation.chainID == chainID &&
		views.NativeObservation.provider == provider &&
		views.NativeObservation.node != nil &&
		views.ERC20Observation.blockchainID == blockchainID &&
		views.ERC20Observation.chainID == chainID &&
		views.ERC20Observation.provider == provider &&
		views.ERC20Observation.node != nil &&
		views.NativePlanning.blockchainID == blockchainID &&
		views.NativePlanning.chainID == chainID &&
		views.NativePlanning.provider == provider &&
		views.NativePlanning.node != nil &&
		views.ERC20Planning.blockchainID == blockchainID &&
		views.ERC20Planning.chainID == chainID &&
		views.ERC20Planning.provider == provider &&
		views.ERC20Planning.node != nil &&
		validNativeReservationNetwork(views.NativePlanning) &&
		validERC20ReservationNetwork(views.ERC20Planning)
}

// SweepWorkerNetwork binds one database network identity to one exact EIP-155
// identity, provider label, and node. Its fields are private so callers cannot
// mutate identity independently after construction.
type SweepWorkerNetwork struct {
	blockchainID uuid.UUID
	chainID      int64
	providerID   string
	node         SweepWorkerNode
	views        SweepPlanningViews
}

func NewSweepWorkerNetwork(
	blockchainID uuid.UUID,
	chainID int64,
	providerID string,
	node SweepWorkerNode,
	views SweepPlanningViews,
) (SweepWorkerNetwork, error) {
	providerID = strings.TrimSpace(providerID)
	if blockchainID == uuid.Nil || chainID <= 0 ||
		!validObservationProvider(providerID) || nilInterface(node) ||
		!views.boundTo(blockchainID, chainID, providerID) {
		return SweepWorkerNetwork{}, ErrInvalidSweepWorker
	}
	return SweepWorkerNetwork{
		blockchainID: blockchainID,
		chainID:      chainID,
		providerID:   providerID,
		node:         node,
		views:        views,
	}, nil
}

func (network SweepWorkerNetwork) String() string {
	return fmt.Sprintf(
		"SweepWorkerNetwork{blockchain=%s chain_id=%d provider=%s node=[REDACTED]}",
		network.blockchainID,
		network.chainID,
		network.providerID,
	)
}

func (network SweepWorkerNetwork) GoString() string {
	return network.String()
}

func (network SweepWorkerNetwork) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		BlockchainID uuid.UUID `json:"blockchain_id"`
		ChainID      int64     `json:"chain_id"`
		ProviderID   string    `json:"provider_id"`
		Node         string    `json:"node"`
	}{
		BlockchainID: network.blockchainID,
		ChainID:      network.chainID,
		ProviderID:   network.providerID,
		Node:         "[REDACTED]",
	})
}

// PendingNonceObservationAuthority is advisory, secret-free database evidence
// used to scope the node reads immediately before signed preparation.
// PrepareSignedAttempt re-locks and revalidates every field after these locks
// are released, so checkpoint or reference drift can only reject signing.
type PendingNonceObservationAuthority struct {
	BlockchainID           uuid.UUID
	EIP155ChainID          int64
	SourceAddress          string
	CheckpointID           uuid.UUID
	CheckpointVersion      int64
	ReferenceBlockID       uuid.UUID
	ReferenceBlockPosition int64
	ReferenceBlockHash     string
	ObservedAt             time.Time
}

// ObservationAuthorityForLease reads the exact current checkpoint/reference
// scope for a live preparation lease. It performs no state transition and
// deliberately releases its shared locks before the caller performs RPC.
func (s *ExecutionStore) ObservationAuthorityForLease(
	ctx context.Context,
	lease PreparationLease,
) (PendingNonceObservationAuthority, error) {
	if s == nil || s.db == nil || ctx == nil || !validPreparationLease(lease) {
		return PendingNonceObservationAuthority{}, ErrSweepWorkerObservation
	}

	var authority PendingNonceObservationAuthority
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		session, err := lockNativeObservationSession(tx, lease.SessionID, false)
		if err != nil {
			return err
		}
		if session.SessionID != lease.SessionID ||
			session.ProjectID != lease.ProjectID ||
			session.BlockchainID != lease.BlockchainID ||
			session.ChainAssetID != lease.ChainAssetID {
			return ErrExecutionLeaseLost
		}

		var row struct {
			ItemID         uuid.UUID `gorm:"column:item_id"`
			ExecutionID    uuid.UUID `gorm:"column:execution_id"`
			Namespace      string    `gorm:"column:namespace"`
			Reference      string    `gorm:"column:reference"`
			SourceAddress  string    `gorm:"column:source_address"`
			PlanGeneration int64     `gorm:"column:plan_generation"`
		}
		native := lease.PlanLegID == uuid.Nil
		result := tx.Raw(`
			SELECT item.id AS item_id,
			       execution.id AS execution_id,
			       runtime.namespace, runtime.reference,
			       execution.source_address,
			       execution.plan_generation
			  FROM evm_sweep_items AS item
			  JOIN evm_sweep_leg_executions AS execution
			    ON execution.evm_sweep_item_id = item.id
			   AND execution.session_id = item.session_id
			   AND execution.project_id = item.project_id
			   AND execution.blockchain_id = item.blockchain_id
			   AND execution.chain_asset_id = item.chain_asset_id
			  JOIN chain_runtime_identities AS runtime
			    ON runtime.blockchain_id = item.blockchain_id
			 WHERE item.id = ?
			   AND item.session_id = ?
			   AND item.project_id = ?
			   AND item.blockchain_id = ?
			   AND item.chain_asset_id = ?
			   AND item.status = 'reserved'
			   AND execution.id = ?
			   AND execution.plan_generation = ?
			   AND execution.leg_ordinal = ?
			   AND execution.source_address = ?
			   AND execution.status = 'signing'
			   AND execution.lease_owner = ?
			   AND execution.lease_fencing_token = ?
			   AND execution.lease_expires_at > clock_timestamp()
			   AND runtime.activated_at <= clock_timestamp()
			   AND (
			       (? AND execution.native_plan_id = ?
			          AND execution.erc20_plan_id IS NULL
			          AND execution.erc20_plan_leg_id IS NULL)
			       OR
			       (NOT ? AND execution.native_plan_id IS NULL
			          AND execution.erc20_plan_id = ?
			          AND execution.erc20_plan_leg_id = ?)
			   )
			 FOR SHARE OF item, execution, runtime
		`,
			lease.ItemID,
			lease.SessionID,
			lease.ProjectID,
			lease.BlockchainID,
			lease.ChainAssetID,
			lease.ExecutionID,
			lease.PlanGeneration,
			lease.LegOrdinal,
			lease.SourceAddress,
			lease.Owner,
			lease.FencingToken,
			native,
			lease.PlanID,
			native,
			lease.PlanID,
			lease.PlanLegID,
		).Scan(&row)
		if result.Error != nil {
			return fmt.Errorf("read EVM sweep observation authority: %w", result.Error)
		}
		if result.RowsAffected != 1 ||
			row.ItemID != lease.ItemID ||
			row.ExecutionID != lease.ExecutionID ||
			row.SourceAddress != lease.SourceAddress ||
			row.PlanGeneration != lease.PlanGeneration {
			return ErrExecutionLeaseLost
		}
		// The family check moved out of the join for a reason: as a join
		// predicate a foreign-family network produced zero rows and this
		// returned ErrExecutionLeaseLost -- reporting a lost lease for a
		// perfectly healthy lease on an unsupported chain, which is a
		// diagnosis that sends the reader to the wrong code entirely.
		profile, err := profileFor(row.Namespace)
		if err != nil {
			return err
		}
		if !matchesPOSIX(profile.ReferencePattern, row.Reference) {
			return fmt.Errorf(
				"%w: runtime reference %q is not a %s reference",
				ErrPolicyDrift, row.Reference, profile.Namespace,
			)
		}

		reference, block, err := lockNativeObservationReference(tx, session)
		if err != nil {
			return err
		}
		observedAt, err := loadPlanningDatabaseTime(tx)
		if err != nil {
			return err
		}
		// Zero off EIP-155, which is what the schema stores there since
		// migration 34 made eip155_chain_id nullable and paired it with the
		// runtime namespace by trigger.
		eip155ChainID, err := profile.chainIDFrom(row.Reference)
		if err != nil {
			return err
		}
		authority = PendingNonceObservationAuthority{
			BlockchainID:           lease.BlockchainID,
			EIP155ChainID:          eip155ChainID,
			SourceAddress:          row.SourceAddress,
			CheckpointID:           reference.CheckpointID,
			CheckpointVersion:      reference.CheckpointVersion,
			ReferenceBlockID:       block.ID,
			ReferenceBlockPosition: block.Position,
			ReferenceBlockHash:     strings.ToLower(block.BlockHash),
			ObservedAt:             observedAt.UTC(),
		}
		return nil
	})
	if err != nil {
		normalized := normalizeExecutionError(err)
		if errors.Is(normalized, ErrExecutionConflict) &&
			!errors.Is(err, ErrExecutionConflict) {
			return PendingNonceObservationAuthority{}, ErrSweepWorkerObservation
		}
		return PendingNonceObservationAuthority{}, normalized
	}
	if !validPendingNonceObservationAuthority(authority, lease) {
		return PendingNonceObservationAuthority{}, ErrSweepWorkerObservation
	}
	return authority, nil
}

type sweepWorkerStore interface {
	ClaimPreparation(
		context.Context,
		string,
		time.Duration,
		[]uuid.UUID,
	) (*PreparationLease, error)
	ObservationAuthorityForLease(
		context.Context,
		PreparationLease,
	) (PendingNonceObservationAuthority, error)
	PrepareSignedAttempt(
		context.Context,
		PreparationLease,
		PendingNonceObservation,
	) (*PreparedSweepAttempt, error)
	BroadcastInitial(
		context.Context,
		PreparedSweepAttempt,
		time.Duration,
		time.Duration,
		InitialBroadcastCallback,
	) error
	RecoverExpiredInitialBroadcastForNetworks(
		context.Context,
		string,
		[]uuid.UUID,
	) error
	SettleNextCanonicalSweep(
		context.Context,
		string,
		[]uuid.UUID,
	) (SweepSettlementResult, error)
	ClaimSweepReconciliation(
		context.Context,
		string,
		time.Duration,
		[]uuid.UUID,
	) (*SweepReconciliationLease, error)
	RetrySweepReconciliation(
		context.Context,
		SweepReconciliationLease,
		time.Duration,
		string,
	) (SweepReconciliationOutcome, error)
	ApplySweepReconciliationObservation(
		context.Context,
		SweepReconciliationLease,
		SweepReconciliationObservation,
		time.Duration,
	) (SweepReconciliationOutcome, *SweepRebroadcastAuthorization, error)
	RebroadcastSweepReconciliation(
		context.Context,
		SweepRebroadcastAuthorization,
		time.Duration,
		time.Duration,
		time.Duration,
		SweepPendingNonceCallback,
		SweepRawSendCallback,
	) (SweepReconciliationOutcome, error)
}

var _ sweepWorkerStore = (*ExecutionStore)(nil)

type SweepWorkerConfig struct {
	Owner              string
	LeaseDuration      time.Duration
	ObservationTimeout time.Duration
	BroadcastTimeout   time.Duration
	RetryDelay         time.Duration
	// PlanningPageSize bounds how many deposit wallets one planning tick enrols.
	PlanningPageSize int
}

// SweepWorker drives one or more EVM networks through the whole sweep lane:
// opening sessions, enrolling wallets, observing balances, planning and holding
// the fee, then preparation, exact-byte broadcast, crash recovery, canonical
// settlement and reconciliation.
type SweepWorker struct {
	store              sweepWorkerStore
	planning           *Store
	networks           map[uuid.UUID]SweepWorkerNetwork
	networkIDs         []uuid.UUID
	owner              string
	leaseDuration      time.Duration
	observationTimeout time.Duration
	broadcastTimeout   time.Duration
	retryDelay         time.Duration
	planningPageSize   int
}

func NewSweepWorker(
	store sweepWorkerStore,
	planning *Store,
	config SweepWorkerConfig,
	networks []SweepWorkerNetwork,
) (*SweepWorker, error) {
	config.Owner = strings.TrimSpace(config.Owner)
	if nilInterface(store) || planning == nil || planning.db == nil ||
		!validSweepReconciliationOwner(config.Owner) ||
		config.LeaseDuration.Microseconds() <= 0 ||
		config.LeaseDuration > maxExecutionLeaseDuration ||
		config.LeaseDuration <= sweepWorkerPersistenceMargin ||
		config.ObservationTimeout.Microseconds() <= 0 ||
		config.BroadcastTimeout.Microseconds() <= 0 ||
		config.ObservationTimeout >= config.LeaseDuration-sweepWorkerPersistenceMargin ||
		config.BroadcastTimeout >= config.LeaseDuration-sweepWorkerPersistenceMargin ||
		config.BroadcastTimeout >= live.ReorgFenceWaitTimeout-sweepWorkerPersistenceMargin ||
		!validSweepReconciliationRetryDelay(config.RetryDelay) ||
		config.PlanningPageSize <= 0 || config.PlanningPageSize > maxPlanningPageSize ||
		len(networks) == 0 {
		return nil, ErrInvalidSweepWorker
	}

	bound := make(map[uuid.UUID]SweepWorkerNetwork, len(networks))
	networkIDs := make([]uuid.UUID, 0, len(networks))
	for _, network := range networks {
		if network.blockchainID == uuid.Nil || network.chainID <= 0 ||
			!validObservationProvider(network.providerID) ||
			nilInterface(network.node) ||
			!network.views.boundTo(
				network.blockchainID, network.chainID, network.providerID) {
			return nil, ErrInvalidSweepWorker
		}
		if _, duplicate := bound[network.blockchainID]; duplicate {
			return nil, ErrInvalidSweepWorker
		}
		bound[network.blockchainID] = network
		networkIDs = append(networkIDs, network.blockchainID)
	}
	sort.Slice(networkIDs, func(left, right int) bool {
		return networkIDs[left].String() < networkIDs[right].String()
	})
	return &SweepWorker{
		store:              store,
		planning:           planning,
		networks:           bound,
		networkIDs:         networkIDs,
		owner:              config.Owner,
		leaseDuration:      config.LeaseDuration,
		observationTimeout: config.ObservationTimeout,
		broadcastTimeout:   config.BroadcastTimeout,
		retryDelay:         config.RetryDelay,
		planningPageSize:   config.PlanningPageSize,
	}, nil
}

func (w SweepWorker) String() string {
	return "<EVM sweep worker>"
}

func (w SweepWorker) GoString() string {
	return w.String()
}

func (w SweepWorker) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Type     string `json:"type"`
		Redacted bool   `json:"redacted"`
	}{
		Type:     "EVMSweepWorker",
		Redacted: true,
	})
}

// ProcessNext prepares and broadcasts one exact signed sweep transaction. It
// returns nil when no eligible work exists.
func (w *SweepWorker) ProcessNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSweepWorker
	}
	lease, err := w.store.ClaimPreparation(
		ctx,
		w.owner,
		w.leaseDuration,
		w.networkIDs,
	)
	if errors.Is(err, ErrNoPreparation) ||
		errors.Is(err, ErrDependentTopUpDeferred) {
		return nil
	}
	if err != nil {
		return err
	}
	if lease == nil || !validPreparationLease(*lease) {
		return ErrExecutionConflict
	}
	network, ok := w.networks[lease.BlockchainID]
	if !ok {
		return ErrSweepWorkerUnwired
	}
	if err := w.reobserveDependentTokenLeg(ctx, network, *lease); err != nil {
		return err
	}

	authority, err := w.store.ObservationAuthorityForLease(ctx, *lease)
	if err != nil {
		return err
	}
	observationContext, cancelObservation := context.WithTimeout(
		ctx,
		w.observationTimeout,
	)
	observation, err := observeSweepPendingNonce(
		observationContext,
		network,
		*lease,
		authority,
	)
	cancelObservation()
	if err != nil {
		return err
	}
	prepared, err := w.store.PrepareSignedAttempt(ctx, *lease, observation)
	if err != nil {
		return err
	}
	if prepared == nil {
		return ErrExecutionConflict
	}

	broadcastContext, cancelBroadcast := context.WithTimeout(
		context.WithoutCancel(ctx),
		w.leaseDuration,
	)
	defer cancelBroadcast()
	return w.store.BroadcastInitial(
		broadcastContext,
		*prepared,
		w.leaseDuration,
		w.broadcastTimeout,
		func(
			sendContext context.Context,
			signedTransactionBytes []byte,
		) (string, error) {
			providerHash, err := network.node.SendRawTransaction(
				sendContext,
				bytes.Clone(signedTransactionBytes),
			)
			if err != nil {
				return "", &SweepWorkerNodeError{cause: err}
			}
			canonicalHash := strings.ToLower(providerHash.Hex())
			if canonicalHash != prepared.TxHash {
				return "", ErrSweepWorkerHashDrift
			}
			return canonicalHash, nil
		},
	)
}

// reobserveDependentTokenLeg reads the source wallet's balances again before the
// second leg of a two-leg ERC-20 sweep is signed, and does nothing for any other
// leg.
//
// The gas top-up this leg depends on has confirmed, which means minutes have
// passed since the plan was made and the wallet's native balance has changed on
// purpose. validateDependentTokenLegEvidence refuses to sign without an
// observation newer than the plan's, so without this call the token leg is never
// preparable and the treasury's gas sits in a customer wallet with the fee hold
// pinned open. That failure is silent — an unpreparable leg reads as an ordinary
// claim conflict — which is why the re-observation happens here, on the only
// path that reaches signing, rather than in a separate loop that could be
// composed out.
func (w *SweepWorker) reobserveDependentTokenLeg(
	ctx context.Context,
	network SweepWorkerNetwork,
	lease PreparationLease,
) error {
	if lease.Kind != "token_transfer" || lease.LegOrdinal == 0 {
		return nil
	}
	observationContext, cancel := context.WithTimeout(ctx, w.observationTimeout)
	defer cancel()
	observation, _, err := w.planning.ObserveERC20Balances(
		observationContext, lease.ItemID, network.views.ERC20Observation,
	)
	if err != nil {
		return err
	}
	if observation.ID == uuid.Nil {
		return ErrERC20ObservationNode
	}
	return nil
}

// RecoverExpired routes one expired crash-after-prepare attempt into durable
// reconciliation. Unsigned leases remain safely reclaimable by ClaimPreparation.
func (w *SweepWorker) RecoverExpired(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSweepWorker
	}
	return w.store.RecoverExpiredInitialBroadcastForNetworks(
		ctx,
		w.owner,
		w.networkIDs,
	)
}

// SettleNext links one broadcast sweep to its canonical transaction and, once
// the shared confirmation runtime has confirmed it and canonical ingestion has
// posted the exact network fee, consumes the fee hold and closes the leg. It
// makes no node request and returns nil when there is no settlement work.
func (w *SweepWorker) SettleNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSweepWorker
	}
	_, err := w.store.SettleNextCanonicalSweep(ctx, w.owner, w.networkIDs)
	if errors.Is(err, ErrNoSweepSettlement) {
		return nil
	}
	return err
}

// ReconcileNext resolves one ambiguous exact signed transaction. Only an
// explicit ethereum.NotFound result may reach the pending-nonce callback, and
// only an exact nonce may reach the exact-byte raw-send callback.
func (w *SweepWorker) ReconcileNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSweepWorker
	}
	lease, err := w.store.ClaimSweepReconciliation(
		ctx,
		w.owner,
		w.leaseDuration,
		w.networkIDs,
	)
	if errors.Is(err, ErrNoSweepReconciliation) ||
		errors.Is(err, ErrSweepReconciliationEscalated) {
		return nil
	}
	if err != nil {
		return err
	}
	if lease == nil || !validSweepReconciliationLease(*lease) {
		return ErrSweepReconciliationConflict
	}
	network, ok := w.networks[lease.BlockchainID]
	if !ok {
		return w.retryReconciliation(
			ctx,
			*lease,
			sweepReconciliationNodeIdentityCode,
		)
	}

	observationContext, cancelObservation := context.WithTimeout(
		ctx,
		w.observationTimeout,
	)
	// Every observation failure below ends the same way: stop the node call,
	// then persist a retry against the unchanged lease. Spelling that out six
	// times invites one of them to forget the cancel.
	retryAfterObservation := func(code string) error {
		cancelObservation()
		return w.retryReconciliation(ctx, *lease, code)
	}
	if err := verifySweepWorkerChainID(observationContext, network); err != nil {
		return retryAfterObservation(sweepReconciliationNodeIdentityCode)
	}
	observed, _, lookupErr := network.node.TransactionByHash(
		observationContext,
		common.HexToHash(lease.TxHash),
	)
	var observation SweepReconciliationObservation
	switch {
	case lookupErr == nil && observed != nil:
		wire, marshalErr := observed.MarshalBinary()
		if marshalErr != nil {
			return retryAfterObservation(sweepReconciliationLookupFailedCode)
		}
		observation, err = NewFoundSweepReconciliationObservation(
			network.providerID,
			strings.ToLower(observed.Hash().Hex()),
			wire,
		)
		if err != nil {
			return retryAfterObservation(sweepReconciliationLookupFailedCode)
		}
	case errors.Is(lookupErr, ethereum.NotFound):
		pendingNonce, pendingErr := network.node.PendingNonceAt(
			observationContext,
			common.HexToAddress(lease.SourceAddress),
		)
		if pendingErr != nil {
			return retryAfterObservation(sweepReconciliationLookupFailedCode)
		}
		observation, err = NewNotFoundSweepReconciliationObservation(
			network.providerID,
			pendingNonce,
		)
		if err != nil {
			return retryAfterObservation(sweepReconciliationLookupFailedCode)
		}
	default:
		return retryAfterObservation(sweepReconciliationLookupFailedCode)
	}
	cancelObservation()

	transitionContext, cancelTransition := w.persistenceContext(ctx)
	_, authorization, err := w.store.ApplySweepReconciliationObservation(
		transitionContext,
		*lease,
		observation,
		w.retryDelay,
	)
	cancelTransition()
	if err != nil || authorization == nil {
		if errors.Is(err, ErrSweepReconciliationEscalated) {
			return nil
		}
		return err
	}

	broadcastContext, cancelBroadcast := context.WithTimeout(
		context.WithoutCancel(ctx),
		w.leaseDuration,
	)
	defer cancelBroadcast()
	_, err = w.store.RebroadcastSweepReconciliation(
		broadcastContext,
		*authorization,
		w.leaseDuration,
		w.broadcastTimeout,
		w.retryDelay,
		func(
			callbackContext context.Context,
			blockchainID uuid.UUID,
			sourceAddress string,
		) (uint64, error) {
			if blockchainID != network.blockchainID ||
				sourceAddress != authorization.SourceAddress {
				return 0, ErrSweepWorkerNodeDrift
			}
			if err := verifySweepWorkerChainID(callbackContext, network); err != nil {
				return 0, err
			}
			return network.node.PendingNonceAt(
				callbackContext,
				common.HexToAddress(sourceAddress),
			)
		},
		func(
			callbackContext context.Context,
			request SweepRebroadcastRequest,
		) (string, error) {
			if request.BlockchainID != network.blockchainID ||
				request.SourceAddress != authorization.SourceAddress ||
				request.Nonce != authorization.Nonce ||
				request.TxHash != authorization.TxHash {
				return "", ErrSweepWorkerNodeDrift
			}
			providerHash, err := network.node.SendRawTransaction(
				callbackContext,
				bytes.Clone(request.SignedTransactionBytes()),
			)
			if err != nil {
				return "", &SweepWorkerNodeError{cause: err}
			}
			canonicalHash := strings.ToLower(providerHash.Hex())
			if canonicalHash != request.TxHash {
				return "", ErrSweepWorkerHashDrift
			}
			return canonicalHash, nil
		},
	)
	if errors.Is(err, ErrSweepReconciliationEscalated) {
		return nil
	}
	return err
}

// SweepWorkerNodeError keeps provider and transport detail out of ordinary
// logs while retaining errors.Is/errors.As for deliberate local handling.
type SweepWorkerNodeError struct {
	cause error
}

func (e *SweepWorkerNodeError) Error() string {
	return ErrSweepWorkerNode.Error()
}

func (e *SweepWorkerNodeError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *SweepWorkerNodeError) String() string {
	return e.Error()
}

func (e *SweepWorkerNodeError) GoString() string {
	return e.Error()
}

func (e *SweepWorkerNodeError) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Error    string `json:"error"`
		Redacted bool   `json:"redacted"`
	}{
		Error:    e.Error(),
		Redacted: true,
	})
}

func observeSweepPendingNonce(
	ctx context.Context,
	network SweepWorkerNetwork,
	lease PreparationLease,
	authority PendingNonceObservationAuthority,
) (PendingNonceObservation, error) {
	if ctx == nil ||
		network.blockchainID != lease.BlockchainID ||
		network.blockchainID != authority.BlockchainID ||
		network.chainID != authority.EIP155ChainID ||
		!validPendingNonceObservationAuthority(authority, lease) {
		return PendingNonceObservation{}, ErrSweepWorkerNodeDrift
	}
	if err := verifySweepWorkerChainID(ctx, network); err != nil {
		return PendingNonceObservation{}, err
	}
	head, err := network.node.HeaderByNumber(ctx, nil)
	if err != nil {
		return PendingNonceObservation{}, &SweepWorkerNodeError{cause: err}
	}
	if head == nil || head.Number == nil || head.Number.Sign() < 0 ||
		!head.Number.IsInt64() ||
		head.Number.Int64() < authority.ReferenceBlockPosition {
		return PendingNonceObservation{}, ErrSweepWorkerNodeDrift
	}
	reference, err := network.node.HeaderByNumber(
		ctx,
		big.NewInt(authority.ReferenceBlockPosition),
	)
	if err != nil {
		return PendingNonceObservation{}, &SweepWorkerNodeError{cause: err}
	}
	if reference == nil || reference.Number == nil ||
		!reference.Number.IsInt64() ||
		reference.Number.Int64() != authority.ReferenceBlockPosition ||
		strings.ToLower(reference.Hash().Hex()) != authority.ReferenceBlockHash {
		return PendingNonceObservation{}, ErrSweepWorkerNodeDrift
	}
	pendingNonce, err := network.node.PendingNonceAt(
		ctx,
		common.HexToAddress(authority.SourceAddress),
	)
	if err != nil {
		return PendingNonceObservation{}, &SweepWorkerNodeError{cause: err}
	}
	// Zero, not nil, on a chain without a base fee: there is nothing to move
	// past. Nil is reserved for "not observed", which refuses to sign.
	headBaseFee := new(big.Int)
	if head.BaseFee != nil {
		headBaseFee.Set(head.BaseFee)
	}
	return PendingNonceObservation{
		PendingNonce:           pendingNonce,
		HeadBaseFeeAtomic:      headBaseFee,
		BlockchainID:           authority.BlockchainID,
		EIP155ChainID:          authority.EIP155ChainID,
		SourceAddress:          authority.SourceAddress,
		CheckpointID:           authority.CheckpointID,
		CheckpointVersion:      authority.CheckpointVersion,
		ReferenceBlockID:       authority.ReferenceBlockID,
		ReferenceBlockPosition: authority.ReferenceBlockPosition,
		ReferenceBlockHash:     authority.ReferenceBlockHash,
		ObservedAt:             authority.ObservedAt,
		ProviderID:             network.providerID,
	}, nil
}

func verifySweepWorkerChainID(
	ctx context.Context,
	network SweepWorkerNetwork,
) error {
	chainID, err := network.node.ChainID(ctx)
	if err != nil {
		return &SweepWorkerNodeError{cause: err}
	}
	if chainID == nil || !chainID.IsInt64() ||
		chainID.Int64() != network.chainID {
		return ErrSweepWorkerNodeDrift
	}
	return nil
}

func validPendingNonceObservationAuthority(
	authority PendingNonceObservationAuthority,
	lease PreparationLease,
) bool {
	return validPreparationLease(lease) &&
		authority.BlockchainID == lease.BlockchainID &&
		authority.EIP155ChainID > 0 &&
		authority.SourceAddress == lease.SourceAddress &&
		canonicalLowerSweepAddress(authority.SourceAddress) &&
		authority.CheckpointID != uuid.Nil &&
		authority.CheckpointVersion > 0 &&
		authority.ReferenceBlockID != uuid.Nil &&
		authority.ReferenceBlockPosition >= 0 &&
		common.IsHexHash(authority.ReferenceBlockHash) &&
		common.HexToHash(authority.ReferenceBlockHash) != (common.Hash{}) &&
		authority.ReferenceBlockHash ==
			strings.ToLower(common.HexToHash(authority.ReferenceBlockHash).Hex()) &&
		!authority.ObservedAt.IsZero() &&
		!authority.ObservedAt.Before(lease.AcquiredAt)
}

func (w *SweepWorker) retryReconciliation(
	ctx context.Context,
	lease SweepReconciliationLease,
	code string,
) error {
	transitionContext, cancel := w.persistenceContext(ctx)
	defer cancel()
	_, err := w.store.RetrySweepReconciliation(
		transitionContext,
		lease,
		w.retryDelay,
		code,
	)
	if errors.Is(err, ErrSweepReconciliationEscalated) {
		return nil
	}
	return err
}

func (w *SweepWorker) persistenceContext(
	ctx context.Context,
) (context.Context, context.CancelFunc) {
	return context.WithTimeout(
		context.WithoutCancel(ctx),
		sweepWorkerPersistenceMargin,
	)
}
