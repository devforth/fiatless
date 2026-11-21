package evmsweep

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sort"
	"strings"
	"sync"
	"time"

	"fiatless/internal/applog"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/evmoutbound"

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

// Receipt and confirmation reads stay with canonical ingestion, never here.
type SweepWorkerNode interface {
	ChainID(context.Context) (*big.Int, error)
	HeaderByNumber(context.Context, *big.Int) (*types.Header, error)
	PendingNonceAt(context.Context, common.Address) (uint64, error)
	TransactionByHash(
		context.Context,
		common.Hash,
	) (*types.Transaction, bool, error)
	SendRawTransaction(context.Context, []byte) (common.Hash, error)
	// The nonce at a canonical block, by hash: an evicted leg is told from a spent nonce only there.
	CallContext(ctx context.Context, result any, method string, args ...any) error
}

// Every send of the lane goes through it, so every nonce-too-low refusal is observed.
type observedSweepNode struct {
	SweepWorkerNode
	episodes     *evmoutbound.NonceTooLowEpisodes
	blockchainID uuid.UUID
}

func (n observedSweepNode) SendRawTransaction(ctx context.Context, wire []byte) (common.Hash, error) {
	hash, err := n.SweepWorkerNode.SendRawTransaction(ctx, wire)
	n.episodes.Observe(n.blockchainID, wire, err)
	return hash, err
}

// Mandatory: without the front half the worker claims work nothing creates, which looks like an idle lane.
type SweepPlanningViews struct {
	NativeObservation NativeObservationNetwork
	ERC20Observation  ERC20ObservationNetwork
	NativePlanning    NativePlanningNetwork
	ERC20Planning     ERC20PlanningNetwork
}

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
		views.NativePlanning.opStack == views.ERC20Planning.opStack &&
		validNativeReservationNetwork(views.NativePlanning) &&
		validERC20ReservationNetwork(views.ERC20Planning)
}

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

// Advisory: PrepareSignedAttempt re-locks and revalidates every field, so drift can only reject signing.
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

// Releases its shared locks before the caller's node calls.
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
			   AND execution.blockchain_id = item.blockchain_id
			   AND execution.chain_asset_id = item.chain_asset_id
			  JOIN chain_runtime_identities AS runtime
			    ON runtime.blockchain_id = item.blockchain_id
			 WHERE item.id = ?
			   AND item.session_id = ?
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
		// Checked after the join, not in it: as a predicate a foreign family would read as a lost lease.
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
	ReleaseUnsignedPlan(context.Context, PreparationLease) error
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
	AdoptLandedSweep(
		context.Context,
		string,
		time.Duration,
		[]uuid.UUID,
	) (uuid.UUID, error)
	broadcastLegsNotLanded(
		context.Context,
		[]uuid.UUID,
		time.Duration,
	) ([]broadcastLegCheck, error)
	escalatedLegsNotLanded(context.Context, []uuid.UUID) ([]broadcastLegCheck, error)
	consumedLegCandidates(context.Context, []uuid.UUID) ([]consumedLegCheck, error)
	releaseConsumedLeg(context.Context, consumedLegCheck, uint64, string, string) error
	flagLeg(context.Context, broadcastLegCheck, string, string) error
	closeLandedLegFlags(context.Context, string, []uuid.UUID) error
	checkOwnNonces(context.Context, uuid.UUID, string, int64, uint64) error
}

var _ sweepWorkerStore = (*ExecutionStore)(nil)

