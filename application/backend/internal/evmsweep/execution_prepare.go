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

	"fiatless/internal/evmoutbound"
	"fiatless/internal/models"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// evmSweepSerializer labels the exact encoder used for the persisted wire
// bytes. It matches the withdrawal outbound serializer because both paths use
// the same go-ethereum binary marshaller.
const evmSweepSerializer = "evm-go-ethereum-binary-v1"

// executionCustodyRow is the current database custody identity for one reserved
// sweep item. Every value is read under the preparation locks so a wallet
// cannot be re-pointed between admission and signing.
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
	// Derived from Reference in Go; zero off EIP-155.
	ChainID int64
	// The treasury's own wallet row. A gas top-up is signed by the treasury,
	// not by the deposit wallet, and its provenance must be read from the
	// database rather than assumed to be index 0 — persisting a treasury spend
	// under a customer's wallet identity would be silently wrong forever.
	// Nullable: only a gas top-up is signed by the treasury, so only a gas
	// top-up requires the row to exist. Requiring it for every sweep would
	// invent a new failure mode for the paths that never touch it.
	TreasuryWalletID             *uuid.UUID `gorm:"column:treasury_wallet_id"`
	TreasuryWalletIndex          *int64     `gorm:"column:treasury_wallet_index"`
	TreasuryWalletDerivationPath *string    `gorm:"column:treasury_derivation_path"`
}

