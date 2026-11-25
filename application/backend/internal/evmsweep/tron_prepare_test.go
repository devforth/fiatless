package evmsweep

import (
	"errors"
	"strings"
	"testing"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/tronoutbound"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
)

// tronRequestFixture's plan, execution and signer agree; each test breaks exactly one agreement.
func tronRequestFixture(t *testing.T) (preparationAuthority, ResolvedTronSourceSigner) {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("generate a key: %v", err)
	}
	signer, err := tronoutbound.NewKeySigner(key)
	if err != nil {
		t.Fatalf("build a signer: %v", err)
	}
	resolved, err := NewResolvedTronSourceSigner(
		signer, "local://tron-sweep-source/a/b", "tron-address-v1",
	)
	if err != nil {
		t.Fatalf("wrap the signer: %v", err)
	}

	amount, err := ledger.ParseExactAmount("1500000")
	if err != nil {
		t.Fatalf("parse the amount: %v", err)
	}
	plan := &models.EVMSweepNativePlan{
		Outcome:            models.EVMSweepNativePlanOutcomeTransfer,
		SourceAddress:      signer.Address(),
		DestinationAddress: tronSigningTestTreasury,
		AmountAtomic:       amount,
	}
	return preparationAuthority{
		Execution: preparationExecutionRow{
			BlockchainID:       uuid.New(),
			SourceAddress:      signer.Address(),
			DestinationAddress: tronSigningTestTreasury,
		},
		Evidence: executionPlanEvidence{nativePlan: plan},
	}, resolved
}

// Amount and destination come from the locked plan row: the schema's conservation check covers only the plan.
func TestTronRequestCommitsToTheLockedPlan(t *testing.T) {
	t.Parallel()
	authority, resolved := tronRequestFixture(t)
	now := time.Now().UTC()
	reference := tronoutbound.ReferenceBlock{Number: 4242, ID: make([]byte, 32)}

	request, err := tronSweepRequest(authority, resolved, reference, tronTestBandwidthSun, now)
	if err != nil {
		t.Fatalf("build a Tron request: %v", err)
	}
	if request.From != authority.Execution.SourceAddress {
		t.Fatalf("from = %q, want the execution's source %q",
			request.From, authority.Execution.SourceAddress)
	}
	if request.To != authority.Evidence.nativePlan.DestinationAddress {
		t.Fatalf("to = %q, want the plan's destination %q",
			request.To, authority.Evidence.nativePlan.DestinationAddress)
	}
	want := authority.Evidence.nativePlan.AmountAtomic.Coefficient()
	if request.AmountSun == nil || request.AmountSun.Cmp(want) != 0 {
		t.Fatalf("amount = %v, want the plan's %s", request.AmountSun, want)
	}
	// A native TRX transfer spends bandwidth, not energy; the schema refuses a non-zero fee limit.
	if request.FeeLimitSun != 0 {
		t.Fatalf("fee limit = %d, want 0 for a native transfer", request.FeeLimitSun)
	}
	if request.Contract != nil {
		t.Fatal("a native transfer carries a contract address")
	}
	if request.RefBlockNumber != reference.Number {
		t.Fatalf("reference block = %d, want %d", request.RefBlockNumber, reference.Number)
	}
	// The window makes the expired_unsent exit reachable; Tron caps it at 24 hours.
	window := request.Expiration.Sub(request.Timestamp)
	if window != tronSweepExpirationWindow {
		t.Fatalf("expiration window = %s, want %s", window, tronSweepExpirationWindow)
	}
	if window <= 0 || window > 24*time.Hour {
		t.Fatalf("expiration window %s is outside Tron's protocol ceiling", window)
	}
	// Copied, not aliased: a later reuse of the node's buffer would change what was signed.
	if len(request.RefBlockID) != 32 {
		t.Fatalf("reference block id is %d bytes, want 32", len(request.RefBlockID))
	}
	reference.ID[0] = 0xff
	if request.RefBlockID[0] == 0xff {
		t.Fatal("the request aliases the caller's reference block id")
	}
}