type SweepWorkerConfig struct {
	Owner              string
	LeaseDuration      time.Duration
	ObservationTimeout time.Duration
	BroadcastTimeout   time.Duration
	RetryDelay         time.Duration
	PlanningPageSize   int
	// The most pages a planning claim takes; 0 pages on for half its lease or run.
	PlanningPagesPerClaim int
	// The deepest reorg the networks' scanner follows (the runtime's MaxReorgDepth); 0 adopts no nonce the gateway did
	// not allocate: a treasury's then waits for a payout to adopt it.
	ReorgDepth uint64
}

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
	planningPages      int
	// reobserveLeg, a field only so the worker's unit tests run without a database.
	reobserve func(context.Context, SweepWorkerNetwork, PreparationLease) error
	// Networks whose top-up check at the confirmed block went unread, warned once until it reads again.
	unreadConfirmed *sync.Map
	// Tokens whose treasury probe at a plan's block went unanswered, warned once until it answers.
	unansweredProbes *sync.Map
	reorgDepth       uint64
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
		config.BroadcastTimeout >= scan.ReorgFenceWaitTimeout-sweepWorkerPersistenceMargin ||
		!validSweepReconciliationRetryDelay(config.RetryDelay) ||
		config.PlanningPageSize <= 0 || config.PlanningPageSize > maxPlanningPageSize ||
		config.PlanningPagesPerClaim < 0 || config.ReorgDepth > math.MaxInt64 || len(networks) == 0 {
		return nil, ErrInvalidSweepWorker
	}

	bound := make(map[uuid.UUID]SweepWorkerNetwork, len(networks))
	networkIDs := make([]uuid.UUID, 0, len(networks))
	episodes := new(evmoutbound.NonceTooLowEpisodes)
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
		network.node = observedSweepNode{SweepWorkerNode: network.node, episodes: episodes,
			blockchainID: network.blockchainID}
		bound[network.blockchainID] = network
		networkIDs = append(networkIDs, network.blockchainID)
	}
	sort.Slice(networkIDs, func(left, right int) bool {
		return networkIDs[left].String() < networkIDs[right].String()
	})
	worker := &SweepWorker{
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
		planningPages:      config.PlanningPagesPerClaim,
		unreadConfirmed:    new(sync.Map),
		unansweredProbes:   new(sync.Map),
		reorgDepth:         config.ReorgDepth,
	}
	worker.reobserve = worker.reobserveLeg
	return worker, nil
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

// The deepest reorg a top-up's treasury nonce proof must sink below; 0 adopts none.
func (w *SweepWorker) ReorgDepth() uint64 { return w.reorgDepth }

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
	deadline := time.Now().Add(w.leaseDuration / 2)
	prepared, err := w.prepare(ctx, network, *lease)
	for waitOutBackPressure(ctx, err, deadline) {
		prepared, err = w.prepare(ctx, network, *lease)
	}
	if err != nil {
		err = missedClaim(ctx, w.store.ReleaseUnsignedPlan, *lease, err)
		// A nonce hold is named and recorded where it is decided, and waits out its lease: no failed cycle.
		if heldOnly(err) || waitsOutTheFee(err, *lease) {
			return nil
		}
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
	err = w.store.BroadcastInitial(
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
	if err == nil {
		markMoved(ctx)
	}
	return err
}

func (w *SweepWorker) prepare(
	ctx context.Context,
	network SweepWorkerNetwork,
	lease PreparationLease,
) (*PreparedSweepAttempt, error) {
	if err := w.reobserve(ctx, network, lease); err != nil {
		return nil, err
	}
	authority, err := w.store.ObservationAuthorityForLease(ctx, lease)
	if err != nil {
		return nil, err
	}
	observationContext, cancelObservation := context.WithTimeout(ctx, w.observationTimeout)
	observation, err := observeSweepPendingNonce(observationContext, network, lease, authority)
	observation.ReorgDepth = w.reorgDepth
	if err == nil && lease.Kind == "gas_top_up" {
		observation.ConfirmedNonce = w.treasuryNonceAtReference(observationContext, network, authority)
	} else if err == nil {
		// A deposit address's first leg signs, and a later one adopts a count above its cursor, only where this equals
		// its count; unread, it waits.
		if nonce, readErr := evmoutbound.NonceAtCanonicalBlock(observationContext, network.node,
			common.HexToAddress(authority.SourceAddress), common.HexToHash(authority.ReferenceBlockHash)); readErr == nil {
			observation.ConfirmedNonce = &nonce
		}
	}
	cancelObservation()
	if err != nil {
		return nil, err
	}
	return w.store.PrepareSignedAttempt(ctx, lease, observation)
}

// A top-up signs as the treasury, which outside transactions spend too: its nonce at the reference block, the confirmed
// one, for the cursor check. Unread, or below the gateway's own nonces there, the top-up signs without it, warned once a
// network until it reads again.
func (w *SweepWorker) treasuryNonceAtReference(
	ctx context.Context, network SweepWorkerNetwork, authority PendingNonceObservationAuthority,
) *uint64 {
	nonce, err := evmoutbound.NonceAtCanonicalBlock(ctx, network.node,
		common.HexToAddress(authority.SourceAddress), common.HexToHash(authority.ReferenceBlockHash))
	if err != nil {
		err = &SweepWorkerNodeError{cause: err}
	} else {
		err = w.store.checkOwnNonces(
			ctx, network.blockchainID, authority.SourceAddress, authority.ReferenceBlockPosition, nonce)
	}
	if err != nil {
		if _, warned := w.unreadConfirmed.LoadOrStore(network.blockchainID, true); !warned {
			applog.L().Warn("the EVM treasury nonce at the confirmed block went unread, so sweep gas top-ups sign "+
				"without that check until it reads again; if it persists, fix or replace the node provider "+
				"(TreasuryNonceDrift in docs/runbooks/lane-backlog-alerts.md)",
				"blockchain_id", network.blockchainID, "error", err)
		}
		return nil
	}
	if _, warned := w.unreadConfirmed.LoadAndDelete(network.blockchainID); warned {
		applog.L().Info("the EVM treasury nonce at the confirmed block reads again, so sweep gas top-ups are "+
			"checked against it", "blockchain_id", network.blockchainID)
	}
	return &nonce
}

func (s *ExecutionStore) checkOwnNonces(
	ctx context.Context, blockchainID uuid.UUID, address string, position int64, answer uint64,
) error {
	return evmoutbound.CheckOwnNonces(s.db.WithContext(ctx), blockchainID, address, position, answer)
}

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

// The networks whose legs also hold the L1 data fee.
func (w *SweepWorker) OPStackNetworks() map[uuid.UUID]bool {
	networks := make(map[uuid.UUID]bool)
	for id, network := range w.networks {
		if network.views.NativePlanning.opStack {
			networks[id] = true
		}
	}
	return networks
}

func (w *SweepWorker) SettleNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSweepWorker
	}
	result, err := w.store.SettleNextCanonicalSweep(ctx, w.owner, w.networkIDs)
	if errors.Is(err, ErrNoSweepSettlement) {
		return nil
	}
	if err == nil && result.Settled {
		markMoved(ctx)
	}
	return err
}