// PrepareSignedAttempt converts one leased preparation into durable signed
// evidence. In a single fenced transaction it re-proves the lease, re-resolves
// every immutable input, allocates the shared account nonce, re-derives and
// verifies the source signer, signs the immutable plan with that exact nonce,
// and commits the immutable signed intent plus one started broadcast attempt.
//
// It performs no node call: the pending-nonce observation is taken by the
// caller before the transaction opens. It never broadcasts, never consumes the
// fee reservation, and never posts to the ledger. A retry under the same lease
// replays the persisted evidence instead of signing a second transaction.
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

	// The signer is resolved BEFORE the fenced transaction opens. The production
	// resolver re-derives the wallet through the registry, which issues its own
	// query on a separate pooled connection with an uncancellable context;
	// running that while holding the shared nonce cursor and the address-lane
	// advisory lock lets concurrent workers exhaust the pool and self-deadlock.
	// The transaction below re-reads the same custody row under locks and
	// refuses to sign if anything drifted.
	//
	// Two cheap preflight reads keep key material out of requests that cannot
	// sign: one for a lease that is already lost, one for evidence that already
	// exists and must be replayed rather than re-signed. Neither is
	// authoritative; the transaction re-proves both.
	live, err := s.leaseIsLive(ctx, lease)
	if err != nil {
		return nil, normalizeExecutionError(err)
	}
	if !live {
		return nil, ErrExecutionLeaseLost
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
		// Lock order matches ClaimPreparation exactly - session, then item,
		// then execution - so the two paths cannot deadlock against each other.
		session, err := lockReservationSessionForItem(tx, lease.ItemID)
		if err != nil {
			return err
		}
		if session.SessionID != lease.SessionID ||
			session.Status != models.EVMSweepSessionStatusPlanned {
			return ErrExecutionLeaseLost
		}
		authority, err := lockPreparationAuthority(
			tx, s.policies, lease, session, preIdentity, signedAlready,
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
			// The preflight saw evidence that is not here under locks. Never
			// sign without a signer resolved for this exact identity; retry.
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
		// The dependent token leg's ceiling is the one number its evidence
		// cannot refresh; whether the chain has moved past it is decided here,
		// before any nonce is allocated or byte signed.
		if leg := evidence.erc20Leg; leg != nil && leg.DependsOnLegID != nil &&
			!feeCeilingAdmits(*leg, observation.HeadBaseFeeAtomic) {
			return ErrExecutionConflict
		}
		if err := validatePendingNonceObservationAuthority(
			observation,
			execution,
			custody,
			reference,
			referenceBlock,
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

		// An EVM allocation always carries a nonce: ck_..._nonce_by_shape requires
		// one for a 0x address. A nil here would mean the trigger disagreed with
		// the address shape, which is a corrupt lane rather than a lost race.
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
	if err != nil {
		return nil, normalizeExecutionError(err)
	}
	return &attempt, nil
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
	freshness := planningFreshness{
		databaseNow:       databaseNow,
		referencePosition: referenceBlock.Position,
		policy:            policy,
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
		if result.RowsAffected != 1 ||
			observation.ID != plan.BalanceObservationID ||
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
		if err := validateCanonicalPreparationObservation(
			tx,
			session.BlockchainID,
			observation.BlockID,
			observation.BlockPosition,
			observation.BlockHash,
		); err != nil {
			return err
		}
		if err := validatePlanningObservationFreshness(
			freshness,
			observation.ObservedAt,
			observation.BlockPosition,
		); err != nil {
			return ErrExecutionConflict
		}
		if err := nativePlanQuoteFreshness(
			plan,
			nativePlanClaim{Freshness: freshness},
		); err != nil {
			return ErrExecutionConflict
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
	if err := validateCanonicalPreparationObservation(
		tx,
		session.BlockchainID,
		observation.BlockID,
		observation.BlockPosition,
		observation.BlockHash,
	); err != nil {
		return err
	}
	// The dependent token leg of a two-leg plan is the one case where the plan's
	// own evidence CANNOT be fresh, by construction. See
	// validateDependentTokenLegEvidence for what replaces it.
	if evidence.erc20Leg.DependsOnLegID != nil {
		return validateDependentTokenLegEvidence(
			tx, session, item, plan, *evidence.erc20Leg, reference, referenceBlock,
			observation, freshness,
		)
	}
	if err := validatePlanningObservationFreshness(
		freshness,
		observation.ObservedAt,
		observation.BlockPosition,
	); err != nil {
		return ErrExecutionConflict
	}
	if err := erc20PlanQuoteFreshness(
		erc20PlanEvidence{
			plan: plan,
			legs: []models.EVMSweepERC20PlanLeg{*evidence.erc20Leg},
		},
		erc20PlanClaim{Freshness: freshness},
	); err != nil {
		return ErrExecutionConflict
	}
	return nil
}

// validateDependentTokenLegEvidence re-proves a two-leg ERC-20 sweep's token
// transfer against a balance observation taken AFTER its gas top-up settled.
//
// # Why the plan's own freshness cannot be used here
//
// A two-leg plan exists because the deposit wallet cannot pay for its own token
// transfer, so the treasury tops it up first. The token leg may only be created
// once that top-up is SETTLED — confirmed on chain and posted — which takes at
// minimum a confirmation, in practice minutes. The plan's fee quote is bounded
// by ProviderQuoteMaxAge (one minute at the absolute maximum, 15s by default)
// and its balance observation by ObservationMaxAge. Both have therefore expired
// before the token leg can be claimed at all, so applying them here refuses
// every two-leg sweep, permanently, with treasury gas already sitting in a
// customer's deposit wallet and the fee hold pinned active forever. Nothing
// reports it: the claim simply keeps failing as an ordinary conflict.
//
// # Why re-quoting is NOT the answer, and re-observing is
//
// The quote's job in the signed bytes is `max_fee_per_gas`, which under EIP-1559
// is a CEILING, not a price: the chain charges base fee plus tip, so a ceiling
// quoted ten minutes ago costs exactly the same as one quoted now. And the
// ceiling is the one number that may not move: the top-up delivered precisely
// this leg's `maximum_fee_atomic` and the fee hold was sized to the plan's
// aggregate, so a re-quote is bounded above by the original in both directions —
// a higher one is unpayable and unheld, a lower one changes nothing that is
// actually charged. What CAN have changed is whether the chain still admits the
// ceiling at all: an EIP-1559 node refuses bytes whose max_fee_per_gas is below
// the head's base fee, and an EVM leg has no expiry exit -- a signed EVM
// transaction is valid forever, so the expired-unsent reaper can never fire on
// it and the exhausted-preparation exit requires that nothing was signed. So
// PrepareSignedAttempt compares the ceiling against the head base fee the
// worker read with the pending nonce (feeCeilingAdmits) BEFORE signing: a leg
// the chain has moved past burns a preparation attempt, not bytes, and once its
// budget is spent TerminaliseExhaustedPreparation releases the hold and skips
// the item, so a later session re-plans the address at today's prices.
//
// What genuinely may have changed is whether the money is still there. So this
// requires a NEWER observation of the same address, inside the ordinary
// observation window, and proves from it that:
//
//   - the source can pay this leg's maximum fee, i.e. the top-up actually
//     arrived and nothing has spent it since; and
//   - the source still holds at least the token amount the plan will move.
//
// Balances are read as min(confirmed effects, node) exactly as planning reads
// them, so a wrong-and-high node answer and a lagging ledger both fail closed.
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
		return fmt.Errorf(
			"lock dependent ERC-20 EVM sweep leg observation: %w", result.Error,
		)
	}
	if result.RowsAffected != 1 || observation.ID == uuid.Nil ||
		// A re-observation, not the one the plan was built from.
		observation.ID == planned.ID ||
		observation.BlockPosition < planned.BlockPosition ||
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
		return ErrExecutionConflict
	}
	if err := validateCanonicalPreparationObservation(
		tx,
		session.BlockchainID,
		observation.BlockID,
		observation.BlockPosition,
		observation.BlockHash,
	); err != nil {
		return err
	}
	if err := validatePlanningObservationFreshness(
		freshness,
		observation.ObservedAt,
		observation.BlockPosition,
	); err != nil {
		return ErrExecutionConflict
	}
	native := lowerAtomic(
		observation.ConfirmedEffectsNativeBalanceAtomic.Coefficient(),
		observation.NodeNativeBalanceAtomic.Coefficient(),
	)
	token := lowerAtomic(
		observation.ConfirmedEffectsTokenBalanceAtomic.Coefficient(),
		observation.NodeTokenBalanceAtomic.Coefficient(),
	)
	if native.Cmp(leg.MaximumFeeAtomic.Coefficient()) < 0 ||
		token.Cmp(plan.TokenAmountAtomic.Coefficient()) < 0 {
		return ErrExecutionConflict
	}
	return nil
}

// feeCeilingAdmits reports whether the network would still admit a leg's signed
// bytes at the head base fee: an EIP-1559 node refuses a transaction whose
// max_fee_per_gas is below the block's base fee, and a legacy-priced one whose
// gas_price is. The ceiling is the plan's own number and is never recomputed
// here; the only question is whether the chain has moved past it.
//
// No reading is not a zero reading. A caller that could not observe the head
// has no evidence the bytes are admissible, and a leg signed on none is exactly
// the wedge this exists to prevent. An EVM leg prices by gas or it is not an
// EVM leg, so any other fee mode is refused too.
func feeCeilingAdmits(leg models.EVMSweepERC20PlanLeg, headBaseFee *big.Int) bool {
	var ceiling *big.Int
	switch leg.FeeMode {
	case models.EVMSweepFeeModeEIP1559:
		ceiling = leg.MaxFeePerGasAtomic.Coefficient()
	case models.EVMSweepFeeModeLegacy:
		ceiling = leg.LegacyGasPriceAtomic.Coefficient()
	default:
		return false
	}
	return headBaseFee != nil && headBaseFee.Sign() >= 0 &&
		ceiling.Cmp(headBaseFee) >= 0
}

func validateCanonicalPreparationObservation(
	tx *gorm.DB,
	blockchainID uuid.UUID,
	blockID uuid.UUID,
	blockPosition int64,
	blockHash string,
) error {
	block, err := lockNativeObservationBlock(
		tx,
		blockchainID,
		blockPosition,
		common.HexToHash(blockHash),
	)
	if err != nil {
		return ErrExecutionConflict
	}
	if block.ID != blockID || block.BlockHash != strings.ToLower(blockHash) {
		return ErrExecutionConflict
	}
	return nil
}

func validatePendingNonceObservationAuthority(
	observation PendingNonceObservation,
	execution preparationExecutionRow,
	custody executionCustodyRow,
	reference nativeObservationReference,
	referenceBlock nativeObservationBlock,
	databaseNow time.Time,
	policy AssetPolicy,
) error {
	// The observation is a pending-nonce reading for the account that will
	// spend. For a gas top-up that account is the treasury, so binding it to
	// the deposit wallet's custody address would be self-contradictory —
	// execution.SourceAddress is already the treasury on that row.
	custodySigningAddress := custody.SourceAddress
	if execution.Kind == "gas_top_up" {
		custodySigningAddress = custody.TreasuryAddress
	}
	if execution.LeaseAcquiredAt == nil ||
		observation.BlockchainID != execution.BlockchainID ||
		// Both sides are plain int64 here -- a pending-nonce reading is not a
		// persisted row -- and both are zero off EIP-155, so this is a direct
		// comparison rather than the nullable-fence helper.
		observation.EIP155ChainID != custody.ChainID ||
		observation.SourceAddress != execution.SourceAddress ||
		observation.SourceAddress != custodySigningAddress ||
		observation.CheckpointID != reference.CheckpointID ||
		observation.CheckpointVersion != reference.CheckpointVersion ||
		observation.ReferenceBlockID != referenceBlock.ID ||
		observation.ReferenceBlockPosition != referenceBlock.Position ||
		observation.ReferenceBlockHash != strings.ToLower(referenceBlock.BlockHash) ||
		databaseNow.IsZero() ||
		observation.ObservedAt.After(databaseNow) ||
		observation.ObservedAt.Before(execution.LeaseAcquiredAt.UTC()) ||
		policy.ObservationMaxAge <= 0 ||
		databaseNow.Sub(observation.ObservedAt) > policy.ObservationMaxAge {
		return ErrExecutionConflict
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
		       project_id, blockchain_id, chain_asset_id, fee_reservation_id,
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

// leaseIsLive is a non-authoritative check that the caller still owns a signing
// lease, used only to avoid resolving key material for a doomed request.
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

// hasSignedIntent is a non-authoritative check for committed signed evidence,
// used only to skip signer resolution when this call will replay.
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

// loadCustodyIdentity reads the custody identity outside any transaction so the
// signer can be resolved before the fenced transaction opens. The result is
// advisory: the transaction re-reads the same row under locks and compares.
func (s *ExecutionStore) loadCustodyIdentity(
	ctx context.Context,
	lease PreparationLease,
) (SourceSignerIdentity, error) {
	custody, err := readExecutionCustody(
		s.db.WithContext(ctx), lease.ItemID, lease.SessionID,
		lease.ProjectID, lease.BlockchainID, lease.ChainAssetID, false,
	)
	if err != nil {
		return SourceSignerIdentity{}, err
	}
	role, err := signerRoleForKind(lease.Kind)
	if err != nil {
		return SourceSignerIdentity{}, err
	}
	// The lease's frozen source is the signing address, which for a gas top-up
	// is the treasury rather than the deposit wallet.
	expectedSource := custody.SourceAddress
	if role == SignerRoleTreasury {
		expectedSource = custody.TreasuryAddress
	}
	if expectedSource != lease.SourceAddress {
		return SourceSignerIdentity{}, ErrCustodyIdentity
	}
	return custody.identity(lease.ProjectID, lease.BlockchainID, role)
}

// lockExecutionCustody re-reads the wallet chain that owns the frozen source
// address under the preparation locks. It mirrors the planner custody join so
// signing cannot admit a wallet the planner would have rejected.
func lockExecutionCustody(
	tx *gorm.DB,
	session reservationSessionRow,
	item lockedExecutionItem,
) (executionCustodyRow, error) {
	custody, err := readExecutionCustody(
		tx, item.ItemID, session.SessionID, session.ProjectID,
		session.BlockchainID, session.ChainAssetID, true,
	)
	if err != nil {
		return executionCustodyRow{}, err
	}
	if custody.SourceAddress != item.SourceAddress ||
		custody.DerivationPath != item.DerivationPath {
		return executionCustodyRow{}, ErrCustodyIdentity
	}
	// The custody row carries the family it was read under, so the equality this
	// gate applies comes from the chain rather than from the caller.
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
	itemID, sessionID, projectID, blockchainID, chainAssetID uuid.UUID,
	lock bool,
) (executionCustodyRow, error) {
	clause := ""
	if lock {
		// `treasury` is deliberately absent: it is the nullable side of an outer
		// join, which Postgres refuses to lock. The row it points at is
		// immutable wallet derivation evidence, and `metadata` — which supplies
		// the main_wallet address the join keys on — is locked here.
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
		   AND deposit.project_id = item.project_id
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
		 WHERE item.id = ? AND item.session_id = ? AND item.project_id = ?
		   AND item.blockchain_id = ? AND item.chain_asset_id = ?
		   AND deposit.status = 'active'
		   AND deposit.history_sync_status = 'completed'
		   AND deposit.history_sync_completed_at IS NOT NULL
	`+clause, itemID, sessionID, projectID, blockchainID, chainAssetID).
		Scan(&custody)
	if result.Error != nil {
		return executionCustodyRow{},
			fmt.Errorf("read EVM sweep execution custody: %w", result.Error)
	}
	custody.ChainID, err = profile.chainIDFrom(custody.Reference)
	if err != nil {
		return executionCustodyRow{}, err
	}
	// `ChainID > 0` was a family assumption disguised as a sanity check. The
	// requirement is that the fence is present exactly when the family has one:
	// a Tron custody row with a non-zero fence would be a row claiming an
	// EIP-155 replay commitment on a chain that has none.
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
	return custody.identity(session.ProjectID, session.BlockchainID, role)
}

// signerRoleForKind maps an execution's leg kind to the key that must sign it.
// A gas top-up is paid by the treasury; everything else is spent from the
// customer's own deposit wallet.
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

// identity derives the exact secret-free identity handed to the resolver. The
// BIP-44 coin type and index come from the stored derivation path, and the
// reconstructed path must equal it exactly, so a non-canonical stored path
// fails closed.
//
// The role decides which wallet row is read. This is the single place where a
// role is bound to an address, because nothing downstream can check it: the
// resolver only proves "the key at this index derives to this address", which
// is true of the treasury and of a deposit wallet alike.
func (custody executionCustodyRow) identity(
	projectID uuid.UUID,
	blockchainID uuid.UUID,
	role SignerRole,
) (SourceSignerIdentity, error) {
	storedPath, storedIndex, signingAddress, walletID := custody.DerivationPath,
		custody.WalletIndex, custody.SourceAddress, custody.WalletID
	if role == SignerRoleTreasury {
		// The treasury must be a real, persisted wallet at index 0 of this same
		// wallet meta. Falling back to a hardcoded index would sign correctly
		// and then attribute a treasury spend to a customer's wallet forever.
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
		ProjectID:       projectID,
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
	// The family comes from the custody row's own runtime identity, never from
	// the shape of the values: readExecutionCustody already resolved the profile
	// to decide whether a replay fence should be present at all, and asking a
	// second source here is how the two drift apart.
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

// executionTransferInput binds the immutable plan to the current database
// authority. Treasury and token-contract values come from live rows, never
// from the plan being signed, so drift is detected inside the signer.
func executionTransferInput(
	session reservationSessionRow,
	item lockedExecutionItem,
	custody executionCustodyRow,
	evidence executionPlanEvidence,
) (PersistedTransferInput, bool) {
	authority := SweepExecutionAuthority{
		ProjectID:       item.ProjectID,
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
	// The signing boundary needs the complete leg set, not just the leg being
	// signed: the aggregate fee rule spans both legs of a two-leg plan, and the
	// top-up's amount is only checkable against its sibling's fee.
	return PersistedTransferInput{
		Authority: authority,
		ERC20: &PersistedERC20Transfer{
			Plan:           *evidence.erc20Plan,
			Legs:           evidence.legSet(),
			SigningOrdinal: evidence.erc20Leg.Ordinal,
		},
	}, true
}

// upsertPreparationNonceState bootstraps or advances the shared nonce cursor
// from the caller's pending-nonce observation. The statement mirrors the proven
// withdrawal upsert exactly: the cursor and the observed height are monotonic,
// a NULL height never erases a recorded one, and provider attribution is
// refreshed. Both families write this one row, so its evidence must survive
// either writer.
//
// Unlike a treasury address, a deposit source is only ever spent by this
// system, so a node pending nonce ABOVE the database cursor means an
// out-of-band spend or a mispointed provider. Advancing the cursor on that
// evidence would strand the address permanently, because the schema refuses to
// lower next_nonce and the signed allocation keeps holding the lane, so the
// discrepancy fails closed instead. A first observation for an address the
// system has never signed for is still trusted; that is the only source of
// truth available at bootstrap.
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
	if existing.RowsAffected == 1 {
		cursor, err := strconv.ParseUint(current.NextNonce, 10, 64)
		if err != nil {
			return uuid.Nil, ErrExecutionConflict
		}
		if observation.PendingNonce > cursor {
			return uuid.Nil, ErrExecutionNonceDrift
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

// deriveNonceStateID names the shared cursor after the account it belongs to,
// not after the execution that happens to create it first. The id is used only
// when this statement wins the insert; an existing withdrawal-created row keeps
// its own id and is returned unchanged.
func deriveNonceStateID(blockchainID uuid.UUID, address string) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(
		"fiatless:evm:nonce-state:v1:"+blockchainID.String()+":"+address,
	))
}

// insertPreparationNonceAllocation records the shared-lane nonce owner. The
// nonce and allocation fence are assigned by the migration-26 trigger from the
// locked state row; the sweep writer has no grant on those columns, so the
// statement must not name them.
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
	if result.Error != nil {
		return nil, 0, fmt.Errorf(
			"insert sweep nonce allocation: %w", result.Error,
		)
	}
	if result.RowsAffected != 1 {
		return nil, 0, ErrExecutionConflict
	}
	if allocated.AllocationFencingToken <= 0 {
		return nil, 0, ErrExecutionConflict
	}
	// A NULL nonce is a legitimate answer, not a failure. Migration 35 made the
	// trigger assign one only for an account-model address; on Tron the allocation
	// exists to hold the address lane and commits to no replay slot, so the
	// RETURNING clause yields SQL NULL and gorm leaves the string empty.
	//
	// Parsing unconditionally -- which this did -- turned every Tron allocation
	// into ErrExecutionConflict, reported as a lost race rather than as a chain
	// the parser did not expect.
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

// signedIntentRow is everything an intent row needs that is protocol-specific.
//
// It exists so the INSERT below is written ONCE. The column list, the
// signing_generation literal, the fencing token and the row-count check are the
// same on every chain, and validate_new_evm_sweep_signed_intent dispatches on
// the protocol column itself -- so a second copy of this statement for Tron would
// be a second place for the column list to drift from the trigger that reads it.
type signedIntentRow struct {
	// Protocol is the discriminator the migration-35 trigger dispatches on.
	Protocol string
	// Serializer names the exact encoder that produced the bytes, so a future
	// decoder knows how to read them.
	Serializer string
	// ProtocolIdentity is the already-marshalled JSONB document. For 'tron' the
	// trigger requires ref_block_number, expiration_ms and from_address.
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
	if result.Error != nil {
		return fmt.Errorf("insert signed sweep intent: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrExecutionConflict
	}
	return nil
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
	if result.Error != nil {
		return fmt.Errorf("mark EVM sweep nonce allocation signed: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrExecutionLeaseLost
	}
	return nil
}

// insertPreparationBroadcastAttempt copies the worker identity and fence out of
// the leased row inside the writing statement, so a Go-side stale value cannot
// forge attempt provenance.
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
	if result.Error != nil {
		return fmt.Errorf("insert EVM sweep broadcast attempt: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrExecutionLeaseLost
	}
	return nil
}

// loadPersistedSweepAttempt replays committed evidence for the same lease. V1
// never re-signs a prepared transfer, so a retry must return the exact
// persisted bytes rather than produce a second signature.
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
	// The persisted document is exactly this struct marshalled, so decoding it
	// back needs no field translation.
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

// normalizeExecutionPostgresError maps the exact SQLSTATEs the migration-26
// guards raise onto the package's typed sentinels. Without it every database
// refusal would collapse into a generic conflict.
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
	// Transient refusals carry no information about persisted evidence. This
	// path deliberately waits on the shared nonce cursor and an advisory lane
	// lock, so deadlocks and lock/statement timeouts are expected outcomes and
	// must be retried rather than reported as an evidence conflict.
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

// preparationAuthority is every locked row that authorises one signing attempt.
//
// It exists so the LOCK ORDER is written once. The order here -- session, item,
// execution, then the plan and custody rows -- matches ClaimPreparation exactly,
// and that agreement is the only thing stopping the two paths deadlocking against
// each other under concurrency. A second signing path that re-derived this
// sequence would be one transposition away from a deadlock that appears only
// under load, so both paths take it from here instead.
//
// Nothing in this function is protocol-specific. What differs per chain is what a
// caller does with the result: an EVM path builds a typed transfer request from
// the evidence, a Tron path builds a Tron transaction. The locking, the identity
// derivation and the drift check are the same either way.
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
	// The resolved signer is only valid for the identity it was resolved against;
	// any drift since then fails closed instead of signing. The comparison is a
	// whole-struct one, which is why every field of SourceSignerIdentity must stay
	// comparable -- a pointer or slice field would make this compile and stop
	// detecting drift.
	if !signedAlready && identity != preIdentity {
		return preparationAuthority{}, ErrCustodyIdentity
	}
	return preparationAuthority{
		Item: item, Execution: execution, Policy: policy,
		Evidence: evidence, Custody: custody, Identity: identity,
	}, nil
}
