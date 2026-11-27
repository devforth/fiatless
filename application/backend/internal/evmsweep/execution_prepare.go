package evmsweep

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"

	"fiatless/internal/applog"
	"fiatless/internal/evmoutbound"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/sweeps"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

const evmSweepSerializer = "evm-go-ethereum-binary-v1"

type executionCustodyRow struct {
	ItemID               uuid.UUID `gorm:"column:item_id"`
	DepositWalletID      uuid.UUID `gorm:"column:deposit_wallet_id"`
	WalletID             uuid.UUID `gorm:"column:wallet_id"`
	WalletMetaID         uuid.UUID `gorm:"column:wallet_meta_id"`
	WalletIndex          int64     `gorm:"column:wallet_index"`
	SourceAddress        string    `gorm:"column:source_address"`
	WalletAddress        string    `gorm:"column:wallet_address"`
	TreasuryAddress      string    `gorm:"column:treasury_address"`
	DerivationPath       string    `gorm:"column:derivation_path"`
	WalletDerivationPath string    `gorm:"column:wallet_derivation_path"`
	TokenContractAddress *string   `gorm:"column:token_contract_address"`
	Namespace            string    `gorm:"column:namespace"`
	Reference            string    `gorm:"column:reference"`
	ChainID              int64
	// Read from the database, not assumed index 0; nullable because only a gas top-up signs as treasury.
	TreasuryWalletID             *uuid.UUID `gorm:"column:treasury_wallet_id"`
	TreasuryWalletIndex          *int64     `gorm:"column:treasury_wallet_index"`
	TreasuryWalletDerivationPath *string    `gorm:"column:treasury_derivation_path"`
}

// No node call, no broadcast; a retry replays persisted evidence instead of signing twice.
func (s *ExecutionStore) PrepareSignedAttempt(
	ctx context.Context,
	lease PreparationLease,
	observation PendingNonceObservation,
) (*PreparedSweepAttempt, error) {
	if s == nil || s.db == nil || s.resolver == nil || ctx == nil ||
		!validPreparationLease(lease) ||
		!validPendingNonceObservation(observation) {
		return nil, errors.New("invalid EVM sweep signed preparation")
	}
	ids, ok := deriveExecutionIDs(lease.ItemID, lease.PlanID, lease.PlanLegID)
	if !ok || ids.ExecutionID != lease.ExecutionID {
		return nil, ErrExecutionConflict
	}

	// Resolve the signer before the transaction: its registry query uses another pooled
	// connection, and doing that under the nonce and lane locks exhausts the pool.
	live, err := s.leaseIsLive(ctx, lease)
	if err != nil {
		return nil, normalizeExecutionError(err)
	}
	if !live {
		return nil, ErrExecutionLeaseLost
	}
	if observation.ConfirmedNonce != nil {
		// A lower answer at this newer block retires the kept ones above it, as the payout lane's read does.
		if err := evmoutbound.RetireContradictedAnswers(s.db.WithContext(ctx), lease.BlockchainID,
			lease.SourceAddress, evmoutbound.AccountNonceAt{BlockID: observation.ReferenceBlockID,
				BlockPosition: observation.ReferenceBlockPosition, BlockHash: observation.ReferenceBlockHash,
				Nonce: *observation.ConfirmedNonce}, observation.ProviderID, lease.Owner); err != nil {
			return nil, normalizeExecutionError(err)
		}
	}
	signedAlready, err := s.hasSignedIntent(ctx, lease)
	if err != nil {
		return nil, normalizeExecutionError(err)
	}
	var preIdentity SourceSignerIdentity
	var resolved ResolvedSourceSigner
	if !signedAlready {
		preIdentity, err = s.loadCustodyIdentity(ctx, lease)
		if err != nil {
			return nil, normalizeExecutionError(err)
		}
		resolved, err = s.resolver.ResolveSourceSigner(ctx, preIdentity)
		if err != nil {
			return nil, normalizeExecutionError(err)
		}
	}

	var attempt PreparedSweepAttempt
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Lock order matches ClaimPreparation (session, item, execution), or the two paths deadlock.
		session, err := lockReservationSessionForItem(tx, lease.ItemID)
		if err != nil {
			return err
		}
		if session.SessionID != lease.SessionID ||
			session.Status != models.EVMSweepSessionStatusPlanned {
			return ErrExecutionLeaseLost
		}
		authority, err := lockPreparationAuthority(
			tx, s.policies.Current(), lease, session, preIdentity, signedAlready,
		)
		if err != nil {
			return err
		}
		item, execution := authority.Item, authority.Execution
		policy, evidence := authority.Policy, authority.Evidence
		custody, identity := authority.Custody, authority.Identity
		input, ok := executionTransferInput(session, item, custody, evidence)
		if !ok {
			return ErrExecutionConflict
		}
		if err := lockOwnedPreparationLane(
			tx, item.BlockchainID, execution.SourceAddress, item.ItemID,
		); err != nil {
			return err
		}

		replayed, found, err := loadPersistedSweepAttempt(tx, lease, ids)
		if err != nil {
			return err
		}
		if found {
			if err := validatePreparedSweepAttempt(
				replayed, lease, identity, input,
			); err != nil {
				return err
			}
			attempt = replayed
			return nil
		}
		if signedAlready {
			// Evidence vanished under locks: never sign without a key resolved for this identity; retry.
			return ErrExecutionUnavailable
		}
		reference, referenceBlock, err := lockNativeObservationReference(
			tx, session.planningSession(),
		)
		if err != nil {
			return err
		}
		databaseNow, err := loadPlanningDatabaseTime(tx)
		if err != nil {
			return err
		}
		if err := validatePreparationPlanFreshness(
			tx,
			session,
			item,
			custody,
			evidence,
			reference,
			referenceBlock,
			databaseNow,
			policy,
		); err != nil {
			return err
		}
		// A first leg the head's fee passed re-plans; a token leg behind its top-up waits the spike out.
		if !evidence.feeCeilingAdmits(observation.HeadBaseFeeAtomic) {
			if leg := evidence.erc20Leg; leg != nil && leg.DependsOnLegID != nil {
				return ErrTokenLegAboveItsCeiling
			}
			return ErrStalePlanEvidence
		}
		anchor, err := lockNativeObservationBlock(
			tx, execution.BlockchainID, observation.ReferenceBlockPosition, "",
		)
		if errors.Is(err, ErrCheckpointUnavailable) {
			// No canonical block where the nonce says it was read: not this chain's evidence.
			return ErrExecutionConflict
		}
		if err != nil {
			return err
		}
		if err := validatePendingNonceObservationAuthority(
			observation,
			execution,
			custody,
			reference,
			referenceBlock,
			anchor,
			databaseNow,
			policy,
		); err != nil {
			return err
		}

		nonceStateID, err := upsertPreparationNonceState(
			tx, execution, observation,
		)
		if err != nil {
			return err
		}
		nonce, allocationFence, err := insertPreparationNonceAllocation(
			tx, ids, lease, execution, nonceStateID, observation,
		)
		if err != nil {
			return err
		}

		// The schema requires a nonce for a 0x address: nil means a corrupt lane, not a lost race.
		if nonce == nil {
			return ErrExecutionConflict
		}
		signed, err := SignPersistedTransfer(identity, input, *nonce, resolved)
		if err != nil {
			return err
		}
		protocolIdentity, err := json.Marshal(signed.ProtocolIdentity())
		if err != nil {
			return ErrExecutionSigning
		}
		signedAt, err := loadPlanningDatabaseTime(tx)
		if err != nil {
			return err
		}
		if err := insertPreparationSignedIntent(tx, ids, lease, signedIntentRow{
			Protocol:         "evm",
			Serializer:       evmSweepSerializer,
			ProtocolIdentity: protocolIdentity,
			TxHash:           signed.TxHash(),
			WireBytes:        signed.WireBytes(),
			SHA256:           signed.SHA256(),
			KeyReference:     signed.SignerKeyReference(),
			KeyVersion:       signed.SignerKeyVersion(),
			SignedAt:         signedAt,
		}); err != nil {
			return err
		}
		if err := markPreparationNonceSigned(
			tx, ids, lease, signedAt,
		); err != nil {
			return err
		}
		startedAt, err := loadPlanningDatabaseTime(tx)
		if err != nil {
			return err
		}
		if err := insertPreparationBroadcastAttempt(
			tx, ids, lease, observation, startedAt,
		); err != nil {
			return err
		}

		prepared := PreparedSweepAttempt{
			ExecutionID:             lease.ExecutionID,
			ExecutionFencingToken:   lease.FencingToken,
			NonceStateID:            nonceStateID,
			NonceAllocationID:       ids.NonceAllocationID,
			AllocationFencingToken:  allocationFence,
			Nonce:                   *nonce,
			SignedIntentID:          ids.SignedIntentID,
			BroadcastAttemptID:      ids.BroadcastAttemptID,
			BroadcastAttemptToken:   ids.BroadcastAttemptToken,
			AttemptNumber:           1,
			ProviderID:              observation.ProviderID,
			TxHash:                  signed.TxHash(),
			SignedTransactionSHA256: signed.SHA256(),
			ProtocolIdentity:        signed.ProtocolIdentity(),
			SignerKeyReference:      signed.SignerKeyReference(),
			SignerKeyVersion:        signed.SignerKeyVersion(),
			SignedAt:                signedAt,
			BroadcastStartedAt:      startedAt,
			signedTransactionBytes:  signed.WireBytes(),
		}
		if err := validatePreparedSweepAttempt(
			prepared, lease, identity, input,
		); err != nil {
			return err
		}
		attempt = prepared
		return nil
	})
	var taken nextNonceTaken
	if errors.As(err, &taken) {
		return nil, s.holdNextNonceTaken(ctx, lease, observation, taken)
	}
	var unproven unprovenNonce
	if errors.As(err, &unproven) {
		return nil, s.holdUnprovenNonce(ctx, lease, observation, unproven)
	}
	if errors.As(err, &unprovenFirstNonce{}) {
		return nil, holdUnprovenFirstNonce(lease, observation)
	}
	var ahead nonceAheadOfCursor
	if errors.As(err, &ahead) {
		return nil, s.holdNonceAheadOfCursor(ctx, lease, observation, ahead)
	}
	if err != nil {
		return nil, normalizeExecutionError(err)
	}
	return &attempt, nil
}

