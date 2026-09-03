package evmsweep

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"strings"
	"time"

	"fiatless/internal/evmoutbound"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const maxExecutionLeaseDuration = 5 * time.Minute

var (
	ErrNoPreparation       = errors.New("no eligible EVM sweep preparation")
	ErrExecutionLeaseLost  = errors.New("EVM sweep execution lease lost")
	ErrExecutionConflict   = errors.New("EVM sweep execution conflicts with persisted evidence")
	ErrExecutionLaneBusy   = errors.New("EVM sweep nonce lane is already active")
	ErrExecutionNonceLimit = errors.New("EVM sweep account nonce is exhausted")
	// ErrExecutionNonceDrift means the node reports a pending nonce ahead of the
	// database cursor for a source only this system may spend, so an
	// out-of-band spend or a mispointed provider must be reviewed before
	// signing.
	ErrExecutionNonceDrift = errors.New(
		"EVM sweep account nonce drifted ahead of its database cursor",
	)
	// ErrExecutionUnavailable means the database refused the attempt for a
	// transient reason (deadlock, lock or statement timeout, lost connection).
	// No durable evidence conclusion may be drawn from it; retry instead.
	ErrExecutionUnavailable = errors.New(
		"EVM sweep execution is temporarily unavailable",
	)
	ErrExecutionSigning       = errors.New("EVM sweep signing failed")
	ErrExecutionRecovery      = errors.New("EVM sweep recovery conflicts with persisted evidence")
	ErrDependentTopUpDeferred = errors.New(
		"EVM sweep dependent gas top-up execution is deferred",
	)
)

// ExecutionStore owns the durable EVM sweep boundary from a reserved plan to
// immutable signed evidence. It never broadcasts a transaction.
type ExecutionStore struct {
	db       *gorm.DB
	policies PolicySet
	// resolver, tronResolver, solanaResolver and xrplResolver are per-family, and
	// exactly one is set. A store serves one chain family, so a lease that
	// reached the wrong Prepare path finds a nil resolver and refuses rather than
	// being handed a signer that cannot sign for it.
	resolver       SourceSignerResolver
	tronResolver   TronSourceSignerResolver
	solanaResolver SolanaSourceSignerResolver
	xrplResolver   XRPLSourceSignerResolver
}

func (ExecutionStore) String() string {
	return "<EVM sweep execution store>"
}

func (store ExecutionStore) GoString() string {
	return store.String()
}

func (ExecutionStore) MarshalJSON() ([]byte, error) {
	return []byte(`{"type":"ExecutionStore","redacted":true}`), nil
}

func NewExecutionStore(
	db *gorm.DB,
	policies PolicySet,
	resolver SourceSignerResolver,
) (*ExecutionStore, error) {
	if db == nil {
		return nil, errors.New("EVM sweep execution store requires a database")
	}
	if nilInterface(resolver) {
		return nil, errors.New("EVM sweep execution store requires a source signer resolver")
	}
	return &ExecutionStore{db: db, policies: policies, resolver: resolver}, nil
}

// NewTronExecutionStore builds a store for the Tron lane.
//
// The two resolvers are separate fields with exactly one set, rather than one
// field holding a union. A store serves one family, and each Prepare path asserts
// its own resolver is present — so a Tron lease reaching the EVM path finds a nil
// resolver and refuses, instead of being handed a signer that cannot sign for it.
func NewTronExecutionStore(
	db *gorm.DB,
	policies PolicySet,
	resolver TronSourceSignerResolver,
) (*ExecutionStore, error) {
	if db == nil {
		return nil, errors.New("Tron sweep execution store requires a database")
	}
	if nilInterface(resolver) {
		return nil, errors.New("Tron sweep execution store requires a source signer resolver")
	}
	return &ExecutionStore{db: db, policies: policies, tronResolver: resolver}, nil
}

