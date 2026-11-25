package evmsweep

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type secretBearingExecutionResolver struct{ secret string }

func (secretBearingExecutionResolver) ResolveSourceSigner(
	context.Context,
	SourceSignerIdentity,
) (ResolvedSourceSigner, error) {
	return ResolvedSourceSigner{}, nil
}

func TestNewExecutionStoreRejectsNilDependencies(t *testing.T) {
	t.Parallel()
	t.Run("database", func(t *testing.T) {
		store, err := NewExecutionStore(nil, PolicySet{}, nil)
		if store != nil || err == nil || !strings.Contains(err.Error(), "database") {
			t.Fatalf("NewExecutionStore() = %#v, %v", store, err)
		}
	})

	t.Run("resolver", func(t *testing.T) {
		store, err := NewExecutionStore(&gorm.DB{}, PolicySet{}, nil)
		if store != nil || err == nil || !strings.Contains(err.Error(), "resolver") {
			t.Fatalf("NewExecutionStore() = %#v, %v", store, err)
		}
	})

	t.Run("typed nil resolver", func(t *testing.T) {
		var resolver *secretBearingExecutionResolver
		store, err := NewExecutionStore(&gorm.DB{}, PolicySet{}, resolver)
		if store != nil || err == nil || !strings.Contains(err.Error(), "resolver") {
			t.Fatalf("NewExecutionStore() = %#v, %v", store, err)
		}
	})
}

func TestExecutionStoreRejectsSubMicrosecondLease(t *testing.T) {
	t.Parallel()
	store, err := NewExecutionStore(
		&gorm.DB{},
		PolicySet{},
		secretBearingExecutionResolver{},
	)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := store.ClaimPreparation(
		context.Background(),
		"worker-1",
		time.Nanosecond,
		[]uuid.UUID{uuid.New()},
	)
	if lease != nil || err == nil ||
		err.Error() != "invalid EVM sweep preparation claim" {
		t.Fatalf("ClaimPreparation() = %+v, %v", lease, err)
	}
}

func TestExecutionStoreFormattingRedactsDependencies(t *testing.T) {
	t.Parallel()
	const sentinel = "mnemonic-or-key-manager-sentinel"
	store, err := NewExecutionStore(
		&gorm.DB{},
		PolicySet{},
		secretBearingExecutionResolver{secret: sentinel},
	)
	if err != nil {
		t.Fatal(err)
	}
	value := *store
	pointerJSON, err := json.Marshal(store)
	if err != nil {
		t.Fatal(err)
	}
	valueJSON, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	for name, rendered := range map[string]string{
		"pointer-percent-v":      fmt.Sprintf("%v", store),
		"pointer-percent-plus-v": fmt.Sprintf("%+v", store),
		"pointer-percent-hash-v": fmt.Sprintf("%#v", store),
		"value-percent-v":        fmt.Sprintf("%v", value),
		"value-percent-plus-v":   fmt.Sprintf("%+v", value),
		"value-percent-hash-v":   fmt.Sprintf("%#v", value),
		"pointer-json":           string(pointerJSON),
		"value-json":             string(valueJSON),
	} {
		if strings.Contains(rendered, sentinel) {
			t.Fatalf("%s leaked resolver state: %s", name, rendered)
		}
	}
}

func TestNormalizeExecutionNetworks(t *testing.T) {
	t.Parallel()
	first := uuid.New()
	second := uuid.New()

	normalized, err := normalizeExecutionNetworks([]uuid.UUID{first, second, first})
	if err != nil {
		t.Fatalf("normalizeExecutionNetworks() error = %v", err)
	}
	if len(normalized) != 2 || normalized[0] != first || normalized[1] != second {
		t.Fatalf("normalizeExecutionNetworks() = %v, want [%s %s]", normalized, first, second)
	}

	for _, testCase := range []struct {
		name     string
		networks []uuid.UUID
		want     string
	}{
		{name: "empty", want: "EVM sweep execution network allowlist is required"},
		{
			name:     "nil network",
			networks: []uuid.UUID{first, uuid.Nil},
			want:     "invalid EVM sweep execution network allowlist",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := normalizeExecutionNetworks(testCase.networks)
			if err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("normalizeExecutionNetworks() error = %v, want %q", err, testCase.want)
			}
		})
	}
}