// Every hold returns exactly ErrExecutionNonceDrift once named and recorded; anything joined to it is a failure.
func heldOnly(err error) bool {
	return err == ErrExecutionNonceDrift
}

// Named as the payout lane names its own hold (TreasuryNonceDrift): the confirmed block's nonce over the one the top-up
// would have signed at, written apart from the refused signing, and a fresh answer kept so an unread claim holds too.
func (s *ExecutionStore) holdNextNonceTaken(
	ctx context.Context, lease PreparationLease, observation PendingNonceObservation, taken nextNonceTaken,
) error {
	applog.L().Warn("a stale EVM treasury pending nonce, one the chain has already taken, holds its sweep gas top-ups "+
		"back; if it persists, fix or replace the node provider (TreasuryNonceDrift in "+
		"docs/runbooks/lane-backlog-alerts.md)", "blockchain_id", lease.BlockchainID,
		"pending_nonce", observation.PendingNonce, "account_nonce", taken.confirmed, "next_nonce", taken.next,
		"block_position", taken.position)
	var kept error
	if taken.read && observation.ReorgDepth > 0 {
		kept = evmoutbound.RecordNonceConsumption(s.db.WithContext(ctx), evmoutbound.ConsumedNonceCheck{
			BlockchainID: lease.BlockchainID, Address: lease.SourceAddress, Nonce: strconv.FormatUint(taken.next, 10),
			BlockID: observation.ReferenceBlockID, BlockPosition: observation.ReferenceBlockPosition,
			BlockHash: observation.ReferenceBlockHash, ReorgDepth: observation.ReorgDepth,
		}, taken.confirmed, observation.ProviderID, lease.Owner)
	}
	return joinHold(s.recordNonceDrift(ctx, lease, taken.confirmed, taken.next), kept)
}

// The drift's sentinel alone when the kept answer was written too.
func joinHold(drift, kept error) error {
	if kept != nil {
		return errors.Join(drift, kept)
	}
	return drift
}

// A deposit address's own lane waits, named, and no treasury drift row is written for it.
func holdUnprovenFirstNonce(lease PreparationLease, observation PendingNonceObservation) error {
	confirmed := "unread"
	if observation.ConfirmedNonce != nil {
		confirmed = strconv.FormatUint(*observation.ConfirmedNonce, 10)
	}
	applog.L().Warn("an EVM deposit address's first sweep waits until its pending nonce is the one its confirmed block "+
		"shows", "blockchain_id", lease.BlockchainID, "address", lease.SourceAddress,
		"pending_nonce", observation.PendingNonce, "account_nonce", confirmed,
		"block_position", observation.ReferenceBlockPosition,
		"cause", "a transaction from the address the gateway did not sign is pending, or the node answered a wrong "+
			"count or none at the confirmed block",
		"next_step", "none if it clears: the sweep signs once the two agree; if it persists, fix or replace the node "+
			"provider (DepositsNotSwept in docs/runbooks/lane-backlog-alerts.md)")
	return ErrExecutionNonceDrift
}

// As the payout lane holds its own: the count over the cursor, named, and the reference's answer kept as the proof
// that adopts it once its block has sunk. Without a reorg depth the lane adopts nothing, so a payout must.
func (s *ExecutionStore) holdUnprovenNonce(
	ctx context.Context, lease PreparationLease, observation PendingNonceObservation, held unprovenNonce,
) error {
	confirmed, nextStep := "unread", "queue a payout on this network: the payout lane adopts it once its own proof "+
		"has sunk below EVM_MAX_REORG_DEPTH"
	if observation.ConfirmedNonce != nil {
		confirmed = strconv.FormatUint(*observation.ConfirmedNonce, 10)
	}
	if observation.ReorgDepth > 0 {
		nextStep = "none if the transaction is yours: the top-ups resume by themselves once the treasury's nonce at the " +
			"confirmed block reaches it and that block has sunk below EVM_MAX_REORG_DEPTH"
	}
	applog.L().Warn("an EVM treasury pending nonce the gateway did not allocate holds its sweep gas top-ups back",
		"blockchain_id", lease.BlockchainID, "pending_nonce", held.pending, "next_nonce", held.next,
		"account_nonce", confirmed, "block_position", observation.ReferenceBlockPosition,
		"cause", "a treasury transaction signed outside the gateway, or a wrong pending count from the node",
		"next_step", nextStep+"; a transaction you did not send is an incident (TreasuryNonceDrift in "+
			"docs/runbooks/lane-backlog-alerts.md)")
	var kept error
	if !held.recorded && observation.ReorgDepth > 0 && observation.ConfirmedNonce != nil &&
		*observation.ConfirmedNonce >= held.pending {
		kept = evmoutbound.RecordNonceConsumption(s.db.WithContext(ctx), evmoutbound.ConsumedNonceCheck{
			BlockchainID: lease.BlockchainID, Address: lease.SourceAddress,
			Nonce:   strconv.FormatUint(held.pending-1, 10),
			BlockID: observation.ReferenceBlockID, BlockPosition: observation.ReferenceBlockPosition,
			BlockHash: observation.ReferenceBlockHash, ReorgDepth: observation.ReorgDepth,
		}, *observation.ConfirmedNonce, observation.ProviderID, lease.Owner)
	}
	return joinHold(s.recordNonceDrift(ctx, lease, held.pending, held.next), kept)
}

// A deposit address's leg above its cursor: named, with no treasury drift row, and the reference's answer kept as the
// proof that adopts the count once its block has sunk.
func (s *ExecutionStore) holdNonceAheadOfCursor(
	ctx context.Context, lease PreparationLease, observation PendingNonceObservation, ahead nonceAheadOfCursor,
) error {
	confirmed := "unread"
	if observation.ConfirmedNonce != nil {
		confirmed = strconv.FormatUint(*observation.ConfirmedNonce, 10)
	}
	applog.L().Warn("an EVM deposit address's pending nonce is above the gateway's next one, so its sweep waits",
		"blockchain_id", lease.BlockchainID, "address", lease.SourceAddress,
		"pending_nonce", observation.PendingNonce, "next_nonce", ahead.next, "account_nonce", confirmed,
		"block_position", observation.ReferenceBlockPosition,
		"cause", "a transaction from the address this database did not sign (one the database a restore replaced "+
			"sent after its point, or one you did not send), pending or mined, or a wrong count from the node",
		"next_step", "none if it clears: the sweep adopts the count once the address's nonce at the confirmed block "+
			"shows it, that block has sunk below EVM_MAX_REORG_DEPTH and the scanner holds that many sends from the "+
			"address; if it persists, look the address up on an explorer: a transaction you did not send is an "+
			"incident, since the deposit key signed it; otherwise fix or replace the node provider (DepositsNotSwept "+
			"in docs/runbooks/lane-backlog-alerts.md)")
	if ahead.recorded || observation.ReorgDepth == 0 || observation.ConfirmedNonce == nil ||
		*observation.ConfirmedNonce < observation.PendingNonce {
		return ErrExecutionNonceDrift
	}
	return joinHold(ErrExecutionNonceDrift, evmoutbound.RecordNonceConsumption(s.db.WithContext(ctx),
		evmoutbound.ConsumedNonceCheck{
			BlockchainID: lease.BlockchainID, Address: lease.SourceAddress,
			Nonce:   strconv.FormatUint(observation.PendingNonce-1, 10),
			BlockID: observation.ReferenceBlockID, BlockPosition: observation.ReferenceBlockPosition,
			BlockHash: observation.ReferenceBlockHash, ReorgDepth: observation.ReorgDepth,
		}, *observation.ConfirmedNonce, observation.ProviderID, lease.Owner))
}

func (s *ExecutionStore) recordNonceDrift(ctx context.Context, lease PreparationLease, pending, next uint64) error {
	if err := s.db.WithContext(ctx).Exec(`
		INSERT INTO evm_treasury_nonce_drifts (blockchain_id, address, pending_nonce, next_nonce)
		VALUES (?, ?, ?::numeric, ?::numeric)
		ON CONFLICT (blockchain_id, address) DO UPDATE
		   SET pending_nonce = EXCLUDED.pending_nonce, next_nonce = EXCLUDED.next_nonce,
		       observed_at = clock_timestamp()`,
		lease.BlockchainID, lease.SourceAddress,
		strconv.FormatUint(pending, 10), strconv.FormatUint(next, 10)).Error; err != nil {
		return errors.Join(ErrExecutionNonceDrift, fmt.Errorf("record the EVM treasury nonce drift: %w", err))
	}
	return ErrExecutionNonceDrift
}

// Run at signing too: a plan the broadcast would refuse must never be signed into bytes.
func validateFreshPreparationPlan(
	tx *gorm.DB,
	session reservationSessionRow,
	authority preparationAuthority,
	databaseNow time.Time,
) error {
	reference, referenceBlock, err := lockNativeObservationReference(
		tx, session.planningSession(),
	)
	if err != nil {
		return err
	}
	return validatePreparationPlanFreshness(
		tx, session, authority.Item, authority.Custody, authority.Evidence,
		reference, referenceBlock, databaseNow, authority.Policy,
	)
}