// NewSolanaExecutionStore builds a store for the Solana consolidation lane.
//
// One resolver, called twice per consolidation — once for the treasury fee payer
// and once for the deposit-wallet authority. See SolanaSourceSignerResolver for
// why the role travels inside the identity rather than in a second interface.
func NewSolanaExecutionStore(
	db *gorm.DB,
	policies PolicySet,
	resolver SolanaSourceSignerResolver,
) (*ExecutionStore, error) {
	if db == nil {
		return nil, errors.New("Solana sweep execution store requires a database")
	}
	if nilInterface(resolver) {
		return nil, errors.New("Solana sweep execution store requires a source signer resolver")
	}
	return &ExecutionStore{db: db, policies: policies, solanaResolver: resolver}, nil
}

// NewXRPLExecutionStore builds a store for the XRPL consolidation lane.
//
// One resolver, called once per consolidation. An XRPL Payment names one
// account, which signs it and burns its fee; the treasury is only the
// destination, so unlike Solana there is no second key to resolve.
func NewXRPLExecutionStore(
	db *gorm.DB,
	policies PolicySet,
	resolver XRPLSourceSignerResolver,
) (*ExecutionStore, error) {
	if db == nil {
		return nil, errors.New("XRPL sweep execution store requires a database")
	}
	if nilInterface(resolver) {
		return nil, errors.New("XRPL sweep execution store requires a source signer resolver")
	}
	return &ExecutionStore{db: db, policies: policies, xrplResolver: resolver}, nil
}

// nilInterface reports whether an interface value is nil, including the case
// where it holds a typed nil pointer. A typed-nil dependency passes an
// `== nil` check and then panics on first use, so every constructor here
// screens its dependencies through this.
func nilInterface(value any) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map,
		reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}

// PreparationLease is the database-fenced ownership token for exactly one
// immutable native or one-leg ERC-20 transfer.
type PreparationLease struct {
	ExecutionID  uuid.UUID
	SessionID    uuid.UUID
	ItemID       uuid.UUID
	ProjectID    uuid.UUID
	BlockchainID uuid.UUID
	ChainAssetID uuid.UUID

	PlanID         uuid.UUID
	PlanGeneration int64
	// PlanLegID is uuid.Nil for a native transfer and the immutable leg ID for
	// a one-leg ERC-20 transfer. A value avoids exposing mutable lease identity
	// through a caller-owned pointer.
	PlanLegID  uuid.UUID
	LegOrdinal int16
	// Kind is the execution row's own leg kind. It decides which key signs:
	// 'gas_top_up' is signed by the treasury, everything else by the deposit
	// wallet. SourceAddress is the signing address either way.
	Kind          string
	SourceAddress string
	// Namespace is the chain family this lease belongs to, taken from
	// chain_runtime_identities when the lease was claimed. It exists so
	// SourceAddress can be validated against the shape its own chain uses: the
	// address alone cannot say which family it belongs to, and a check that
	// accepted either shape would let a Tron lease carry an EVM address.
	Namespace string

	Owner        string
	FencingToken int64
	AttemptCount int
	MaxAttempts  int
	AcquiredAt   time.Time
	ExpiresAt    time.Time
}

// PendingNonceObservation is the secret-free result of
// eth_getTransactionCount(address, "pending") immediately before preparation.
type PendingNonceObservation struct {
	PendingNonce           uint64
	BlockchainID           uuid.UUID
	EIP155ChainID          int64
	SourceAddress          string
	CheckpointID           uuid.UUID
	CheckpointVersion      int64
	ReferenceBlockID       uuid.UUID
	ReferenceBlockPosition int64
	ReferenceBlockHash     string
	ObservedAt             time.Time
	ProviderID             string
	// HeadBaseFeeAtomic is the base fee of the node's head block when the
	// pending nonce was read; zero on a chain that has none, nil when it was
	// not observed. It decides whether a leg's fee ceiling can still be
	// admitted -- see feeCeilingAdmits.
	HeadBaseFeeAtomic *big.Int
}

// PreparedSweepAttempt is the durable no-send result. Bytes are copied at the
// boundary so callers cannot mutate the persisted transaction.
type PreparedSweepAttempt struct {
	ExecutionID             uuid.UUID
	ExecutionFencingToken   int64
	NonceStateID            uuid.UUID
	NonceAllocationID       uuid.UUID
	AllocationFencingToken  int64
	Nonce                   uint64
	SignedIntentID          uuid.UUID
	BroadcastAttemptID      uuid.UUID
	BroadcastAttemptToken   uuid.UUID
	AttemptNumber           int
	ProviderID              string
	TxHash                  string
	SignedTransactionSHA256 [sha256.Size]byte
	ProtocolIdentity        evmoutbound.ProtocolIdentity
	SignerKeyReference      string
	SignerKeyVersion        string
	SignedAt                time.Time
	BroadcastStartedAt      time.Time

	signedTransactionBytes []byte
}