// The scanner's record first: it answers a case the node cannot, and one already escalated.
func (w *SweepWorker) ReconcileNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSweepWorker
	}
	_, adoptErr := w.store.AdoptLandedSweep(ctx, w.owner, w.leaseDuration, w.networkIDs)
	if adoptErr == nil {
		return nil
	}
	if errors.Is(adoptErr, ErrNoLandedSweep) {
		adoptErr = nil
	}
	// A case adoption refuses must not starve the rest of the network's reconciliation.
	return errors.Join(adoptErr, w.store.closeLandedLegFlags(ctx, w.owner, w.networkIDs),
		w.releaseConsumedLegs(ctx), w.reconcileClaimed(ctx), w.rebroadcastEvictedLegs(ctx))
}

// Only an explicit ethereum.NotFound may reach the pending-nonce check; only an exact nonce reaches the send.
func (w *SweepWorker) reconcileClaimed(ctx context.Context) error {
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
	retryAfterObservation := func(code string) error {
		cancelObservation()
		return w.retryReconciliation(ctx, *lease, code)
	}
	if err := verifySweepWorkerChainID(observationContext, network); err != nil {
		// A node that did not answer is back-pressure; one on another chain is not.
		if errors.Is(err, ErrSweepWorkerNodeDrift) {
			return retryAfterObservation(sweepReconciliationNodeIdentityCode)
		}
		return retryAfterObservation(sweepReconciliationLookupFailedCode)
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
		// Only a resend needs the base fee.
		if pendingNonce == lease.Nonce {
			head, headErr := network.node.HeaderByNumber(observationContext, nil)
			if headErr != nil || head == nil {
				return retryAfterObservation(sweepReconciliationLookupFailedCode)
			}
			observation.HeadBaseFeeAtomic = head.BaseFee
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

// Log-safe: Error() omits provider and transport detail; errors.Is/As still reach the cause.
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
	// Zero, not nil, without a base fee: nil means "not observed" and refuses to sign.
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