func validatePreparationPlanFreshness(
	tx *gorm.DB,
	session reservationSessionRow,
	item lockedExecutionItem,
	custody executionCustodyRow,
	evidence executionPlanEvidence,
	reference nativeObservationReference,
	referenceBlock nativeObservationBlock,
	databaseNow time.Time,
	policy AssetPolicy,
) error {
	if err := requireNoEvidenceAboveReference(tx, item.ItemID, referenceBlock); err != nil {
		return err
	}
	freshness := planningFreshness{
		databaseNow:       databaseNow,
		referencePosition: referenceBlock.Position,
		referenceBlockID:  referenceBlock.ID,
		policy:            policy,
	}
	profile, _, err := readNetworkProfile(tx, session.BlockchainID)
	if err != nil {
		return err
	}
	if evidence.nativePlan != nil {
		plan := *evidence.nativePlan
		var observation models.EVMSweepBalanceObservation
		result := tx.Raw(`
			SELECT *
			  FROM evm_sweep_balance_observations
			 WHERE id = ? AND evm_sweep_item_id = ? AND blockchain_id = ?
			 FOR SHARE
		`, plan.BalanceObservationID, item.ItemID, session.BlockchainID).
			Scan(&observation)
		if result.Error != nil {
			return fmt.Errorf(
				"lock native EVM sweep execution observation: %w",
				result.Error,
			)
		}
		if result.RowsAffected != 1 || observation.ID != plan.BalanceObservationID ||
			!sameNativePreparationEvidence(observation, item, custody, reference, referenceBlock) {
			return ErrExecutionConflict
		}
		if err := validateCanonicalPreparationObservation(
			tx, session.BlockchainID, observation.BlockID,
			observation.BlockPosition, observation.BlockHash,
		); err != nil {
			return ErrStalePlanEvidence
		}
		// The lane observes the wallet again when it claims the leg: sign on the newest look.
		var signedOn models.EVMSweepBalanceObservation
		result = tx.Raw(`
			SELECT *
			  FROM evm_sweep_balance_observations
			 WHERE evm_sweep_item_id = ? AND blockchain_id = ?
			 ORDER BY block_position DESC, observed_at DESC, id DESC
			 LIMIT 1
			 FOR SHARE
		`, item.ItemID, session.BlockchainID).Scan(&signedOn)
		if result.Error != nil {
			return fmt.Errorf(
				"lock the newest native EVM sweep observation: %w",
				result.Error,
			)
		}
		if result.RowsAffected != 1 ||
			!sameNativePreparationEvidence(signedOn, item, custody, reference, referenceBlock) ||
			signedOn.BlockPosition < observation.BlockPosition {
			return ErrExecutionConflict
		}
		if signedOn.ID != observation.ID {
			if err := validateCanonicalPreparationObservation(
				tx, session.BlockchainID, signedOn.BlockID,
				signedOn.BlockPosition, signedOn.BlockHash,
			); err != nil {
				return ErrStalePlanEvidence
			}
			// A newer look must still show the balance the plan was built on.
			if sweeps.Lower(
				signedOn.ConfirmedEffectsBalanceAtomic.Coefficient(),
				signedOn.NodeBalanceAtomic.Coefficient(),
			).Cmp(plan.BalanceCeilingAtomic.Coefficient()) < 0 {
				return ErrStalePlanEvidence
			}
		}
		if err := validatePlanningObservationFreshness(
			tx, freshness, signedOn.ObservedAt, signedOn.BlockPosition, signedOn.BlockID,
		); err != nil {
			return staleEvidence(err)
		}
		if quoteAgeBindsSigning(profile) {
			if err := nativePlanQuoteFreshness(plan, nativePlanClaim{Freshness: freshness}); err != nil {
				return staleEvidence(err)
			}
		}
		return nil
	}

	if evidence.erc20Plan == nil || evidence.erc20Leg == nil {
		return ErrExecutionConflict
	}
	plan := *evidence.erc20Plan
	var observation models.EVMSweepERC20BalanceObservation
	result := tx.Raw(`
		SELECT *
		  FROM evm_sweep_erc20_balance_observations
		 WHERE id = ? AND evm_sweep_item_id = ? AND blockchain_id = ?
		 FOR SHARE
	`, plan.ERC20BalanceObservationID, item.ItemID, session.BlockchainID).
		Scan(&observation)
	if result.Error != nil {
		return fmt.Errorf(
			"lock ERC-20 EVM sweep execution observation: %w",
			result.Error,
		)
	}
	if result.RowsAffected != 1 ||
		observation.ID != plan.ERC20BalanceObservationID ||
		observation.TokenChainAssetID != plan.TokenChainAssetID ||
		observation.NativeChainAssetID != plan.NativeChainAssetID ||
		observation.TokenContractAddress != plan.TokenContractAddress ||
		observation.CheckpointID != reference.CheckpointID ||
		observation.CheckpointVersion <= 0 ||
		observation.CheckpointVersion > reference.CheckpointVersion ||
		observation.ConfirmationPolicyID != reference.ConfirmationPolicyID ||
		observation.ConfirmationPolicyVersion != reference.ConfirmationVersion ||
		observation.BlockPosition > referenceBlock.Position ||
		observation.SourceAddress != item.SourceAddress ||
		observation.SourceAddress != custody.SourceAddress ||
		!sameReplayFence(observation.EIP155ChainID, custody.ChainID) ||
		!validObservationProvider(observation.Provider) {
		return ErrExecutionConflict
	}
	if evidence.erc20Leg.DependsOnLegID != nil {
		if err := validateCanonicalPreparationObservation(
			tx, session.BlockchainID, observation.BlockID,
			observation.BlockPosition, observation.BlockHash,
		); err != nil {
			return err
		}
		return validateDependentTokenLegEvidence(
			tx, session, item, plan, *evidence.erc20Leg, reference, referenceBlock,
			observation, freshness,
		)
	}
	if err := validateCanonicalPreparationObservation(
		tx, session.BlockchainID, observation.BlockID,
		observation.BlockPosition, observation.BlockHash,
	); err != nil {
		return ErrStalePlanEvidence
	}
	signedOn, err := lockNewestERC20Observation(tx, session, item, plan, reference, referenceBlock)
	if err != nil {
		return err
	}
	if signedOn.ID != observation.ID {
		if signedOn.BlockPosition < observation.BlockPosition {
			return ErrExecutionConflict
		}
		if err := validateCanonicalPreparationObservation(
			tx, session.BlockchainID, signedOn.BlockID,
			signedOn.BlockPosition, signedOn.BlockHash,
		); err != nil {
			return ErrStalePlanEvidence
		}
		// A newer look must still show both balances the plan was built on.
		if sweeps.Lower(
			signedOn.ConfirmedEffectsTokenBalanceAtomic.Coefficient(),
			signedOn.NodeTokenBalanceAtomic.Coefficient(),
		).Cmp(plan.TokenBalanceCeilingAtomic.Coefficient()) < 0 ||
			sweeps.Lower(
				signedOn.ConfirmedEffectsNativeBalanceAtomic.Coefficient(),
				signedOn.NodeNativeBalanceAtomic.Coefficient(),
			).Cmp(plan.NativeBalanceCeilingAtomic.Coefficient()) < 0 {
			return ErrStalePlanEvidence
		}
	}
	if err := validatePlanningObservationFreshness(
		tx, freshness, signedOn.ObservedAt, signedOn.BlockPosition, signedOn.BlockID,
	); err != nil {
		return staleEvidence(err)
	}
	if quoteAgeBindsSigning(profile) {
		if err := erc20PlanQuoteFreshness(
			erc20PlanEvidence{
				plan: plan,
				legs: []models.EVMSweepERC20PlanLeg{*evidence.erc20Leg},
			},
			erc20PlanClaim{Freshness: freshness},
		); err != nil {
			return staleEvidence(err)
		}
	}
	return nil
}

func sameNativePreparationEvidence(
	observation models.EVMSweepBalanceObservation,
	item lockedExecutionItem,
	custody executionCustodyRow,
	reference nativeObservationReference,
	referenceBlock nativeObservationBlock,
) bool {
	return observation.ID != uuid.Nil &&
		observation.CheckpointID == reference.CheckpointID &&
		observation.CheckpointVersion > 0 &&
		observation.CheckpointVersion <= reference.CheckpointVersion &&
		observation.ConfirmationPolicyID == reference.ConfirmationPolicyID &&
		observation.ConfirmationPolicyVersion == reference.ConfirmationVersion &&
		observation.BlockPosition <= referenceBlock.Position &&
		observation.SourceAddress == item.SourceAddress &&
		observation.SourceAddress == custody.SourceAddress &&
		sameReplayFence(observation.EIP155ChainID, custody.ChainID) &&
		validObservationProvider(observation.Provider)
}

// An expired window is stale evidence; anything else about it is a conflict.
func staleEvidence(err error) error {
	if errors.Is(err, ErrPlanningEvidenceExpired) {
		return ErrStalePlanEvidence
	}
	return ErrExecutionConflict
}

// The quote's age binds only Solana and XRPL: EVM checks its ceiling against the head, Tron prices barely move.
func quoteAgeBindsSigning(profile ProtocolProfile) bool {
	return profile.Namespace != EIP155Profile.Namespace && profile.Namespace != TronProfile.Namespace
}

// The wallet's newest ERC-20 observation, checked against the plan it stands in for.
func lockNewestERC20Observation(
	tx *gorm.DB,
	session reservationSessionRow,
	item lockedExecutionItem,
	plan models.EVMSweepERC20Plan,
	reference nativeObservationReference,
	referenceBlock nativeObservationBlock,
) (models.EVMSweepERC20BalanceObservation, error) {
	var observation models.EVMSweepERC20BalanceObservation
	result := tx.Raw(`
		SELECT *
		  FROM evm_sweep_erc20_balance_observations
		 WHERE evm_sweep_item_id = ? AND blockchain_id = ?
		 ORDER BY block_position DESC, observed_at DESC, id DESC
		 LIMIT 1
		 FOR SHARE
	`, item.ItemID, session.BlockchainID).Scan(&observation)
	if result.Error != nil {
		return models.EVMSweepERC20BalanceObservation{}, fmt.Errorf(
			"lock the newest ERC-20 EVM sweep observation: %w", result.Error,
		)
	}
	if result.RowsAffected != 1 || observation.ID == uuid.Nil ||
		observation.TokenChainAssetID != plan.TokenChainAssetID ||
		observation.NativeChainAssetID != plan.NativeChainAssetID ||
		observation.TokenContractAddress != plan.TokenContractAddress ||
		observation.SourceAddress != item.SourceAddress ||
		observation.CheckpointID != reference.CheckpointID ||
		observation.CheckpointVersion <= 0 ||
		observation.CheckpointVersion > reference.CheckpointVersion ||
		observation.ConfirmationPolicyID != reference.ConfirmationPolicyID ||
		observation.ConfirmationPolicyVersion != reference.ConfirmationVersion ||
		observation.BlockPosition > referenceBlock.Position ||
		!validObservationProvider(observation.Provider) {
		return models.EVMSweepERC20BalanceObservation{}, ErrExecutionConflict
	}
	return observation, nil
}