func (attempt PreparedSweepAttempt) SignedTransactionBytes() []byte {
	return bytes.Clone(attempt.signedTransactionBytes)
}

func (attempt PreparedSweepAttempt) String() string {
	return fmt.Sprintf(
		"PreparedSweepAttempt{ExecutionID:%s Nonce:%d TxHash:%q SignedTransactionSHA256:%s SignedTransactionBytes:<redacted>}",
		attempt.ExecutionID,
		attempt.Nonce,
		attempt.TxHash,
		hex.EncodeToString(attempt.SignedTransactionSHA256[:]),
	)
}

func (attempt PreparedSweepAttempt) GoString() string {
	return attempt.String()
}

func (attempt PreparedSweepAttempt) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		ExecutionID             uuid.UUID                    `json:"execution_id"`
		ExecutionFencingToken   int64                        `json:"execution_fencing_token"`
		NonceStateID            uuid.UUID                    `json:"nonce_state_id"`
		NonceAllocationID       uuid.UUID                    `json:"nonce_allocation_id"`
		AllocationFencingToken  int64                        `json:"allocation_fencing_token"`
		Nonce                   uint64                       `json:"nonce"`
		SignedIntentID          uuid.UUID                    `json:"signed_intent_id"`
		BroadcastAttemptID      uuid.UUID                    `json:"broadcast_attempt_id"`
		BroadcastAttemptToken   uuid.UUID                    `json:"broadcast_attempt_token"`
		AttemptNumber           int                          `json:"attempt_number"`
		ProviderID              string                       `json:"provider_id"`
		TxHash                  string                       `json:"tx_hash"`
		SignedTransactionSHA256 string                       `json:"signed_transaction_sha256"`
		ProtocolIdentity        evmoutbound.ProtocolIdentity `json:"protocol_identity"`
		SignerKeyReference      string                       `json:"signer_key_reference"`
		SignerKeyVersion        string                       `json:"signer_key_version"`
		SignedAt                time.Time                    `json:"signed_at"`
		BroadcastStartedAt      time.Time                    `json:"broadcast_started_at"`
	}{
		ExecutionID:             attempt.ExecutionID,
		ExecutionFencingToken:   attempt.ExecutionFencingToken,
		NonceStateID:            attempt.NonceStateID,
		NonceAllocationID:       attempt.NonceAllocationID,
		AllocationFencingToken:  attempt.AllocationFencingToken,
		Nonce:                   attempt.Nonce,
		SignedIntentID:          attempt.SignedIntentID,
		BroadcastAttemptID:      attempt.BroadcastAttemptID,
		BroadcastAttemptToken:   attempt.BroadcastAttemptToken,
		AttemptNumber:           attempt.AttemptNumber,
		ProviderID:              attempt.ProviderID,
		TxHash:                  attempt.TxHash,
		SignedTransactionSHA256: hex.EncodeToString(attempt.SignedTransactionSHA256[:]),
		ProtocolIdentity:        attempt.ProtocolIdentity,
		SignerKeyReference:      attempt.SignerKeyReference,
		SignerKeyVersion:        attempt.SignerKeyVersion,
		SignedAt:                attempt.SignedAt,
		BroadcastStartedAt:      attempt.BroadcastStartedAt,
	})
}