func TestTronRequestRefusesEverythingItCannotSignHonestly(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	reference := tronoutbound.ReferenceBlock{Number: 1, ID: make([]byte, 32)}

	// A TRC-20 plan signed as a TRX transfer would be valid and move the wrong asset.
	authority, resolved := tronRequestFixture(t)
	authority.Evidence = executionPlanEvidence{
		erc20Plan: &models.EVMSweepERC20Plan{},
	}
	// The TRC-20 builder refuses it for want of leg evidence; the native arm is never reached.
	_, err := tronSweepRequest(authority, resolved, reference, tronTestBandwidthSun, now)
	if err == nil || !errors.Is(err, ErrExecutionConflict) ||
		!strings.Contains(err.Error(), "a TRC-20 sweep leg has no plan or no leg evidence") {
		t.Fatalf("a TRC-20 plan on the native path gave %v, want the missing-leg conflict", err)
	}

	for _, outcome := range []models.EVMSweepNativePlanOutcome{
		models.EVMSweepNativePlanOutcomeZeroBalance,
		models.EVMSweepNativePlanOutcomeBelowThreshold,
	} {
		authority, resolved := tronRequestFixture(t)
		authority.Evidence.nativePlan.Outcome = outcome
		_, err := tronSweepRequest(authority, resolved, reference, tronTestBandwidthSun, now)
		if err == nil || !errors.Is(err, ErrExecutionConflict) ||
			!strings.Contains(err.Error(), "Tron plan has nothing to sign") {
			t.Fatalf("a %s plan gave %v, want the nothing-to-sign conflict", outcome, err)
		}
	}

	// The builder takes `from` from the signer, so this is the last chance to catch a foreign key.
	authority, resolved = tronRequestFixture(t)
	authority.Execution.SourceAddress = "TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf"
	_, err = tronSweepRequest(authority, resolved, reference, tronTestBandwidthSun, now)
	if !errors.Is(err, ErrCustodyIdentity) {
		t.Fatalf("a foreign signer gave %v, want ErrCustodyIdentity", err)
	}

	// A destination mismatch is a conflict, not a custody error: the signer still owns the source.
	authority, resolved = tronRequestFixture(t)
	authority.Execution.DestinationAddress = "TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf"
	_, err = tronSweepRequest(authority, resolved, reference, tronTestBandwidthSun, now)
	if err == nil || !errors.Is(err, ErrExecutionConflict) {
		t.Fatalf("a destination disagreement gave %v, want ErrExecutionConflict", err)
	}

	// The schema would refuse an epoch timestamp only after signing, rolling the whole transaction back.
	authority, resolved = tronRequestFixture(t)
	_, err = tronSweepRequest(authority, resolved, reference, tronTestBandwidthSun, time.Time{})
	if err == nil || !errors.Is(err, ErrExecutionSigning) ||
		!strings.Contains(err.Error(), "Tron sweep signing requires a database timestamp") {
		t.Fatalf("a zero database clock gave %v, want the unstamped-clock signing refusal", err)
	}
}

func TestTronPrepareRefusesAMissingResolver(t *testing.T) {
	t.Parallel()
	// An EVM-built store has no Tron resolver: a Tron lease must be refused, not handed an EVM signer.
	store := &ExecutionStore{policies: PolicySet{}}
	_, err := store.PrepareTronSignedAttempt(
		t.Context(), PreparationLease{}, TronPlanningNetwork{},
	)
	if err == nil || !strings.Contains(err.Error(), "invalid Tron sweep signed preparation") {
		t.Fatalf("a store with no database gave %v, want the invalid-preparation refusal", err)
	}
}

func TestTronExecutionStoreRefusesNoDatabase(t *testing.T) {
	t.Parallel()
	_, err := NewTronExecutionStore(nil, PolicySet{}, nil)
	if err == nil ||
		!strings.Contains(err.Error(), "Tron sweep execution store requires a database") {
		t.Fatalf("a Tron store with no database gave %v, want the database refusal", err)
	}
}