// The plan's own evidence expired while the top-up confirmed; re-prove the money on a newer observation.
// The fee ceiling is not re-quoted: the top-up delivered exactly it, and feeCeilingAdmits checks admission.
func validateDependentTokenLegEvidence(
	tx *gorm.DB,
	session reservationSessionRow,
	item lockedExecutionItem,
	plan models.EVMSweepERC20Plan,
	leg models.EVMSweepERC20PlanLeg,
	reference nativeObservationReference,
	referenceBlock nativeObservationBlock,
	planned models.EVMSweepERC20BalanceObservation,
	freshness planningFreshness,
) error {
	observation, err := lockNewestERC20Observation(tx, session, item, plan, reference, referenceBlock)
	if err != nil {
		return err
	}
	// A re-observation, not the one the plan was built from.
	if observation.ID == planned.ID || observation.BlockPosition < planned.BlockPosition {
		return ErrExecutionConflict
	}
	if err := validateCanonicalPreparationObservation(
		tx, session.BlockchainID, observation.BlockID,
		observation.BlockPosition, observation.BlockHash,
	); err != nil {
		return err
	}
	if err := validatePlanningObservationFreshness(
		tx, freshness, observation.ObservedAt, observation.BlockPosition, observation.BlockID,
	); err != nil {
		return ErrExecutionConflict
	}
	native := sweeps.Lower(
		observation.ConfirmedEffectsNativeBalanceAtomic.Coefficient(),
		observation.NodeNativeBalanceAtomic.Coefficient(),
	)
	token := sweeps.Lower(
		observation.ConfirmedEffectsTokenBalanceAtomic.Coefficient(),
		observation.NodeTokenBalanceAtomic.Coefficient(),
	)
	if native.Cmp(leg.MaximumFeeAtomic.Coefficient()) < 0 ||
		token.Cmp(plan.TokenAmountAtomic.Coefficient()) < 0 {
		return ErrExecutionConflict
	}
	return nil
}

// Nodes refuse a fee cap below the head base fee; a nil head fee is no evidence, not zero.
func feeCeilingAdmits(
	mode models.EVMSweepFeeMode, maxFeePerGas, legacyGasPrice ledger.ExactAmount, headBaseFee *big.Int,
) bool {
	var ceiling *big.Int
	switch mode {
	case models.EVMSweepFeeModeEIP1559:
		ceiling = maxFeePerGas.Coefficient()
	case models.EVMSweepFeeModeLegacy:
		ceiling = legacyGasPrice.Coefficient()
	default:
		return false
	}
	return headBaseFee != nil && headBaseFee.Sign() >= 0 &&
		ceiling.Cmp(headBaseFee) >= 0
}

func (e executionPlanEvidence) feeCeilingAdmits(headBaseFee *big.Int) bool {
	if e.nativePlan != nil {
		return feeCeilingAdmits(
			e.nativePlan.FeeMode, e.nativePlan.MaxFeePerGasAtomic, e.nativePlan.LegacyGasPriceAtomic, headBaseFee,
		)
	}
	return e.erc20Leg != nil && feeCeilingAdmits(
		e.erc20Leg.FeeMode, e.erc20Leg.MaxFeePerGasAtomic, e.erc20Leg.LegacyGasPriceAtomic, headBaseFee,
	)
}

func validateCanonicalPreparationObservation(
	tx *gorm.DB,
	blockchainID uuid.UUID,
	blockID uuid.UUID,
	blockPosition int64,
	blockHash string,
) error {
	block, err := lockNativeObservationBlock(tx, blockchainID, blockPosition, blockHash)
	if err != nil {
		return ErrExecutionConflict
	}
	if block.ID != blockID || block.BlockHash != blockHash {
		return ErrExecutionConflict
	}
	return nil
}

// The nonce's block must still be canonical at or behind the reference; a scanner poll since changes nothing.
func validatePendingNonceObservationAuthority(
	observation PendingNonceObservation,
	execution preparationExecutionRow,
	custody executionCustodyRow,
	reference nativeObservationReference,
	referenceBlock nativeObservationBlock,
	anchor nativeObservationBlock,
	databaseNow time.Time,
	policy AssetPolicy,
) error {
	// For a gas top-up the spending account, and so the nonce, is the treasury's.
	custodySigningAddress := custody.SourceAddress
	if execution.Kind == "gas_top_up" {
		custodySigningAddress = custody.TreasuryAddress
	}
	if execution.LeaseAcquiredAt == nil ||
		observation.BlockchainID != execution.BlockchainID ||
		observation.EIP155ChainID != custody.ChainID ||
		observation.SourceAddress != execution.SourceAddress ||
		observation.SourceAddress != custodySigningAddress ||
		observation.CheckpointID != reference.CheckpointID ||
		observation.CheckpointVersion > reference.CheckpointVersion ||
		observation.ReferenceBlockID != anchor.ID ||
		observation.ReferenceBlockPosition != anchor.Position ||
		observation.ReferenceBlockHash != strings.ToLower(anchor.BlockHash) ||
		databaseNow.IsZero() ||
		observation.ObservedAt.After(databaseNow) ||
		observation.ObservedAt.Before(execution.LeaseAcquiredAt.UTC()) ||
		policy.ObservationMaxAge <= 0 ||
		databaseNow.Sub(observation.ObservedAt) > policy.ObservationMaxAge {
		return ErrExecutionConflict
	}
	// Still canonical, but a rewind inside the count moved the reference below it: back-pressure, read it again.
	if anchor.Position > referenceBlock.Position {
		return ErrCheckpointUnavailable
	}
	return nil
}

func lockLiveSigningExecution(
	tx *gorm.DB,
	lease PreparationLease,
) (preparationExecutionRow, error) {
	var execution preparationExecutionRow
	result := tx.Raw(`
		SELECT id AS execution_id, evm_sweep_item_id AS item_id, session_id,
		       blockchain_id, chain_asset_id, fee_reservation_id,
		       native_plan_id, erc20_plan_id, erc20_plan_leg_id,
		       plan_generation, leg_ordinal, kind, source_address,
		       destination_address, status, lease_owner, lease_acquired_at,
		       lease_expires_at, lease_fencing_token, attempt_count, max_attempts
		  FROM evm_sweep_leg_executions
		 WHERE id = ? AND evm_sweep_item_id = ? AND blockchain_id = ?
		   AND status = 'signing' AND lease_owner = ?
		   AND lease_fencing_token = ?
		   AND lease_expires_at > clock_timestamp()
		 FOR UPDATE
	`, lease.ExecutionID, lease.ItemID, lease.BlockchainID,
		lease.Owner, lease.FencingToken).Scan(&execution)
	if result.Error != nil {
		return preparationExecutionRow{},
			fmt.Errorf("lock live EVM sweep signing execution: %w", result.Error)
	}
	if result.RowsAffected != 1 || execution.ExecutionID != lease.ExecutionID {
		return preparationExecutionRow{}, ErrExecutionLeaseLost
	}
	return execution, nil
}

// Advisory only: avoids resolving key material for a doomed request.
func (s *ExecutionStore) leaseIsLive(
	ctx context.Context,
	lease PreparationLease,
) (bool, error) {
	var live bool
	if err := s.db.WithContext(ctx).Raw(`
		SELECT EXISTS (
			SELECT 1
			  FROM evm_sweep_leg_executions
			 WHERE id = ? AND evm_sweep_item_id = ? AND blockchain_id = ?
			   AND status = 'signing' AND lease_owner = ?
			   AND lease_fencing_token = ?
			   AND lease_expires_at > clock_timestamp()
		)
	`, lease.ExecutionID, lease.ItemID, lease.BlockchainID,
		lease.Owner, lease.FencingToken).Scan(&live).Error; err != nil {
		return false, fmt.Errorf("probe EVM sweep signing lease: %w", err)
	}
	return live, nil
}

// Advisory only: skips signer resolution when this call will replay.
func (s *ExecutionStore) hasSignedIntent(
	ctx context.Context,
	lease PreparationLease,
) (bool, error) {
	var exists bool
	if err := s.db.WithContext(ctx).Raw(`
		SELECT EXISTS (
			SELECT 1
			  FROM evm_sweep_signed_transaction_intents
			 WHERE evm_sweep_leg_execution_id = ?
			   AND evm_sweep_item_id = ? AND blockchain_id = ?
			   AND signing_generation = 1
		)
	`, lease.ExecutionID, lease.ItemID, lease.BlockchainID).
		Scan(&exists).Error; err != nil {
		return false, fmt.Errorf("probe signed EVM sweep intent: %w", err)
	}
	return exists, nil
}

// Advisory, read outside the transaction; the transaction re-reads it under locks and compares.
func (s *ExecutionStore) loadCustodyIdentity(
	ctx context.Context,
	lease PreparationLease,
) (SourceSignerIdentity, error) {
	custody, err := readExecutionCustody(
		s.db.WithContext(ctx), lease.ItemID, lease.SessionID,
		lease.BlockchainID, lease.ChainAssetID, false,
	)
	if err != nil {
		return SourceSignerIdentity{}, err
	}
	role, err := signerRoleForKind(lease.Kind)
	if err != nil {
		return SourceSignerIdentity{}, err
	}
	expectedSource := custody.SourceAddress
	if role == SignerRoleTreasury {
		expectedSource = custody.TreasuryAddress
	}
	if expectedSource != lease.SourceAddress {
		return SourceSignerIdentity{}, ErrCustodyIdentity
	}
	return custody.identity(lease.BlockchainID, role)
}