func validatePreparedSweepAttempt(
	attempt PreparedSweepAttempt,
	lease PreparationLease,
	identity SourceSignerIdentity,
	input PersistedTransferInput,
) error {
	ids, ok := deriveExecutionIDs(lease.ItemID, lease.PlanID, lease.PlanLegID)
	if !ok || !validPreparationLease(lease) ||
		attempt.ExecutionID != lease.ExecutionID ||
		attempt.ExecutionID != ids.ExecutionID ||
		attempt.ExecutionFencingToken != lease.FencingToken ||
		attempt.NonceStateID == uuid.Nil ||
		attempt.NonceAllocationID != ids.NonceAllocationID ||
		attempt.AllocationFencingToken <= 0 ||
		attempt.SignedIntentID != ids.SignedIntentID ||
		attempt.BroadcastAttemptID != ids.BroadcastAttemptID ||
		attempt.BroadcastAttemptToken != ids.BroadcastAttemptToken ||
		attempt.AttemptNumber != 1 ||
		!validObservationProvider(attempt.ProviderID) ||
		len(attempt.signedTransactionBytes) == 0 ||
		attempt.SignedAt.IsZero() ||
		attempt.BroadcastStartedAt.Before(attempt.SignedAt) ||
		attempt.SignedAt.Before(lease.AcquiredAt) ||
		!validSignerKeyReference(attempt.SignerKeyReference) ||
		!validSignerKeyVersion(attempt.SignerKeyVersion) {
		return ErrExecutionConflict
	}
	request, expected, ok := persistedTransferRequest(identity, input, attempt.Nonce)
	if !ok || attempt.ProtocolIdentity != expected {
		return ErrExecutionConflict
	}
	_, err := evmoutbound.VerifyPersistedSignedTransaction(
		evmoutbound.PersistedSignedTransactionEvidence{
			WireBytes:        attempt.SignedTransactionBytes(),
			TxHash:           attempt.TxHash,
			SHA256:           attempt.SignedTransactionSHA256,
			ProtocolIdentity: attempt.ProtocolIdentity,
		},
		identity.SourceAddress,
		request,
	)
	if err != nil {
		return ErrExecutionConflict
	}
	return nil
}

type deterministicExecutionIDs struct {
	ExecutionID           uuid.UUID
	NonceAllocationID     uuid.UUID
	SignedIntentID        uuid.UUID
	BroadcastAttemptID    uuid.UUID
	BroadcastAttemptToken uuid.UUID
	ReconciliationCaseID  uuid.UUID
}

func deriveExecutionIDs(
	itemID uuid.UUID,
	planID uuid.UUID,
	planLegID uuid.UUID,
) (deterministicExecutionIDs, bool) {
	if itemID == uuid.Nil || planID == uuid.Nil {
		return deterministicExecutionIDs{}, false
	}
	legIdentity := "native:0"
	if planLegID != uuid.Nil {
		legIdentity = planLegID.String()
	}
	executionID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(
		"fiatless:evm:sweep:execution:v1:"+
			itemID.String()+":"+planID.String()+":"+legIdentity,
	))
	allocationID := uuid.NewSHA1(executionID, []byte("nonce:1"))
	intentID := uuid.NewSHA1(executionID, []byte("intent:1"))
	attemptID := uuid.NewSHA1(intentID, []byte("attempt:1"))
	return deterministicExecutionIDs{
		ExecutionID:           executionID,
		NonceAllocationID:     allocationID,
		SignedIntentID:        intentID,
		BroadcastAttemptID:    attemptID,
		BroadcastAttemptToken: uuid.NewSHA1(attemptID, []byte("token")),
		ReconciliationCaseID:  uuid.NewSHA1(intentID, []byte("reconciliation:1")),
	}, true
}

func validPreparationLease(lease PreparationLease) bool {
	// The family decides the address shape. An unknown namespace fails here
	// rather than falling back to the EVM shape, because a fallback would make
	// an unsupported chain look like a well-formed EVM lease.
	profile, err := profileFor(lease.Namespace)
	if err != nil {
		return false
	}
	if lease.ExecutionID == uuid.Nil || lease.SessionID == uuid.Nil ||
		lease.ItemID == uuid.Nil || lease.ProjectID == uuid.Nil ||
		lease.BlockchainID == uuid.Nil || lease.ChainAssetID == uuid.Nil ||
		lease.PlanID == uuid.Nil || lease.PlanGeneration <= 0 ||
		!profile.canonicalStoredAddress(lease.SourceAddress) ||
		!validExecutionKind(lease.Kind) ||
		lease.Owner == "" || lease.Owner != strings.TrimSpace(lease.Owner) ||
		len(lease.Owner) > 255 || lease.FencingToken <= 0 ||
		lease.AttemptCount <= 0 || lease.MaxAttempts <= 0 ||
		lease.AttemptCount > lease.MaxAttempts || lease.AcquiredAt.IsZero() ||
		lease.ExpiresAt.IsZero() || !lease.ExpiresAt.After(lease.AcquiredAt) {
		return false
	}
	// Ordinal 0 is every native sweep and every one-leg ERC-20 sweep. Ordinal 1
	// exists only for the token transfer of a two-leg plan, which by definition
	// has a plan leg; a native lease can never reach it.
	if lease.LegOrdinal == 0 {
		return true
	}
	return lease.LegOrdinal == 1 && lease.PlanLegID != uuid.Nil
}