func TestValidPreparationLeaseNativeAndOneLegShapes(t *testing.T) {
	t.Parallel()
	acquiredAt := time.Unix(1_700_000_000, 0).UTC()
	base := PreparationLease{
		ExecutionID:    uuid.New(),
		SessionID:      uuid.New(),
		ItemID:         uuid.New(),
		BlockchainID:   uuid.New(),
		ChainAssetID:   uuid.New(),
		PlanID:         uuid.New(),
		PlanGeneration: 1,
		Kind:           "native_transfer",
		SourceAddress:  "0x52908400098527886e0f7030069857d2e4169ee7",
		Namespace:      EIP155Profile.Namespace,
		Owner:          "worker-1",
		FencingToken:   1,
		AttemptCount:   1,
		MaxAttempts:    2,
		AcquiredAt:     acquiredAt,
		ExpiresAt:      acquiredAt.Add(time.Minute),
	}
	legID := uuid.New()

	tests := []struct {
		name  string
		lease PreparationLease
		valid bool
	}{
		{name: "native", lease: base, valid: true},
		{
			name: "one leg",
			lease: func() PreparationLease {
				lease := base
				lease.PlanLegID = legID
				return lease
			}(),
			valid: true,
		},
		{
			name: "native nonzero ordinal",
			lease: func() PreparationLease {
				lease := base
				lease.LegOrdinal = 1
				return lease
			}(),
		},
		{
			// Ordinal 1 is the token leg of a two-leg ERC-20 plan; the gas top-up is ordinal 0.
			name:  "two leg token transfer at ordinal one",
			valid: true,
			lease: func() PreparationLease {
				lease := base
				lease.Kind = "token_transfer"
				lease.PlanLegID = legID
				lease.LegOrdinal = 1
				return lease
			}(),
		},
		{
			name: "ordinal one without a plan leg",
			lease: func() PreparationLease {
				lease := base
				lease.LegOrdinal = 1
				return lease
			}(),
		},
		{
			name: "ordinal beyond the two legs a plan can have",
			lease: func() PreparationLease {
				lease := base
				lease.PlanLegID = legID
				lease.LegOrdinal = 2
				return lease
			}(),
		},
		{
			name: "unknown execution kind",
			lease: func() PreparationLease {
				lease := base
				lease.Kind = "wire_transfer"
				return lease
			}(),
		},
		{
			name:  "tron lease with a base58check address",
			valid: true,
			lease: func() PreparationLease {
				lease := base
				lease.Namespace = TronProfile.Namespace
				lease.SourceAddress = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
				return lease
			}(),
		},
		{
			// Fails closed both ways: an address shape alone cannot say which chain it spends on.
			name: "tron namespace carrying an EVM address",
			lease: func() PreparationLease {
				lease := base
				lease.Namespace = TronProfile.Namespace
				return lease
			}(),
		},
		{
			name: "EVM namespace carrying a base58check address",
			lease: func() PreparationLease {
				lease := base
				lease.SourceAddress = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
				return lease
			}(),
		},
		{
			name: "no namespace at all",
			lease: func() PreparationLease {
				lease := base
				lease.Namespace = ""
				return lease
			}(),
		},
		{
			name: "an unsupported family with a well-formed EVM address",
			lease: func() PreparationLease {
				lease := base
				lease.Namespace = "bip122"
				return lease
			}(),
		},
		{
			name: "missing execution kind",
			lease: func() PreparationLease {
				lease := base
				lease.Kind = ""
				return lease
			}(),
		},
		{
			name: "missing acquired time",
			lease: func() PreparationLease {
				lease := base
				lease.AcquiredAt = time.Time{}
				return lease
			}(),
		},
		{
			name: "nonpositive lease window",
			lease: func() PreparationLease {
				lease := base
				lease.ExpiresAt = lease.AcquiredAt
				return lease
			}(),
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			if got := validPreparationLease(testCase.lease); got != testCase.valid {
				t.Fatalf("validPreparationLease() = %t, want %t", got, testCase.valid)
			}
		})
	}
}

func TestDeriveExecutionIDsIsDomainSeparatedAndDeterministic(t *testing.T) {
	t.Parallel()
	itemID := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	planID := uuid.MustParse("22222222-2222-2222-2222-222222222222")
	legID := uuid.MustParse("33333333-3333-3333-3333-333333333333")

	native, ok := deriveExecutionIDs(itemID, planID, uuid.Nil)
	if !ok {
		t.Fatal("derive native execution IDs failed")
	}
	replay, ok := deriveExecutionIDs(itemID, planID, uuid.Nil)
	if !ok || replay != native {
		t.Fatalf("native execution IDs are not deterministic: first=%+v replay=%+v", native, replay)
	}
	token, ok := deriveExecutionIDs(itemID, planID, legID)
	if !ok || token.ExecutionID == native.ExecutionID {
		t.Fatalf("leg identity did not separate execution IDs: native=%s token=%s",
			native.ExecutionID, token.ExecutionID)
	}
	values := []uuid.UUID{
		native.ExecutionID,
		native.NonceAllocationID,
		native.SignedIntentID,
		native.BroadcastAttemptID,
		native.BroadcastAttemptToken,
		native.ReconciliationCaseID,
	}
	seen := make(map[uuid.UUID]struct{}, len(values))
	for _, value := range values {
		if value == uuid.Nil {
			t.Fatal("derived nil execution evidence ID")
		}
		if _, duplicate := seen[value]; duplicate {
			t.Fatalf("derived execution evidence ID was reused: %s", value)
		}
		seen[value] = struct{}{}
	}
	if _, ok := deriveExecutionIDs(uuid.Nil, planID, uuid.Nil); ok {
		t.Fatal("deriveExecutionIDs accepted nil item ID")
	}
	if _, ok := deriveExecutionIDs(itemID, uuid.Nil, uuid.Nil); ok {
		t.Fatal("deriveExecutionIDs accepted nil plan ID")
	}
}