// Mirrors the planner's custody join, so signing cannot admit a wallet planning would reject.
func lockExecutionCustody(
	tx *gorm.DB,
	session reservationSessionRow,
	item lockedExecutionItem,
) (executionCustodyRow, error) {
	custody, err := readExecutionCustody(
		tx, item.ItemID, session.SessionID,
		session.BlockchainID, session.ChainAssetID, true,
	)
	if err != nil {
		return executionCustodyRow{}, err
	}
	if custody.SourceAddress != item.SourceAddress ||
		custody.DerivationPath != item.DerivationPath {
		return executionCustodyRow{}, ErrCustodyIdentity
	}
	custodyProfile, err := profileFor(custody.Namespace)
	if err != nil {
		return executionCustodyRow{}, err
	}
	if err := validatePlanningCandidate(
		custodyProfile,
		session.planningSession(),
		planningCandidate{
			DepositWalletID: custody.DepositWalletID,
			SourceAddress:   custody.SourceAddress,
			WalletAddress:   custody.WalletAddress,
			TreasuryAddress: custody.TreasuryAddress,
			DerivationPath:  custody.DerivationPath,
		},
	); err != nil {
		return executionCustodyRow{}, err
	}
	return custody, nil
}

func readExecutionCustody(
	db *gorm.DB,
	itemID, sessionID, blockchainID, chainAssetID uuid.UUID,
	lock bool,
) (executionCustodyRow, error) {
	clause := ""
	if lock {
		// Postgres refuses to lock the nullable side of an outer join, so metadata is locked instead of treasury.
		clause = " FOR SHARE OF deposit, wallet, metadata, asset, runtime"
	}
	profile, _, err := readNetworkProfile(db, blockchainID)
	if err != nil {
		return executionCustodyRow{}, err
	}
	var custody executionCustodyRow
	result := db.Raw(`
		SELECT item.id AS item_id, item.deposit_wallet_id, deposit.wallet_id,
		       wallet.meta_id AS wallet_meta_id,
		       wallet."index" AS wallet_index,
		       `+profile.custodyAddressColumns()+`,
		       item.derivation_path,
		       wallet.derivation_path AS wallet_derivation_path,
		       `+profile.addressExpression("asset.identity->>'contract_address'")+` AS token_contract_address,
		       runtime.namespace, runtime.reference,
		       treasury.id AS treasury_wallet_id,
		       treasury."index" AS treasury_wallet_index,
		       treasury.derivation_path AS treasury_derivation_path
		  FROM evm_sweep_items AS item
		  JOIN deposit_wallets AS deposit
		    ON deposit.id = item.deposit_wallet_id
		   AND deposit.blockchain_id = item.blockchain_id
		  JOIN wallets AS wallet ON wallet.id = deposit.wallet_id
		  JOIN wallet_meta AS metadata
		    ON metadata.id = wallet.meta_id
		   AND metadata.blockchain_id = deposit.blockchain_id
		  LEFT JOIN wallets AS treasury
		    ON treasury.meta_id = metadata.id
		   AND `+profile.addressExpression("treasury.address")+` =
		       `+profile.addressExpression("metadata.main_wallet")+`
		  JOIN chain_assets AS asset
		    ON asset.id = item.chain_asset_id
		   AND asset.blockchain_id = item.blockchain_id
		  JOIN chain_runtime_identities AS runtime
		    ON runtime.blockchain_id = item.blockchain_id
		 WHERE item.id = ? AND item.session_id = ?
		   AND item.blockchain_id = ? AND item.chain_asset_id = ?
		   AND deposit.status = 'active'
		   AND deposit.history_sync_status = 'completed'
		   AND deposit.history_sync_completed_at IS NOT NULL
	`+clause, itemID, sessionID, blockchainID, chainAssetID).
		Scan(&custody)
	if result.Error != nil {
		return executionCustodyRow{},
			fmt.Errorf("read EVM sweep execution custody: %w", result.Error)
	}
	custody.ChainID, err = profile.chainIDFrom(custody.Reference)
	if err != nil {
		return executionCustodyRow{}, err
	}
	if (custody.ChainID > 0) != (profile.Namespace == EIP155Profile.Namespace) {
		return executionCustodyRow{}, ErrCustodyIdentity
	}
	if result.RowsAffected != 1 || custody.ItemID != itemID ||
		custody.WalletID == uuid.Nil || custody.WalletMetaID == uuid.Nil ||
		custody.WalletIndex < 0 ||
		custody.DerivationPath != custody.WalletDerivationPath {
		return executionCustodyRow{}, ErrCustodyIdentity
	}
	return custody, nil
}

func (custody executionCustodyRow) sourceSignerIdentity(
	session reservationSessionRow,
	role SignerRole,
) (SourceSignerIdentity, error) {
	return custody.identity(session.BlockchainID, role)
}

func signerRoleForKind(kind string) (SignerRole, error) {
	switch kind {
	case "native_transfer", "token_transfer":
		return SignerRoleDepositWallet, nil
	case "gas_top_up":
		return SignerRoleTreasury, nil
	default:
		return "", ErrCustodyIdentity
	}
}

// The one place a role is bound to an address: the resolver only proves the key at an index derives to it.
func (custody executionCustodyRow) identity(
	blockchainID uuid.UUID,
	role SignerRole,
) (SourceSignerIdentity, error) {
	storedPath, storedIndex, signingAddress, walletID := custody.DerivationPath,
		custody.WalletIndex, custody.SourceAddress, custody.WalletID
	if role == SignerRoleTreasury {
		// A real persisted wallet at index 0; a hardcoded index would attribute a treasury spend to a customer.
		if custody.TreasuryWalletID == nil || *custody.TreasuryWalletID == uuid.Nil ||
			custody.TreasuryWalletIndex == nil || *custody.TreasuryWalletIndex != 0 ||
			custody.TreasuryWalletDerivationPath == nil ||
			*custody.TreasuryWalletDerivationPath == "" ||
			*custody.TreasuryWalletID == custody.WalletID {
			return SourceSignerIdentity{}, ErrCustodyIdentity
		}
		storedPath, storedIndex = *custody.TreasuryWalletDerivationPath,
			*custody.TreasuryWalletIndex
		signingAddress, walletID = custody.TreasuryAddress, *custody.TreasuryWalletID
	}
	coinType, walletIndex, ok := parseSweepDerivationPath(storedPath)
	if !ok || int64(walletIndex) != storedIndex {
		return SourceSignerIdentity{}, ErrCustodyIdentity
	}
	identity := SourceSignerIdentity{
		Role:            role,
		BlockchainID:    blockchainID,
		EVMSweepItemID:  custody.ItemID,
		DepositWalletID: custody.DepositWalletID,
		WalletID:        walletID,
		WalletMetaID:    custody.WalletMetaID,
		EIP155ChainID:   custody.ChainID,
		CoinType:        coinType,
		WalletIndex:     walletIndex,
		DerivationPath:  storedPath,
		SourceAddress:   signingAddress,
	}
	profile, err := profileFor(custody.Namespace)
	if err != nil {
		return SourceSignerIdentity{}, ErrCustodyIdentity
	}
	if !validSourceSignerIdentity(profile, identity) {
		return SourceSignerIdentity{}, ErrInvalidSourceSignerIdentity
	}
	return identity, nil
}

func parseSweepDerivationPath(path string) (uint32, uint32, bool) {
	remainder, found := strings.CutPrefix(path, "m/44'/")
	if !found {
		return 0, 0, false
	}
	coinText, indexText, found := strings.Cut(remainder, "'/0'/0/")
	if !found {
		return 0, 0, false
	}
	coinType, coinOK := parseCanonicalBIP32Component(coinText)
	walletIndex, indexOK := parseCanonicalBIP32Component(indexText)
	if !coinOK || !indexOK {
		return 0, 0, false
	}
	return coinType, walletIndex, true
}

func parseCanonicalBIP32Component(text string) (uint32, bool) {
	if text == "" || (len(text) > 1 && text[0] == '0') {
		return 0, false
	}
	value, err := strconv.ParseUint(text, 10, 32)
	if err != nil || value >= uint64(firstHardenedSweepBIP32Index) {
		return 0, false
	}
	return uint32(value), true
}

// Treasury and token contract come from live rows, never from the plan, so the signer detects drift.
func executionTransferInput(
	session reservationSessionRow,
	item lockedExecutionItem,
	custody executionCustodyRow,
	evidence executionPlanEvidence,
) (PersistedTransferInput, bool) {
	authority := SweepExecutionAuthority{
		EVMSweepItemID:  item.ItemID,
		ChainAssetID:    item.ChainAssetID,
		TreasuryAddress: session.TreasuryAddress,
	}
	if evidence.nativePlan != nil {
		if custody.TokenContractAddress != nil {
			return PersistedTransferInput{}, false
		}
		return PersistedTransferInput{
			Authority: authority,
			Native:    &PersistedNativeTransfer{Plan: *evidence.nativePlan},
		}, true
	}
	if evidence.erc20Plan == nil || evidence.erc20Leg == nil ||
		custody.TokenContractAddress == nil {
		return PersistedTransferInput{}, false
	}
	authority.TokenContractAddress = *custody.TokenContractAddress
	return PersistedTransferInput{
		Authority: authority,
		ERC20: &PersistedERC20Transfer{
			Plan:           *evidence.erc20Plan,
			Legs:           evidence.legSet(),
			SigningOrdinal: evidence.erc20Leg.Ordinal,
		},
	}, true
}

// A block shows the nonce a top-up would sign at taken: an outside transaction behind a stale pending count.
type nextNonceTaken struct {
	next, confirmed uint64
	position        int64
	// Read at the reference now, not kept earlier: kept in turn.
	read bool
}

func (nextNonceTaken) Error() string {
	return "the confirmed block shows the EVM treasury's next nonce taken"
}
func (nextNonceTaken) Unwrap() error { return ErrExecutionNonceDrift }

// A deposit address's first leg whose pending count its nonce at the reference does not show, or that went unread.
type unprovenFirstNonce struct{}

func (unprovenFirstNonce) Error() string {
	return "the EVM sweep address's pending nonce is not the nonce its confirmed block shows"
}
func (unprovenFirstNonce) Unwrap() error { return ErrExecutionNonceDrift }