func validExecutionKind(kind string) bool {
	_, err := signerRoleForKind(kind)
	return err == nil
}

func normalizeExecutionNetworks(networkIDs []uuid.UUID) ([]uuid.UUID, error) {
	if len(networkIDs) == 0 {
		return nil, errors.New("EVM sweep execution network allowlist is required")
	}
	allowed := make([]uuid.UUID, 0, len(networkIDs))
	seen := make(map[uuid.UUID]struct{}, len(networkIDs))
	for _, networkID := range networkIDs {
		if networkID == uuid.Nil {
			return nil, errors.New("invalid EVM sweep execution network allowlist")
		}
		if _, duplicate := seen[networkID]; duplicate {
			continue
		}
		seen[networkID] = struct{}{}
		allowed = append(allowed, networkID)
	}
	return allowed, nil
}

func validPendingNonceObservation(observation PendingNonceObservation) bool {
	return observation.BlockchainID != uuid.Nil &&
		observation.EIP155ChainID > 0 &&
		canonicalLowerSweepAddress(observation.SourceAddress) &&
		observation.CheckpointID != uuid.Nil &&
		observation.CheckpointVersion > 0 &&
		observation.ReferenceBlockID != uuid.Nil &&
		observation.ReferenceBlockPosition >= 0 &&
		common.IsHexHash(observation.ReferenceBlockHash) &&
		common.HexToHash(observation.ReferenceBlockHash) != (common.Hash{}) &&
		observation.ReferenceBlockHash ==
			strings.ToLower(common.HexToHash(observation.ReferenceBlockHash).Hex()) &&
		!observation.ObservedAt.IsZero() &&
		validObservationProvider(observation.ProviderID)
}

func normalizeExecutionError(err error) error {
	if err == nil {
		return nil
	}
	// Return the stable sentinel itself, never a wrapped database/provider
	// message that may contain operational or secret-adjacent details.
	for _, sentinel := range []error{
		context.Canceled,
		context.DeadlineExceeded,
		ErrNoPreparation,
		ErrExecutionLeaseLost,
		ErrExecutionConflict,
		ErrExecutionLaneBusy,
		ErrExecutionNonceLimit,
		ErrExecutionNonceDrift,
		ErrExecutionUnavailable,
		ErrExecutionSigning,
		ErrExecutionRecovery,
		ErrDependentTopUpDeferred,
		// "Nothing to release" is an idle tick, not a conflict. Without these
		// two every idle expiry and unpreparable tick reported
		// ErrExecutionConflict, so a healthy lane failed every poll.
		ErrNoExpiredUnsentExecution,
		ErrNoExhaustedPreparation,
		// Replica-local policy absence and transient checkpoint
		// unavailability are retryable and must not be reported as durable
		// evidence conflicts.
		ErrPolicyUnavailable,
		ErrCheckpointUnavailable,
		ErrCustodyIdentity,
	} {
		if errors.Is(err, sentinel) {
			return sentinel
		}
	}
	if errors.Is(err, ErrEVMSweepSigningFailed) ||
		errors.Is(err, ErrSourceSignerMismatch) ||
		errors.Is(err, ErrInvalidSourceSignerIdentity) {
		return ErrExecutionSigning
	}
	if mapped := normalizeExecutionPostgresError(err); mapped != nil {
		return mapped
	}
	return ErrExecutionConflict
}
