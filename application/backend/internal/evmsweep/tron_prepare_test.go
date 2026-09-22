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

// tronRequestFixture builds an authority whose plan, execution and signer all
// agree, so each test below breaks exactly one agreement.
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

// TestTronRequestCommitsToTheLockedPlan proves the signed request is built from
// the plan rather than from anything a caller supplies.
//
// The amount and destination come from the immutable plan row, the source from the
// execution row, and both were read under locks. That is what makes the signature
// a commitment to the plan: if the request could take an amount from elsewhere, a
// worker with a stale value would sign a transfer the plan never authorised — and
// the conservation identity the schema enforces is on the PLAN, so nothing
// downstream would notice.
func TestTronRequestCommitsToTheLockedPlan(t *testing.T) {
	authority, resolved := tronRequestFixture(t)
	now := time.Now().UTC()
	reference := tronoutbound.ReferenceBlock{Number: 4242, ID: make([]byte, 32)}

	request, err := tronSweepRequest(authority, resolved, reference, now)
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
	// A native TRX transfer spends bandwidth, not energy. A non-zero fee limit is
	// what migration 34's tron_resource arm refuses.
	if request.FeeLimitSun != 0 {
		t.Fatalf("fee limit = %d, want 0 for a native transfer", request.FeeLimitSun)
	}
	if request.Contract != nil {
		t.Fatal("a native transfer carries a contract address")
	}
	if request.RefBlockNumber != reference.Number {
		t.Fatalf("reference block = %d, want %d", request.RefBlockNumber, reference.Number)
	}
	// The expiration window must be positive and bounded: it is what makes the
	// expired_unsent exit reachable, and Tron's own ceiling is 24 hours.
	window := request.Expiration.Sub(request.Timestamp)
	if window != tronSweepExpirationWindow {
		t.Fatalf("expiration window = %s, want %s", window, tronSweepExpirationWindow)
	}
	if window <= 0 || window > 24*time.Hour {
		t.Fatalf("expiration window %s is outside Tron's protocol ceiling", window)
	}
	// The reference block id must be COPIED, not aliased: the caller's slice comes
	// from a node response that nothing else owns, but sharing it would let a later
	// reuse of that buffer change what was signed.
	if len(request.RefBlockID) != 32 {
		t.Fatalf("reference block id is %d bytes, want 32", len(request.RefBlockID))
	}
	reference.ID[0] = 0xff
	if request.RefBlockID[0] == 0xff {
		t.Fatal("the request aliases the caller's reference block id")
	}
}

// TestTronRequestRefusesEverythingItCannotSignHonestly covers each disagreement
// the builder must catch rather than paper over.
func TestTronRequestRefusesEverythingItCannotSignHonestly(t *testing.T) {
	now := time.Now().UTC()
	reference := tronoutbound.ReferenceBlock{Number: 1, ID: make([]byte, 32)}

	// A TRC-20 plan. Signing it as a bare TRX transfer would move the wrong asset
	// entirely — the amount is a token amount and the destination a token
	// recipient, so the transaction would be internally valid and wrong.
	authority, resolved := tronRequestFixture(t)
	authority.Evidence = executionPlanEvidence{
		erc20Plan: &models.EVMSweepERC20Plan{},
	}
	// It routes to the TRC-20 builder, which refuses it for want of leg
	// evidence; the native arm is never reached.
	_, err := tronSweepRequest(authority, resolved, reference, now)
	if err == nil || !errors.Is(err, ErrExecutionConflict) ||
		!strings.Contains(err.Error(), "a TRC-20 sweep leg has no plan or no leg evidence") {
		t.Fatalf("a TRC-20 plan on the native path gave %v, want the missing-leg conflict", err)
	}

	// A plan whose outcome is not a transfer has nothing to sign.
	for _, outcome := range []models.EVMSweepNativePlanOutcome{
		models.EVMSweepNativePlanOutcomeZeroBalance,
		models.EVMSweepNativePlanOutcomeBelowThreshold,
	} {
		authority, resolved := tronRequestFixture(t)
		authority.Evidence.nativePlan.Outcome = outcome
		_, err := tronSweepRequest(authority, resolved, reference, now)
		if err == nil || !errors.Is(err, ErrExecutionConflict) ||
			!strings.Contains(err.Error(), "Tron plan has nothing to sign") {
			t.Fatalf("a %s plan gave %v, want the nothing-to-sign conflict", outcome, err)
		}
	}

	// A signer that is not the execution's source. The builder takes its `from`
	// from the signer, so this is the last chance to catch a foreign key.
	authority, resolved = tronRequestFixture(t)
	authority.Execution.SourceAddress = "TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf"
	_, err = tronSweepRequest(authority, resolved, reference, now)
	if !errors.Is(err, ErrCustodyIdentity) {
		t.Fatalf("a foreign signer gave %v, want ErrCustodyIdentity", err)
	}

	// An execution and plan that disagree about the destination. It must be a
	// conflict and NOT the custody error: the signer still owns the source.
	authority, resolved = tronRequestFixture(t)
	authority.Execution.DestinationAddress = "TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf"
	_, err = tronSweepRequest(authority, resolved, reference, now)
	if err == nil || !errors.Is(err, ErrExecutionConflict) {
		t.Fatalf("a destination disagreement gave %v, want ErrExecutionConflict", err)
	}

	// A zero clock. The sidecar's CHECK ties transaction_timestamp to created_at,
	// so an epoch timestamp is refused — but only AFTER the signature exists,
	// which rolls the whole transaction back.
	authority, resolved = tronRequestFixture(t)
	_, err = tronSweepRequest(authority, resolved, reference, time.Time{})
	if err == nil || !errors.Is(err, ErrExecutionSigning) ||
		!strings.Contains(err.Error(), "Tron sweep signing requires a database timestamp") {
		t.Fatalf("a zero database clock gave %v, want the unstamped-clock signing refusal", err)
	}
}

// TestTronPrepareRefusesAMissingResolver covers the store-level guards, which are
// what stop a Tron lease reaching the EVM signing path and vice versa.
func TestTronPrepareRefusesAMissingResolver(t *testing.T) {
	// A store built for EVM has no Tron resolver, so a Tron lease must be refused
	// rather than handed an EVM signer.
	store := &ExecutionStore{policies: PolicySet{}}
	_, err := store.PrepareTronSignedAttempt(
		t.Context(), PreparationLease{}, TronPlanningNetwork{},
	)
	if err == nil || !strings.Contains(err.Error(), "invalid Tron sweep signed preparation") {
		t.Fatalf("a store with no database gave %v, want the invalid-preparation refusal", err)
	}
}

// TestTronExecutionStoreRefusesNoDatabase covers the constructor's first guard.
//
// The typed-nil resolver case is deliberately not tested here: reaching it needs a
// real *gorm.DB, and building one to exercise a nil check is more machinery than
// the check is worth. nilInterface is covered directly by its own test.
func TestTronExecutionStoreRefusesNoDatabase(t *testing.T) {
	_, err := NewTronExecutionStore(nil, PolicySet{}, nil)
	if err == nil ||
		!strings.Contains(err.Error(), "Tron sweep execution store requires a database") {
		t.Fatalf("a Tron store with no database gave %v, want the database refusal", err)
	}
}