// The treasury's pending count above the cursor, not adopted yet; recorded when an answer kept earlier reaches it.
type unprovenNonce struct {
	pending, next uint64
	recorded      bool
}

func (unprovenNonce) Error() string {
	return "the EVM treasury's pending nonce is above the gateway's next one and not proven spent"
}
func (unprovenNonce) Unwrap() error { return ErrExecutionNonceDrift }

// A deposit address's later leg whose pending count is above the cursor and not proven spent.
type nonceAheadOfCursor struct {
	next     uint64
	recorded bool
}

func (nonceAheadOfCursor) Error() string {
	return "the EVM sweep address's pending nonce is above the gateway's next one"
}
func (nonceAheadOfCursor) Unwrap() error { return ErrExecutionNonceDrift }

// The payout lane's rule for a count above the cursor (evmoutbound.ProveOutOfBandNonceSpent): proven by an answer equal
// to it at a canonical block at or below the reference, sunk below the followed reorg depth, while the reference shows
// the count too; for a deposit address, also by the scanner holding that many sends from it at or below that block.
// The proof found is returned proven or not: the hold keeps the reference's answer when there is none.
func proveSpentNonce(
	tx *gorm.DB, execution preparationExecutionRow, observation PendingNonceObservation, deposit bool,
) (*evmoutbound.AccountNonceAt, bool, error) {
	if observation.ConfirmedNonce == nil {
		return nil, false, nil
	}
	spent, sunk, err := evmoutbound.RecordedNonceProof(tx, execution.BlockchainID, execution.SourceAddress,
		observation.PendingNonce, observation.ReorgDepth, observation.ReferenceBlockPosition)
	if err != nil || !sunk || *observation.ConfirmedNonce != observation.PendingNonce {
		return spent, false, err
	}
	if deposit {
		var stored int64
		if err := tx.Raw(`
			SELECT count(*)
			  FROM chain_transactions AS sent
			  JOIN chain_blocks AS block
			    ON block.id = sent.inclusion_block_id AND block.blockchain_id = sent.blockchain_id
			   AND block.status = 'canonical' AND block.position <= ?
			 WHERE sent.blockchain_id = ? AND sent.sender_address = ?`,
			spent.BlockPosition, execution.BlockchainID, execution.SourceAddress).Scan(&stored).Error; err != nil {
			return spent, false, fmt.Errorf("count the EVM deposit address's stored sends: %w", err)
		}
		if stored < 0 || uint64(stored) != observation.PendingNonce {
			return spent, false, nil
		}
	}
	if err := evmoutbound.ProveOutOfBandNonceSpent(tx, execution.BlockchainID, execution.SourceAddress,
		observation.PendingNonce, spent, observation.ProviderID, *execution.LeaseOwner); err != nil {
		if errors.Is(err, evmoutbound.ErrNonceDrift) {
			return spent, false, nil
		}
		return spent, false, err
	}
	return spent, true, nil
}

// Unproven, the top-up waits under the treasury's drift.
func adoptSpentTreasuryNonce(
	tx *gorm.DB, execution preparationExecutionRow, observation PendingNonceObservation, cursor uint64,
) error {
	spent, proven, err := proveSpentNonce(tx, execution, observation, false)
	if err != nil {
		return err
	}
	if !proven {
		return unprovenNonce{pending: observation.PendingNonce, next: cursor, recorded: spent != nil}
	}
	// Adopted: the drift that named it is over.
	if err := tx.Exec(`
		DELETE FROM evm_treasury_nonce_drifts WHERE blockchain_id = ? AND address = ? AND pending_nonce <= ?::numeric`,
		execution.BlockchainID, execution.SourceAddress, strconv.FormatUint(observation.PendingNonce, 10)).Error; err != nil {
		return fmt.Errorf("clear the adopted EVM treasury nonce drift: %w", err)
	}
	return nil
}

// A deposit address's sends the cursor does not count (after a restore, the legs the old database sent past its point),
// adopted on the same proof under an audit row; unproven, the leg waits.
func adoptSpentDepositNonce(
	tx *gorm.DB, execution preparationExecutionRow, observation PendingNonceObservation, stateID uuid.UUID,
	cursor uint64,
) error {
	spent, proven, err := proveSpentNonce(tx, execution, observation, true)
	if err != nil {
		return err
	}
	if !proven {
		return nonceAheadOfCursor{next: cursor, recorded: spent != nil}
	}
	metadata, err := json.Marshal(map[string]any{
		"blockchain_id": execution.BlockchainID.String(), "address": execution.SourceAddress,
		"account_nonce": spent.Nonce, "proof_block_position": spent.BlockPosition, "proof_block_hash": spent.BlockHash,
		"followed_reorg_depth": spent.ReorgDepth, "provider": observation.ProviderID,
	})
	if err != nil {
		return fmt.Errorf("encode the EVM deposit nonce adoption's audit: %w", err)
	}
	if err := tx.Exec(`
		INSERT INTO audit_events (
			id, actor_type, actor_id, action, target_type, target_id, before_state, after_state, metadata, occurred_at
		) VALUES (?, ?, ?, 'evm_sweep.deposit_nonce_adopted', 'evm_account_nonce_state', ?,
		          jsonb_build_object('next_nonce', ?::numeric), jsonb_build_object('next_nonce', ?::numeric),
		          ?::jsonb, clock_timestamp())`,
		uuid.New(), models.AuditActorTypeWorker, *execution.LeaseOwner, stateID.String(),
		strconv.FormatUint(cursor, 10), strconv.FormatUint(observation.PendingNonce, 10), string(metadata),
	).Error; err != nil {
		return fmt.Errorf("audit the adopted EVM deposit nonce: %w", err)
	}
	return nil
}

// Monotonic cursor. A pending nonce above it is an out-of-band spend or a bad provider: fail closed until it is proven
// spent, since advancing would strand the address (the schema never lowers next_nonce).
func upsertPreparationNonceState(
	tx *gorm.DB,
	execution preparationExecutionRow,
	observation PendingNonceObservation,
) (uuid.UUID, error) {
	metadata, err := pendingNonceObservationMetadata(observation)
	if err != nil {
		return uuid.Nil, err
	}
	var current struct {
		ID        uuid.UUID `gorm:"column:id"`
		NextNonce string    `gorm:"column:next_nonce"`
	}
	existing := tx.Raw(`
		SELECT id, next_nonce::text AS next_nonce
		  FROM evm_account_nonce_states
		 WHERE blockchain_id = ? AND address = ?
		 FOR UPDATE
	`, execution.BlockchainID, execution.SourceAddress).Scan(&current)
	if existing.Error != nil {
		return uuid.Nil,
			fmt.Errorf("lock EVM sweep nonce state: %w", existing.Error)
	}
	// The nonce the allocation takes: the cursor, 0 before the address's first, as the payout lane counts it.
	next, first := uint64(0), existing.RowsAffected == 0
	if !first {
		cursor, err := strconv.ParseUint(current.NextNonce, 10, 64)
		if err != nil {
			return uuid.Nil, ErrExecutionConflict
		}
		next = cursor
	}
	switch {
	case execution.Kind == "gas_top_up":
		if observation.PendingNonce > next {
			if err := adoptSpentTreasuryNonce(tx, execution, observation, next); err != nil {
				return uuid.Nil, err
			}
			next = observation.PendingNonce
		}
		if observation.ConfirmedNonce != nil && *observation.ConfirmedNonce > next {
			return uuid.Nil, nextNonceTaken{next: next, confirmed: *observation.ConfirmedNonce,
				position: observation.ReferenceBlockPosition, read: true}
		}
		// An answer kept earlier showing that nonce taken holds too, the reference unread included.
		kept, err := evmoutbound.KeptAnswerPast(tx, execution.BlockchainID, execution.SourceAddress, next)
		if err != nil {
			return uuid.Nil, err
		}
		if kept != nil {
			return uuid.Nil, nextNonceTaken{next: next, confirmed: kept.Nonce, position: kept.BlockPosition}
		}
	case first && canonicalLowerSweepAddress(execution.SourceAddress):
		// A deposit address's first leg signs at its count only where its nonce at the reference shows the same.
		if observation.ConfirmedNonce == nil || *observation.ConfirmedNonce != observation.PendingNonce {
			return uuid.Nil, unprovenFirstNonce{}
		}
		next = observation.PendingNonce
	case observation.PendingNonce > next:
		if err := adoptSpentDepositNonce(tx, execution, observation, current.ID, next); err != nil {
			return uuid.Nil, err
		}
	}

	pendingNonce := strconv.FormatUint(observation.PendingNonce, 10)
	var state struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	result := tx.Raw(`
		INSERT INTO evm_account_nonce_states (
			id, blockchain_id, address, next_nonce, observed_pending_nonce,
			observed_at, observed_block_position, version, metadata
		) VALUES (
			?, ?, ?, ?::numeric, ?::numeric, ?, ?, 0, ?::jsonb
		)
		ON CONFLICT (blockchain_id, address) DO UPDATE
		   SET next_nonce = GREATEST(
		           evm_account_nonce_states.next_nonce,
		           EXCLUDED.observed_pending_nonce
		       ),
		       observed_pending_nonce = GREATEST(
		           evm_account_nonce_states.observed_pending_nonce,
		           EXCLUDED.observed_pending_nonce
		       ),
		       observed_at = GREATEST(
		           evm_account_nonce_states.observed_at,
		           EXCLUDED.observed_at
		       ),
		       observed_block_position = CASE
		           WHEN EXCLUDED.observed_block_position IS NULL
		               THEN evm_account_nonce_states.observed_block_position
		           WHEN evm_account_nonce_states.observed_block_position IS NULL
		               THEN EXCLUDED.observed_block_position
		           ELSE GREATEST(
		               evm_account_nonce_states.observed_block_position,
		               EXCLUDED.observed_block_position
		           )
		       END,
		       version = evm_account_nonce_states.version + 1,
		       metadata = EXCLUDED.metadata,
		       updated_at = clock_timestamp()
		RETURNING id
	`, deriveNonceStateID(execution.BlockchainID, execution.SourceAddress),
		execution.BlockchainID, execution.SourceAddress,
		pendingNonce, pendingNonce, observation.ObservedAt,
		observation.ReferenceBlockPosition, metadata).Scan(&state)
	if result.Error != nil {
		return uuid.Nil,
			fmt.Errorf("upsert EVM sweep nonce state: %w", result.Error)
	}
	if result.RowsAffected != 1 || state.ID == uuid.Nil {
		return uuid.Nil, ErrExecutionConflict
	}
	return state.ID, nil
}