func TestValidPendingNonceObservation(t *testing.T) {
	t.Parallel()
	valid := PendingNonceObservation{
		PendingNonce:           ^uint64(0),
		BlockchainID:           uuid.New(),
		EIP155ChainID:          8453,
		SourceAddress:          "0x52908400098527886e0f7030069857d2e4169ee7",
		CheckpointID:           uuid.New(),
		CheckpointVersion:      7,
		ReferenceBlockID:       uuid.New(),
		ReferenceBlockPosition: 4_500_000,
		ReferenceBlockHash:     "0x1111111111111111111111111111111111111111111111111111111111111111",
		ObservedAt:             time.Unix(1_700_000_000, 0).UTC(),
		ProviderID:             "rpc-1",
	}

	tests := []struct {
		name        string
		observation PendingNonceObservation
		valid       bool
	}{
		{
			name:        "complete",
			observation: valid,
			valid:       true,
		},
		{
			name: "zero block position",
			observation: func() PendingNonceObservation {
				observation := valid
				observation.ReferenceBlockPosition = 0
				return observation
			}(),
			valid: true,
		},
		{
			name: "negative block position",
			observation: func() PendingNonceObservation {
				observation := valid
				observation.ReferenceBlockPosition = -1
				return observation
			}(),
		},
		{
			name: "invalid provider",
			observation: func() PendingNonceObservation {
				observation := valid
				observation.ProviderID = "RPC-1"
				return observation
			}(),
		},
		{
			name: "missing checkpoint",
			observation: func() PendingNonceObservation {
				observation := valid
				observation.CheckpointID = uuid.Nil
				return observation
			}(),
		},
		{
			name: "future-unvalidated timestamp shape",
			observation: func() PendingNonceObservation {
				observation := valid
				observation.ObservedAt = time.Time{}
				return observation
			}(),
		},
		{
			name: "the deepest reorg a bigint holds",
			observation: func() PendingNonceObservation {
				observation := valid
				observation.ReorgDepth = math.MaxInt64
				return observation
			}(),
			valid: true,
		},
		{
			// It would reach the proof's sinking test as a negative depth, sinking every block.
			name: "a reorg depth past a bigint",
			observation: func() PendingNonceObservation {
				observation := valid
				observation.ReorgDepth = math.MaxInt64 + 1
				return observation
			}(),
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			if got := validPendingNonceObservation(testCase.observation); got != testCase.valid {
				t.Fatalf("validPendingNonceObservation() = %t, want %t", got, testCase.valid)
			}
		})
	}
}

func TestNormalizeExecutionErrorReturnsSecretFreeSentinel(t *testing.T) {
	t.Parallel()
	const sensitive = "provider-credential-sentinel"
	got := normalizeExecutionError(fmt.Errorf(
		"%s: %w",
		sensitive,
		ErrExecutionConflict,
	))
	if got != ErrExecutionConflict || strings.Contains(got.Error(), sensitive) {
		t.Fatalf("normalizeExecutionError() = %v", got)
	}
}

func TestPreparedSweepAttemptSignedTransactionBytesReturnsDefensiveCopy(t *testing.T) {
	t.Parallel()
	attempt := PreparedSweepAttempt{signedTransactionBytes: []byte{1, 2, 3}}

	first := attempt.SignedTransactionBytes()
	first[0] = 9
	second := attempt.SignedTransactionBytes()

	if bytes.Equal(first, second) || !bytes.Equal(second, []byte{1, 2, 3}) {
		t.Fatalf("SignedTransactionBytes() returned mutable bytes: first=%v second=%v", first, second)
	}
}

func TestPreparedSweepAttemptFormattingRedactsSignedBytes(t *testing.T) {
	t.Parallel()
	const sentinel = "do-not-leak-signed-wire"
	attempt := PreparedSweepAttempt{
		ExecutionID:            uuid.New(),
		signedTransactionBytes: []byte(sentinel),
	}

	encoded, err := json.Marshal(attempt)
	if err != nil {
		t.Fatalf("marshal prepared attempt: %v", err)
	}
	for name, rendered := range map[string]string{
		"percent-v":      fmt.Sprintf("%v", attempt),
		"percent-plus-v": fmt.Sprintf("%+v", attempt),
		"percent-hash-v": fmt.Sprintf("%#v", attempt),
		"json":           string(encoded),
	} {
		if strings.Contains(rendered, sentinel) ||
			strings.Contains(rendered, fmt.Sprint([]byte(sentinel))) {
			t.Fatalf("%s leaked signed wire bytes: %s", name, rendered)
		}
	}
}