// An existing withdrawal-created row keeps its own id.
func deriveNonceStateID(blockchainID uuid.UUID, address string) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(
		"fiatless:evm:nonce-state:v1:"+blockchainID.String()+":"+address,
	))
}

// The trigger assigns nonce and fence; the writer has no grant on those columns, so never name them.
func insertPreparationNonceAllocation(
	tx *gorm.DB,
	ids deterministicExecutionIDs,
	lease PreparationLease,
	execution preparationExecutionRow,
	nonceStateID uuid.UUID,
	observation PendingNonceObservation,
) (*uint64, int64, error) {
	metadata, err := pendingNonceObservationMetadata(observation)
	if err != nil {
		return nil, 0, err
	}
	var allocated struct {
		Nonce                  string `gorm:"column:nonce"`
		AllocationFencingToken int64  `gorm:"column:allocation_fencing_token"`
	}
	result := tx.Raw(`
		INSERT INTO evm_sweep_nonce_allocations (
			id, nonce_state_id, blockchain_id, address,
			evm_sweep_leg_execution_id, execution_fencing_token,
			generation, allocated_by, status, metadata
		) VALUES (
			?, ?, ?, ?, ?, ?, 1, ?, 'allocated', ?::jsonb
		)
		RETURNING nonce::text AS nonce, allocation_fencing_token
	`, ids.NonceAllocationID, nonceStateID, execution.BlockchainID,
		execution.SourceAddress, lease.ExecutionID, lease.FencingToken,
		lease.Owner, metadata).Scan(&allocated)
	if err := requireOneRow(
		result, "insert sweep nonce allocation", ErrExecutionConflict,
	); err != nil {
		return nil, 0, err
	}
	if allocated.AllocationFencingToken <= 0 {
		return nil, 0, ErrExecutionConflict
	}
	// NULL is legitimate: only a 0x address gets a nonce; account-model allocations just hold the lane.
	if allocated.Nonce == "" {
		return nil, allocated.AllocationFencingToken, nil
	}
	nonce, err := strconv.ParseUint(allocated.Nonce, 10, 64)
	if err != nil {
		return nil, 0, ErrExecutionConflict
	}
	return &nonce, allocated.AllocationFencingToken, nil
}

func pendingNonceObservationMetadata(
	observation PendingNonceObservation,
) (string, error) {
	headBaseFee := ""
	if observation.HeadBaseFeeAtomic != nil {
		headBaseFee = observation.HeadBaseFeeAtomic.String()
	}
	encoded, err := json.Marshal(struct {
		Source                 string `json:"source"`
		BlockParameter         string `json:"block_parameter"`
		ProviderID             string `json:"provider_id"`
		PendingNonce           string `json:"pending_nonce"`
		ObservedAt             string `json:"observed_at"`
		BlockchainID           string `json:"blockchain_id"`
		EIP155ChainID          int64  `json:"eip155_chain_id"`
		SourceAddress          string `json:"source_address"`
		CheckpointID           string `json:"checkpoint_id"`
		CheckpointVersion      int64  `json:"checkpoint_version"`
		ReferenceBlockID       string `json:"reference_block_id"`
		ReferenceBlockPosition int64  `json:"reference_block_position"`
		ReferenceBlockHash     string `json:"reference_block_hash"`
		HeadBaseFeeAtomic      string `json:"head_base_fee_atomic,omitempty"`
	}{
		Source:                 "eth_getTransactionCount",
		BlockParameter:         "pending",
		ProviderID:             observation.ProviderID,
		PendingNonce:           strconv.FormatUint(observation.PendingNonce, 10),
		ObservedAt:             observation.ObservedAt.UTC().Format(time.RFC3339Nano),
		BlockchainID:           observation.BlockchainID.String(),
		EIP155ChainID:          observation.EIP155ChainID,
		SourceAddress:          observation.SourceAddress,
		CheckpointID:           observation.CheckpointID.String(),
		CheckpointVersion:      observation.CheckpointVersion,
		ReferenceBlockID:       observation.ReferenceBlockID.String(),
		ReferenceBlockPosition: observation.ReferenceBlockPosition,
		ReferenceBlockHash:     observation.ReferenceBlockHash,
		HeadBaseFeeAtomic:      headBaseFee,
	})
	if err != nil {
		return "", ErrExecutionConflict
	}
	return string(encoded), nil
}

type signedIntentRow struct {
	Protocol         string
	Serializer       string
	ProtocolIdentity []byte
	TxHash           string
	WireBytes        []byte
	SHA256           [sha256.Size]byte
	KeyReference     string
	KeyVersion       string
	SignedAt         time.Time
}

func insertPreparationSignedIntent(
	tx *gorm.DB,
	ids deterministicExecutionIDs,
	lease PreparationLease,
	intent signedIntentRow,
) error {
	digest := intent.SHA256
	result := tx.Exec(`
		INSERT INTO evm_sweep_signed_transaction_intents (
			id, evm_sweep_leg_execution_id, evm_sweep_nonce_allocation_id,
			evm_sweep_item_id, blockchain_id, signing_generation,
			execution_fencing_token, protocol, protocol_identity, tx_hash,
			signed_transaction_bytes, signed_transaction_sha256, serializer,
			signer_key_reference, signer_key_version, signed_by, signed_at
		) VALUES (
			?, ?, ?, ?, ?, 1, ?, ?, ?::jsonb, ?, ?, ?, ?, ?, ?, ?, ?
		)
	`, ids.SignedIntentID, lease.ExecutionID, ids.NonceAllocationID,
		lease.ItemID, lease.BlockchainID, lease.FencingToken,
		intent.Protocol, string(intent.ProtocolIdentity), intent.TxHash,
		intent.WireBytes, digest[:], intent.Serializer, intent.KeyReference,
		intent.KeyVersion, lease.Owner, intent.SignedAt)
	return requireOneRow(result, "insert signed sweep intent", ErrExecutionConflict)
}

func markPreparationNonceSigned(
	tx *gorm.DB,
	ids deterministicExecutionIDs,
	lease PreparationLease,
	signedAt time.Time,
) error {
	result := tx.Exec(`
		UPDATE evm_sweep_nonce_allocations
		   SET status = 'signed', signed_at = ?, updated_at = clock_timestamp()
		 WHERE id = ? AND evm_sweep_leg_execution_id = ?
		   AND blockchain_id = ? AND execution_fencing_token = ?
		   AND allocated_by = ? AND status = 'allocated'
	`, signedAt, ids.NonceAllocationID, lease.ExecutionID,
		lease.BlockchainID, lease.FencingToken, lease.Owner)
	return requireOneRow(
		result, "mark EVM sweep nonce allocation signed", ErrExecutionLeaseLost,
	)
}

// Worker identity and fence are copied from the leased row in SQL, so a stale Go value cannot forge them.
func insertPreparationBroadcastAttempt(
	tx *gorm.DB,
	ids deterministicExecutionIDs,
	lease PreparationLease,
	observation PendingNonceObservation,
	startedAt time.Time,
) error {
	result := tx.Exec(`
		INSERT INTO evm_sweep_broadcast_attempts (
			id, signed_transaction_intent_id, evm_sweep_leg_execution_id,
			blockchain_id, attempt_number, attempt_token,
			execution_fencing_token, provider, worker_id, status,
			safe_context, started_at, created_at, updated_at
		)
		SELECT ?, ?, execution.id, execution.blockchain_id, 1, ?,
		       execution.lease_fencing_token, ?, execution.lease_owner,
		       'started',
		       '{"exact_persisted_bytes":true,"phase":"prepared_no_send"}'::jsonb,
		       ?, ?, ?
		  FROM evm_sweep_leg_executions AS execution
		 WHERE execution.id = ? AND execution.blockchain_id = ?
		   AND execution.status = 'signing'
		   AND execution.lease_owner = ?
		   AND execution.lease_fencing_token = ?
		   AND execution.lease_expires_at > clock_timestamp()
	`, ids.BroadcastAttemptID, ids.SignedIntentID, ids.BroadcastAttemptToken,
		observation.ProviderID, startedAt, startedAt, startedAt,
		lease.ExecutionID, lease.BlockchainID, lease.Owner, lease.FencingToken)
	return requireOneRow(
		result, "insert EVM sweep broadcast attempt", ErrExecutionLeaseLost,
	)
}

type referenceSignedAttemptEvidence struct {
	SignedAt               time.Time
	NonceStateID           uuid.UUID
	AllocationFencingToken int64
}

type referenceSignedAttempt struct {
	family     string
	providerID string
	// SignedAt is left for the database clock inside the transaction.
	intent signedIntentRow
	// Written between the signed intent and the allocation's 'signed' mark, where the schema guards expect it.
	sidecar func(tx *gorm.DB) error
}

// Write order is the schema guards' read order; the nonce-state FOR UPDATE (shared with withdrawals)
// serialises two workers on one address. No execution status here: reclaim keys off these rows.
func persistReferenceSignedAttempt(
	tx *gorm.DB,
	ids deterministicExecutionIDs,
	lease PreparationLease,
	execution preparationExecutionRow,
	chain referenceSignedAttempt,
) (referenceSignedAttemptEvidence, error) {
	// No pending nonce on these chains: zero passes the CHECKs and GREATEST() leaves a real cursor alone.
	observation := PendingNonceObservation{
		PendingNonce:  0,
		BlockchainID:  execution.BlockchainID,
		SourceAddress: execution.SourceAddress,
		ProviderID:    chain.providerID,
	}

	nonceStateID, err := upsertPreparationNonceState(tx, execution, observation)
	if err != nil {
		return referenceSignedAttemptEvidence{}, err
	}
	nonce, allocationFence, err := insertPreparationNonceAllocation(
		tx, ids, lease, execution, nonceStateID, observation,
	)
	if err != nil {
		return referenceSignedAttemptEvidence{}, err
	}
	if nonce != nil {
		return referenceSignedAttemptEvidence{}, fmt.Errorf(
			"%w: %s sweep allocation was assigned nonce %d",
			ErrExecutionConflict, chain.family, *nonce,
		)
	}
	if allocationFence <= 0 {
		return referenceSignedAttemptEvidence{}, ErrExecutionConflict
	}

	// Database clock: the intent and sidecar CHECK their timestamps against created_at.
	signedAt, err := loadPlanningDatabaseTime(tx)
	if err != nil {
		return referenceSignedAttemptEvidence{}, err
	}
	chain.intent.SignedAt = signedAt

	if err := insertPreparationSignedIntent(tx, ids, lease, chain.intent); err != nil {
		return referenceSignedAttemptEvidence{}, err
	}
	if err := chain.sidecar(tx); err != nil {
		return referenceSignedAttemptEvidence{}, err
	}
	if err := markPreparationNonceSigned(tx, ids, lease, signedAt); err != nil {
		return referenceSignedAttemptEvidence{}, err
	}
	if err := insertPreparationBroadcastAttempt(
		tx, ids, lease, observation, signedAt,
	); err != nil {
		return referenceSignedAttemptEvidence{}, err
	}
	return referenceSignedAttemptEvidence{
		SignedAt:               signedAt,
		NonceStateID:           nonceStateID,
		AllocationFencingToken: allocationFence,
	}, nil
}

// Never re-sign: a retry returns the exact persisted bytes, not a second signature.
func loadPersistedSweepAttempt(
	tx *gorm.DB,
	lease PreparationLease,
	ids deterministicExecutionIDs,
) (PreparedSweepAttempt, bool, error) {
	var row struct {
		IntentID                uuid.UUID `gorm:"column:intent_id"`
		AllocationID            uuid.UUID `gorm:"column:allocation_id"`
		NonceStateID            uuid.UUID `gorm:"column:nonce_state_id"`
		AllocationFencingToken  int64     `gorm:"column:allocation_fencing_token"`
		Nonce                   string    `gorm:"column:nonce"`
		ExecutionFencingToken   int64     `gorm:"column:execution_fencing_token"`
		TxHash                  string    `gorm:"column:tx_hash"`
		SignedTransactionBytes  []byte    `gorm:"column:signed_transaction_bytes"`
		SignedTransactionSHA256 []byte    `gorm:"column:signed_transaction_sha256"`
		SignerKeyReference      string    `gorm:"column:signer_key_reference"`
		SignerKeyVersion        string    `gorm:"column:signer_key_version"`
		Serializer              string    `gorm:"column:serializer"`
		ProtocolIdentity        string    `gorm:"column:protocol_identity"`
		SignedAt                time.Time `gorm:"column:signed_at"`
		AttemptID               uuid.UUID `gorm:"column:attempt_id"`
		AttemptToken            uuid.UUID `gorm:"column:attempt_token"`
		AttemptNumber           int       `gorm:"column:attempt_number"`
		Provider                string    `gorm:"column:provider"`
		StartedAt               time.Time `gorm:"column:started_at"`
	}
	result := tx.Raw(`
		SELECT intent.id AS intent_id,
		       allocation.id AS allocation_id,
		       allocation.nonce_state_id,
		       allocation.allocation_fencing_token,
		       allocation.nonce::text AS nonce,
		       intent.execution_fencing_token, intent.tx_hash,
		       intent.signed_transaction_bytes, intent.signed_transaction_sha256,
		       intent.signer_key_reference, intent.signer_key_version,
		       intent.serializer, intent.protocol_identity::text AS protocol_identity,
		       intent.signed_at,
		       attempt.id AS attempt_id, attempt.attempt_token,
		       attempt.attempt_number, attempt.provider, attempt.started_at
		  FROM evm_sweep_signed_transaction_intents AS intent
		  JOIN evm_sweep_nonce_allocations AS allocation
		    ON allocation.id = intent.evm_sweep_nonce_allocation_id
		   AND allocation.evm_sweep_leg_execution_id = intent.evm_sweep_leg_execution_id
		   AND allocation.blockchain_id = intent.blockchain_id
		  JOIN evm_sweep_broadcast_attempts AS attempt
		    ON attempt.signed_transaction_intent_id = intent.id
		   AND attempt.evm_sweep_leg_execution_id = intent.evm_sweep_leg_execution_id
		   AND attempt.blockchain_id = intent.blockchain_id
		   AND attempt.reconciliation_case_id IS NULL
		 WHERE intent.evm_sweep_leg_execution_id = ?
		   AND intent.evm_sweep_item_id = ?
		   AND intent.blockchain_id = ?
		   AND intent.signing_generation = 1
	`, lease.ExecutionID, lease.ItemID, lease.BlockchainID).Scan(&row)
	if result.Error != nil {
		return PreparedSweepAttempt{}, false,
			fmt.Errorf("load persisted EVM sweep attempt: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return PreparedSweepAttempt{}, false, nil
	}
	nonce, err := strconv.ParseUint(row.Nonce, 10, 64)
	if err != nil || row.IntentID != ids.SignedIntentID ||
		row.AllocationID != ids.NonceAllocationID ||
		row.AttemptID != ids.BroadcastAttemptID ||
		row.AttemptToken != ids.BroadcastAttemptToken ||
		row.Serializer != evmSweepSerializer ||
		len(row.SignedTransactionSHA256) != sha256.Size {
		return PreparedSweepAttempt{}, false, ErrExecutionRecovery
	}
	var protocolIdentity evmoutbound.ProtocolIdentity
	if err := json.Unmarshal([]byte(row.ProtocolIdentity), &protocolIdentity); err != nil {
		return PreparedSweepAttempt{}, false, ErrExecutionRecovery
	}
	attempt := PreparedSweepAttempt{
		ExecutionID:            lease.ExecutionID,
		ExecutionFencingToken:  row.ExecutionFencingToken,
		NonceStateID:           row.NonceStateID,
		NonceAllocationID:      row.AllocationID,
		AllocationFencingToken: row.AllocationFencingToken,
		Nonce:                  nonce,
		SignedIntentID:         row.IntentID,
		BroadcastAttemptID:     row.AttemptID,
		BroadcastAttemptToken:  row.AttemptToken,
		AttemptNumber:          row.AttemptNumber,
		ProviderID:             row.Provider,
		TxHash:                 row.TxHash,
		SignerKeyReference:     row.SignerKeyReference,
		SignerKeyVersion:       row.SignerKeyVersion,
		SignedAt:               row.SignedAt.UTC(),
		BroadcastStartedAt:     row.StartedAt.UTC(),
		signedTransactionBytes: row.SignedTransactionBytes,
	}
	copy(attempt.SignedTransactionSHA256[:], row.SignedTransactionSHA256)
	attempt.ProtocolIdentity = protocolIdentity
	return attempt, true, nil
}

func normalizeExecutionPostgresError(err error) error {
	var postgresError *pgconn.PgError
	if !errors.As(err, &postgresError) {
		return nil
	}
	switch postgresError.Code {
	case "40001":
		return ErrExecutionLeaseLost
	case "22003":
		return ErrExecutionNonceLimit
	// Transient: they say nothing about persisted evidence, so they are retried.
	case "40P01", "55P03", "57014", "53300", "53400",
		"08000", "08003", "08006", "08001", "08004":
		return ErrExecutionUnavailable
	case "23505":
		switch postgresError.ConstraintName {
		case "uq_evm_outbound_nonce_lane_one_nonterminal",
			"uq_evm_outbound_address_lane",
			"uq_evm_sweep_nonce_allocations_one_nonterminal":
			return ErrExecutionLaneBusy
		}
		return ErrExecutionConflict
	case "23503", "23514", "55000":
		return ErrExecutionConflict
	}
	return nil
}

// Lock order (session, item, execution, plan, custody) must match ClaimPreparation or it deadlocks.
type preparationAuthority struct {
	Item      lockedExecutionItem
	Execution preparationExecutionRow
	Policy    AssetPolicy
	Evidence  executionPlanEvidence
	Custody   executionCustodyRow
	Identity  SourceSignerIdentity
}

func lockPreparationAuthority(
	tx *gorm.DB,
	policies PolicySet,
	lease PreparationLease,
	session reservationSessionRow,
	preIdentity SourceSignerIdentity,
	signedAlready bool,
) (preparationAuthority, error) {
	item, err := lockPreparationItem(tx, session, lease.ItemID)
	if err != nil {
		return preparationAuthority{}, err
	}
	execution, err := lockLiveSigningExecution(tx, lease)
	if err != nil {
		return preparationAuthority{}, err
	}
	policy, err := lockExecutionAuthority(tx, policies, session)
	if err != nil {
		return preparationAuthority{}, err
	}
	evidence, err := lockPreparationPlan(tx, session, item)
	if err != nil {
		return preparationAuthority{}, err
	}
	if !samePreparationExecution(execution, session, item, evidence) ||
		execution.PlanGeneration != lease.PlanGeneration ||
		evidence.planID() != lease.PlanID ||
		execution.SourceAddress != lease.SourceAddress {
		return preparationAuthority{}, ErrExecutionConflict
	}
	custody, err := lockExecutionCustody(tx, session, item)
	if err != nil {
		return preparationAuthority{}, err
	}
	identity, err := custody.sourceSignerIdentity(session, evidence.signerRole())
	if err != nil {
		return preparationAuthority{}, err
	}
	// A signer is valid only for the identity it was resolved against; compared whole.
	if !signedAlready && identity != preIdentity {
		return preparationAuthority{}, ErrCustodyIdentity
	}
	return preparationAuthority{
		Item: item, Execution: execution, Policy: policy,
		Evidence: evidence, Custody: custody, Identity: identity,
	}, nil
}
