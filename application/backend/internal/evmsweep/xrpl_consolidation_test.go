package evmsweep

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"strconv"
	"strings"
	"testing"
	"time"

	chainxrpl "fiatless/internal/chainsync/xrpl"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	"fiatless/internal/xrploutbound"
	xrplwallet "fiatless/pkg/blockchains/xrpl/wallet"
	"fiatless/pkg/chainhash"

	binarycodec "github.com/Peersyst/xrpl-go/binary-codec"
	"github.com/btcsuite/btcd/btcutil/v2/hdkeychain"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// A real XRP consolidation through the lane's own store methods: reserve rule, crash recovery and a second sweep.

const (
	// XRPL references are network_id ordinals (Testnet is 1), as server_info reports them.
	xrplSweepFixtureReference = "1"
	xrplSweepFixtureOwner     = "xrpl-sweep-reserve-test"
	xrplSweepFixtureProvider  = "xrpl-sweep-jsonrpc"

	// Every number is distinct from the others and their sums, so a right and a wrong answer never coincide.
	xrplSweepConfirmedDrops = int64(100_000_000) // what our own ledger confirmed
	xrplSweepNodeDrops      = int64(100_500_000) // what the node reports: HIGHER
	xrplSweepReserveBase    = int64(1_000_000)
	xrplSweepReserveIncr    = int64(200_000)
	xrplSweepOwnerCount     = int64(2)
	// 1_000_000 + 2 * 200_000
	xrplSweepReserveDrops = int64(1_400_000)
	// The deployment's policy retain, on top of the reserve: 0.5 XRP.
	xrplSweepPolicyRetainDrops = int64(500_000)
	xrplSweepRetainDrops       = xrplSweepReserveDrops + xrplSweepPolicyRetainDrops
	xrplSweepFeeDrops          = int64(20)
	xrplSweepAmountDrops       = xrplSweepConfirmedDrops - xrplSweepRetainDrops - xrplSweepFeeDrops

	// The ledger the fixture's scanner has read: a node far past it signs nothing.
	xrplSweepValidatedLedger = uint32(1)
	xrplSweepAccountSequence = uint32(77)
	// The window the lane signs: validated head plus xrplSweepLedgerWindow.
	xrplSweepLastLedger = int64(21)
	// The node's second-round balance, kept above the confirmed sum (41_900_020) like the first.
	xrplSweepSecondNodeDrops = int64(42_000_000)
)

// Derived, not hardcoded: a random base58check address matches the shape but no key can sign for it.
type xrplSweepKey struct {
	signer  *xrploutbound.KeySigner
	address string
}

func newXRPLSweepKey(t *testing.T) *xrplSweepKey {
	t.Helper()
	seed := make([]byte, 32)
	if _, err := rand.Read(seed); err != nil {
		t.Fatal(err)
	}
	master, err := hdkeychain.NewMaster(seed, &chaincfg.MainNetParams)
	if err != nil {
		t.Fatal(err)
	}
	// Built as production builds it, from a BIP-32 key via xrplwallet.
	signer, err := xrploutbound.NewKeySigner(xrplwallet.FromBip32Key(master))
	if err != nil {
		t.Fatal(err)
	}
	if !XRPLProfile.canonicalStoredAddress(signer.Address()) {
		t.Fatalf("derived a key whose address %q is not canonical", signer.Address())
	}
	return &xrplSweepKey{signer: signer, address: signer.Address()}
}

// An XRPL Payment names one account, which signs and burns the fee, so only the deposit key is asked for.
type xrplSweepFixtureResolver struct {
	keys  map[string]*xrplSweepKey
	roles map[string]SignerRole
}

func (r xrplSweepFixtureResolver) ResolveXRPLSourceSigner(
	_ context.Context, identity SourceSignerIdentity,
) (ResolvedXRPLSourceSigner, error) {
	key, found := r.keys[identity.SourceAddress]
	if !found {
		return ResolvedXRPLSourceSigner{}, ErrSourceSignerMismatch
	}
	r.roles[identity.SourceAddress] = identity.Role
	return NewResolvedXRPLSourceSigner(
		key.signer, "local://fiatless-test/xrpl/sweep", "version-1",
	)
}

type stubXRPLNode struct {
	reference    string
	reading      XRPLAccountReading
	referenceErr error
	readingErr   error
	askedFor     []string
	// By address, in place of reading: another account's answer, such as the treasury's.
	accountErrs  map[string]error
	accountFlags map[string]uint32
}

func (s *stubXRPLNode) NetworkReference(context.Context) (string, error) {
	if s.referenceErr != nil {
		return "", s.referenceErr
	}
	return s.reference, nil
}

func (s *stubXRPLNode) AccountAtValidatedLedger(
	_ context.Context, address string,
) (XRPLAccountReading, error) {
	s.askedFor = append(s.askedFor, address)
	if s.readingErr != nil {
		return XRPLAccountReading{}, s.readingErr
	}
	if err := s.accountErrs[address]; err != nil {
		return XRPLAccountReading{}, err
	}
	reading := s.reading
	reading.Flags = s.accountFlags[address]
	return reading, nil
}

var _ XRPLSweepRPC = (*stubXRPLNode)(nil)

type stubXRPLBroadcaster struct {
	outcome  xrploutbound.SendOutcome
	err      error
	calls    int
	lastBlob string
	// Empty is the arm where the node accepted without repeating the id.
	reported string
	// echoOwnHash answers with the bytes' hash in rippled's uppercase bare form, as a healthy node does.
	echoOwnHash bool
}

func (s *stubXRPLBroadcaster) Submit(
	_ context.Context, blob string,
) (xrploutbound.SendOutcome, string, error) {
	s.calls++
	s.lastBlob = blob
	if s.err != nil {
		return xrploutbound.SendAmbiguous, "", s.err
	}
	if s.echoOwnHash {
		raw, err := hex.DecodeString(blob)
		if err != nil {
			return xrploutbound.SendAmbiguous, "", err
		}
		hash, err := xrploutbound.HashSignedBlob(raw)
		if err != nil {
			return xrploutbound.SendAmbiguous, "", err
		}
		return s.outcome, strings.ToUpper(strings.TrimPrefix(hash, "0x")), nil
	}
	return s.outcome, s.reported, nil
}

var _ XRPLSweepBroadcaster = (*stubXRPLBroadcaster)(nil)

// XRP only: an issued currency has no decimals and can never become a sweep item.
func xrplSweepPolicies(t *testing.T) PolicySet {
	t.Helper()
	set, err := NewPolicySet([]AssetPolicy{{
		Namespace: XRPLProfile.Namespace, Reference: xrplSweepFixtureReference,
		AssetKey: "native",
		// One drop at XRP's own scale: excess precision silently denies the asset a session.
		MinimumSweepAmount: "0.000001",
		// Non-zero, so the retain provably sums the policy and the reserve.
		RetainAmount:         "0.5",
		ReferenceMaxBlockGap: 30,
	}})
	if err != nil {
		t.Fatalf("build the XRPL sweep policy set: %v", err)
	}
	return set
}

// The balance is a real chain_effect: a hardcoded observation could not catch a sum that matches nothing.
func newXRPLSweepFixture(t *testing.T) *xrplSweepFixture {
	t.Helper()
	return newXRPLSweepFixtureWithPolicies(t, xrplSweepPolicies(t))
}

// advanceChain moves head and checkpoint; the projection only sums effects up to the reference block.
func (f *xrplSweepFixture) advanceChain(t *testing.T, position int64) {
	t.Helper()
	blockID := uuid.New()
	blockHash := strings.Repeat("7E", 32)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'finalized', now(), now())`,
		blockID, f.blockchainID, position, blockHash, strings.Repeat("7F", 32))
	testutil.MustExec(t, f.db, `
		UPDATE chain_sync_checkpoints
		   SET version = version + 1, next_position = ?, last_block_id = ?,
		       last_block_hash = ?, observed_position = ?, observed_hash = ?,
		       node_heads_observed_at = now(), last_successful_scan_at = now(),
		       updated_at = now()
		 WHERE blockchain_id = ? AND stream = ?`,
		position+1, blockID, blockHash, position, blockHash,
		f.blockchainID, XRPLProfile.CheckpointStream)
	f.blockID, f.blockPosition = blockID, position
}

// Through the worker's session tick, which closes a finished round before opening the next.
func (f *xrplSweepFixture) enrol(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	if err := f.worker.QueueSessions(ctx); err != nil {
		t.Fatalf("queue the XRPL sweep session: %v", err)
	}
	for attempt := 0; attempt < 4; attempt++ {
		if err := f.worker.PlanNext(ctx); err != nil {
			t.Fatalf("advance XRPL planning: %v", err)
		}
		if f.scalar(t, `
			SELECT count(*) FROM evm_sweep_items
			 WHERE blockchain_id = ? AND status = 'queued'
		`, f.blockchainID) == 1 {
			break
		}
	}
	if got := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_items
		 WHERE blockchain_id = ? AND status = 'queued'
	`, f.blockchainID); got != 1 {
		t.Fatalf("XRPL planning enrolled %d queued items, want 1", got)
	}
	f.itemID = uuid.MustParse(f.text(t, `
		SELECT id::text FROM evm_sweep_items
		 WHERE blockchain_id = ? AND status = 'queued'
	`, f.blockchainID))
	f.sessionID = uuid.MustParse(f.text(t, `
		SELECT session_id::text FROM evm_sweep_items WHERE id = ?
	`, f.itemID))
}

// sweepToBroadcast returns the signed hash, the only handle settlement joins on.
func (f *xrplSweepFixture) sweepToBroadcast(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	f.enrol(t)
	if err := f.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve the XRP consolidation: %v", err)
	}
	if got := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE blockchain_id = ? AND status = 'active'
	`, f.blockchainID); got != 1 {
		t.Fatalf("reservation did not hold a fee: %d active holds", got)
	}
	if err := f.worker.ProcessNext(ctx); err != nil {
		t.Fatalf("broadcast the XRP consolidation: %v", err)
	}
	hash := f.text(t, `
		SELECT intent.tx_hash
		  FROM evm_sweep_signed_transaction_intents AS intent
		  JOIN evm_sweep_leg_executions AS execution
		    ON execution.id = intent.evm_sweep_leg_execution_id
		 WHERE execution.blockchain_id = ? AND execution.status = 'broadcast'
	`, f.blockchainID)
	if !chainhash.ValidTransaction(chainhash.XRPL, hash) {
		t.Fatalf("no broadcast XRPL consolidation intent: %q", hash)
	}
	return hash
}

// Exact accounting: one drop too many fails on chain with tecINSUFFICIENT_RESERVE, burning the fee on every retry.
func TestAnXRPConsolidationRetainsTheAccountReserve(t *testing.T) {
	t.Parallel()
	fixture := newXRPLSweepFixture(t)
	fixture.enrol(t)
	ctx := context.Background()

	observed, err := fixture.store.ObserveXRPLNativeBalance(
		ctx, fixture.itemID, fixture.observation,
	)
	if err != nil {
		t.Fatalf("observe the XRPL deposit account: %v", err)
	}
	if observed.Observation.ID == uuid.Nil {
		t.Fatal("the observation produced no row")
	}
	if len(fixture.node.askedFor) != 1 ||
		fixture.node.askedFor[0] != fixture.deposit.address {
		t.Fatalf("the lane read %v, want exactly [%s]",
			fixture.node.askedFor, fixture.deposit.address)
	}
	// Read from the database's generated column, so this proves its arithmetic.
	if observed.ReserveDrops != xrplSweepReserveDrops {
		t.Fatalf("the recorded reserve is %d drops, want %d (base %d + %d objects * %d)",
			observed.ReserveDrops, xrplSweepReserveDrops,
			xrplSweepReserveBase, xrplSweepOwnerCount, xrplSweepReserveIncr)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM xrpl_sweep_account_reserves
		 WHERE balance_observation_id = ? AND account_address = ?
	`, observed.Observation.ID, fixture.deposit.address); got != 1 {
		t.Fatalf("the observation recorded %d reserve rows, want 1", got)
	}

	plan, _, err := fixture.store.PlanXRPLNativeLeg(
		ctx, fixture.itemID, observed.Observation.ID, fixture.planning,
	)
	if err != nil {
		t.Fatalf("plan the XRP consolidation: %v", err)
	}
	if plan.Outcome != models.EVMSweepNativePlanOutcomeTransfer {
		t.Fatalf("the plan's outcome is %q, want a transfer", plan.Outcome)
	}
	// Checked against literals, not a re-derivation of the planner's own expression.
	assertXRPLDrops(t, "balance ceiling",
		plan.BalanceCeilingAtomic.Coefficient(), xrplSweepConfirmedDrops)
	assertXRPLDrops(t, "retain", plan.RetainAmountAtomic.Coefficient(), xrplSweepRetainDrops)
	assertXRPLDrops(t, "maximum fee",
		plan.MaximumFeeAtomic.Coefficient(), xrplSweepFeeDrops)
	assertXRPLDrops(t, "amount", plan.AmountAtomic.Coefficient(), xrplSweepAmountDrops)
	if plan.FeeMode != xrplDropsFeeMode {
		t.Fatalf("the plan's fee mode is %q, want %q", plan.FeeMode, xrplDropsFeeMode)
	}
	if plan.GasLimit != 0 {
		t.Fatalf("the plan carries gas limit %d; XRPL has no gas dimension", plan.GasLimit)
	}
	if plan.RetainAmountAtomic.Coefficient().Cmp(big.NewInt(xrplSweepReserveDrops)) == 0 {
		t.Fatal("the plan retained only the reserve and dropped the policy's own retain")
	}
	if plan.RetainAmountAtomic.Coefficient().Cmp(
		big.NewInt(xrplSweepPolicyRetainDrops)) == 0 {
		t.Fatal("the plan retained only the policy amount and ignored the account reserve")
	}
	left := new(big.Int).Sub(
		plan.BalanceCeilingAtomic.Coefficient(), plan.AmountAtomic.Coefficient())
	left.Sub(left, plan.MaximumFeeAtomic.Coefficient())
	if left.Cmp(big.NewInt(xrplSweepReserveDrops)) < 0 {
		t.Fatalf("the consolidation leaves %s drops, below the %d drop reserve",
			left, xrplSweepReserveDrops)
	}

	reservation, _, err := fixture.store.ReserveLatestXRPLNativePlan(ctx, ReservePlanRequest{
		ItemID:           fixture.itemID,
		ObservationID:    observed.Observation.ID,
		ReservationToken: sweepReservationToken(fixture.itemID, "xrpl-sweep-reservation:1"),
		ReservedBy:       xrplSweepFixtureOwner,
	}, fixture.planning)
	if err != nil {
		t.Fatalf("reserve the XRP consolidation fee: %v", err)
	}
	if reservation.ID == uuid.Nil {
		t.Fatal("the reservation produced no row")
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE blockchain_id = ? AND status = 'active'
	`, fixture.blockchainID); got != 1 {
		t.Fatalf("the lane holds %d active fee reservations, want 1", got)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_items
		 WHERE id = ? AND status = 'reserved'
	`, fixture.itemID); got != 1 {
		t.Fatal("the item was not moved to reserved")
	}
}

// The hash is re-derived from the broadcast bytes: settlement joins on the hash, a rebroadcast sends the bytes.
func TestAnXRPConsolidationSignsAndSubmitsItsOwnBytes(t *testing.T) {
	t.Parallel()
	fixture := newXRPLSweepFixture(t)
	hash := fixture.sweepToBroadcast(t)

	if fixture.broadcaster.calls != 1 {
		t.Fatalf("the lane submitted %d times, want 1", fixture.broadcaster.calls)
	}
	raw, err := hex.DecodeString(fixture.broadcaster.lastBlob)
	if err != nil {
		t.Fatalf("the submitted blob is not hex: %v", err)
	}
	derived, err := xrploutbound.HashSignedBlob(raw)
	if err != nil {
		t.Fatalf("hash the submitted blob: %v", err)
	}
	if derived != hash {
		t.Fatalf("the persisted hash %s is not the hash of the submitted bytes %s",
			hash, derived)
	}
	// A rebroadcast sends this column; different bytes would be a second includable transaction.
	var stored []byte
	if err := fixture.db.Raw(`
		SELECT signed_transaction_bytes FROM evm_sweep_signed_transaction_intents
		 WHERE blockchain_id = ? AND tx_hash = ?
	`, fixture.blockchainID, hash).Row().Scan(&stored); err != nil {
		t.Fatalf("read the persisted bytes: %v", err)
	}
	if len(stored) == 0 || string(stored) != string(raw) {
		t.Fatal("the persisted bytes are not the bytes that were submitted")
	}

	// Read off the wire and checked against literals: plan columns would agree with a builder wrong in both.
	signed, fields := decodeSignedXRPLPayment(t, fixture.broadcaster.lastBlob)
	if signed.TransactionType != "Payment" {
		t.Fatalf("the lane signed a %q, not a Payment", signed.TransactionType)
	}
	if signed.Account != fixture.deposit.address {
		t.Fatalf("the signed transaction spends %s, want the deposit account %s",
			signed.Account, fixture.deposit.address)
	}
	if signed.Destination != fixture.treasury.address {
		t.Fatalf("the signed Payment pays %s, want the treasury %s",
			signed.Destination, fixture.treasury.address)
	}
	if want := strconv.FormatInt(xrplSweepAmountDrops, 10); signed.Amount != want {
		t.Fatalf("the signed Payment moves %s drops, want %s", signed.Amount, want)
	}
	if want := strconv.FormatInt(xrplSweepFeeDrops, 10); signed.Fee != want {
		t.Fatalf("the signed Payment burns %s drops of fee, want %s", signed.Fee, want)
	}
	if signed.Sequence != xrplSweepAccountSequence {
		t.Fatalf("the signed Payment carries sequence %d, want %d",
			signed.Sequence, xrplSweepAccountSequence)
	}
	if int64(signed.LastLedgerSequence) != xrplSweepLastLedger {
		t.Fatalf("the signed Payment expires at ledger %d, want %d",
			signed.LastLedgerSequence, xrplSweepLastLedger)
	}
	if signed.TxnSignature == "" || signed.SigningPubKey == "" {
		t.Fatal("the blob carries no signature; the ledger would refuse it as unsigned")
	}
	// The reserve rule over the signed numbers, not the planner's columns.
	amountDrops, err := strconv.ParseInt(signed.Amount, 10, 64)
	if err != nil {
		t.Fatalf("the signed amount %q is not a drops integer: %v", signed.Amount, err)
	}
	feeDrops, err := strconv.ParseInt(signed.Fee, 10, 64)
	if err != nil {
		t.Fatalf("the signed fee %q is not a drops integer: %v", signed.Fee, err)
	}
	if left := xrplSweepNodeDrops - amountDrops - feeDrops; left < xrplSweepReserveDrops {
		t.Fatalf("the signed Payment leaves %d drops against a %d drop reserve",
			left, xrplSweepReserveDrops)
	}
	// No partial-payment or routing fields: the treasury is credited the planned amount.
	for _, forbidden := range []string{
		"SendMax", "DeliverMin", "DestinationTag", "Flags", "Paths",
	} {
		if value, present := fields[forbidden]; present {
			t.Fatalf("the signed Payment carries %s = %v", forbidden, value)
		}
	}

	if role := fixture.resolver.roles[fixture.deposit.address]; role != SignerRoleDepositWallet {
		t.Fatalf("the deposit wallet was resolved as %q", role)
	}
	if _, resolved := fixture.resolver.roles[fixture.treasury.address]; resolved {
		t.Fatal("the lane resolved the treasury's key; an XRPL consolidation needs one signature")
	}

	// The sidecar exists and pins the fence the bytes cannot be queried for.
	if got := fixture.scalar(t, `
		SELECT count(*) FROM xrpl_sweep_transaction_intents
		 WHERE blockchain_id = ? AND transaction_hash = ?
		   AND account_sequence = ? AND last_ledger_sequence = ?
		   AND signed_at_ledger = ? AND fee_drops = ? AND source_address = ?
	`, fixture.blockchainID, hash, int64(xrplSweepAccountSequence),
		xrplSweepLastLedger, int64(xrplSweepValidatedLedger),
		xrplSweepFeeDrops, fixture.deposit.address); got != 1 {
		t.Fatal("the consolidation pinned no account sequence and ledger window")
	}
	// No account nonce: XRPL's sequence lives in the sidecar.
	if protocol := fixture.text(t, `
		SELECT protocol FROM evm_sweep_signed_transaction_intents
		 WHERE blockchain_id = ? AND tx_hash = ?
	`, fixture.blockchainID, hash); protocol != "xrpl" {
		t.Fatalf("the intent claims protocol %q", protocol)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_nonce_allocations
		 WHERE blockchain_id = ? AND nonce IS NOT NULL
	`, fixture.blockchainID); got != 0 {
		t.Fatalf("%d XRPL sweep allocations were assigned an account nonce", got)
	}
}

// A valid key for the wrong account must be a named custody refusal, not the SDK's retryable signing failure.
func TestAnXRPConsolidationRefusesAKeyForAnotherAccount(t *testing.T) {
	t.Parallel()
	fixture := newXRPLSweepFixture(t)
	ctx := context.Background()
	fixture.enrol(t)
	if err := fixture.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve the XRP consolidation: %v", err)
	}
	lease, err := fixture.executions.ClaimPreparation(
		ctx, xrplSweepFixtureOwner, 2*time.Minute, []uuid.UUID{fixture.blockchainID},
	)
	if err != nil || lease == nil {
		t.Fatalf("claim the XRP consolidation for signing: lease=%v err=%v", lease, err)
	}

	fixture.resolver.keys[fixture.deposit.address] = fixture.treasury
	_, err = fixture.executions.PrepareXRPLSignedAttempt(ctx, *lease, fixture.planning)
	if !errors.Is(err, ErrCustodyIdentity) {
		t.Fatalf("a key for another account produced %v, want ErrCustodyIdentity", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_signed_transaction_intents
		 WHERE blockchain_id = ?`, fixture.blockchainID); got != 0 {
		t.Fatalf("%d intents were signed by a key for another account", got)
	}

	// The same lease then signs, so the refusal was the identity, not a wedged execution.
	fixture.resolver.keys[fixture.deposit.address] = fixture.deposit
	attempt, err := fixture.executions.PrepareXRPLSignedAttempt(
		ctx, *lease, fixture.planning,
	)
	if err != nil || attempt == nil {
		t.Fatalf("the lane refused a correctly resolved key: %v", err)
	}
	signed, _ := decodeSignedXRPLPayment(t, strings.ToUpper(
		hex.EncodeToString(attempt.SignedTransactionBytes())))
	if signed.Account != fixture.deposit.address {
		t.Fatalf("the recovered consolidation spends %s, want %s",
			signed.Account, fixture.deposit.address)
	}
}

// sweepToSignature stops at a committed signature; ProcessNext would also broadcast.
func (f *xrplSweepFixture) sweepToSignature(
	t *testing.T,
) (PreparationLease, *PreparedSweepAttempt) {
	t.Helper()
	ctx := context.Background()
	f.enrol(t)
	if err := f.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve the XRP consolidation: %v", err)
	}
	lease, err := f.executions.ClaimPreparation(
		ctx, xrplSweepFixtureOwner, 2*time.Minute, []uuid.UUID{f.blockchainID},
	)
	if err != nil || lease == nil {
		t.Fatalf("claim the XRP consolidation for signing: lease=%v err=%v", lease, err)
	}
	attempt, err := f.executions.PrepareXRPLSignedAttempt(ctx, *lease, f.planning)
	if err != nil || attempt == nil {
		t.Fatalf("sign the XRP consolidation: %v", err)
	}
	return *lease, attempt
}

// The plan is immutable, so signing re-checks the live reserve: a trust line may have raised it.
func TestAReserveThatGrowsBeforeSigningStopsTheSignature(t *testing.T) {
	t.Parallel()
	fixture := newXRPLSweepFixture(t)
	ctx := context.Background()
	fixture.enrol(t)
	if err := fixture.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve the XRP consolidation: %v", err)
	}

	// One lease, used twice: a rolled-back signing leaves the execution leased for the next tick.
	lease, err := fixture.executions.ClaimPreparation(
		ctx, xrplSweepFixtureOwner, 2*time.Minute, []uuid.UUID{fixture.blockchainID},
	)
	if err != nil || lease == nil {
		t.Fatalf("claim the XRP consolidation for signing: lease=%v err=%v", lease, err)
	}

	// The reserve is now 3_000_000 drops, above the 2_400_000 the plan leaves.
	fixture.node.reading.OwnerCount = xrplSweepOwnerCount + 8
	if _, err := fixture.executions.PrepareXRPLSignedAttempt(
		ctx, *lease, fixture.planning,
	); err == nil {
		t.Fatal("the lane signed a consolidation that leaves the account below its reserve")
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_signed_transaction_intents
		 WHERE blockchain_id = ?`, fixture.blockchainID); got != 0 {
		t.Fatalf("%d intents were signed against a breached reserve", got)
	}

	// The same lease then signs, so the refusal was the reserve.
	fixture.node.reading.OwnerCount = xrplSweepOwnerCount
	attempt, err := fixture.executions.PrepareXRPLSignedAttempt(
		ctx, *lease, fixture.planning,
	)
	if err != nil {
		t.Fatalf("the lane refused a consolidation that clears the reserve: %v", err)
	}
	if attempt == nil || attempt.TxHash == "" {
		t.Fatal("the cleared consolidation produced no signed attempt")
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_signed_transaction_intents
		 WHERE blockchain_id = ?`, fixture.blockchainID); got != 1 {
		t.Fatalf("%d intents exist after the reserve was released, want 1", got)
	}
}

// Bypasses the Go planner and inserts the row directly: the database itself must refuse it.
func TestAPlanThatWouldBreachTheXRPLReserveIsRefusedByName(t *testing.T) {
	t.Parallel()
	fixture := newXRPLSweepFixture(t)
	fixture.enrol(t)
	ctx := context.Background()

	observed, err := fixture.store.ObserveXRPLNativeBalance(
		ctx, fixture.itemID, fixture.observation,
	)
	if err != nil {
		t.Fatalf("observe the XRPL deposit account: %v", err)
	}

	// One drop short, otherwise well-formed: only the reserve trigger can refuse this.
	shortRetain := xrplSweepReserveDrops - 1
	amount := xrplSweepConfirmedDrops - shortRetain - xrplSweepFeeDrops
	err = fixture.insertNativePlan(observed.Observation.ID, shortRetain, amount)
	if err == nil {
		t.Fatal("the database accepted a plan that sweeps XRP below the account reserve")
	}
	message := err.Error()
	for _, required := range []string{
		"may not move XRP below the account reserve",
		fixture.deposit.address,
	} {
		if !strings.Contains(message, required) {
			t.Fatalf("the refusal does not name %q: %s", required, message)
		}
	}

	// Exactly covered is accepted, so a typo elsewhere cannot fake the refusal above.
	exactAmount := xrplSweepConfirmedDrops - xrplSweepReserveDrops - xrplSweepFeeDrops
	if err := fixture.insertNativePlan(
		observed.Observation.ID, xrplSweepReserveDrops, exactAmount,
	); err != nil {
		t.Fatalf("the database refused a plan that retains exactly the reserve: %v", err)
	}
}

// An old rippled or a proxy may omit the reserve parameters; that must not read as a zero reserve.
func TestAnUnobservedXRPLReserveRefusesBeforeAnythingIsRecorded(t *testing.T) {
	t.Parallel()
	fixture := newXRPLSweepFixture(t)
	fixture.enrol(t)

	fixture.node.reading.ReserveBaseDrops = 0
	fixture.node.reading.ReserveIncrementDrops = 0

	_, err := fixture.store.ObserveXRPLNativeBalance(
		context.Background(), fixture.itemID, fixture.observation,
	)
	if !errors.Is(err, ErrXRPLReserveUnobserved) {
		t.Fatalf("an unobserved reserve produced %v, want ErrXRPLReserveUnobserved", err)
	}
	// Recording an observation without its reserve would strand the item.
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_balance_observations WHERE blockchain_id = ?
	`, fixture.blockchainID); got != 0 {
		t.Fatalf("%d balance observations were recorded without a reserve", got)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM xrpl_sweep_account_reserves WHERE blockchain_id = ?
	`, fixture.blockchainID); got != 0 {
		t.Fatalf("%d reserve rows were recorded from a node that reported none", got)
	}
}

// A grown reserve (e.g. a new trust line) would be swept below; a fallen one is safe and replays.
func TestAGrownXRPLReserveRefuses(t *testing.T) {
	t.Parallel()
	fixture := newXRPLSweepFixture(t)
	fixture.enrol(t)
	ctx := context.Background()

	if _, err := fixture.store.ObserveXRPLNativeBalance(
		ctx, fixture.itemID, fixture.observation,
	); err != nil {
		t.Fatalf("observe the XRPL deposit account: %v", err)
	}

	fixture.node.reading.OwnerCount = xrplSweepOwnerCount + 1
	_, err := fixture.store.ObserveXRPLNativeBalance(
		ctx, fixture.itemID, fixture.observation,
	)
	if !errors.Is(err, ErrXRPLReserveGrew) {
		t.Fatalf("a grown reserve produced %v, want ErrXRPLReserveGrew", err)
	}

	fixture.node.reading.OwnerCount = xrplSweepOwnerCount - 1
	replayed, err := fixture.store.ObserveXRPLNativeBalance(
		ctx, fixture.itemID, fixture.observation,
	)
	if err != nil {
		t.Fatalf("a released trust line refused the replay: %v", err)
	}
	if replayed.ReserveDrops != xrplSweepReserveDrops {
		t.Fatalf("the replay reported %d drops of reserve, want the recorded %d",
			replayed.ReserveDrops, xrplSweepReserveDrops)
	}
}

// insertNativePlan writes the row a broken planner would; all but retain and amount come from the fixture.
func (f *xrplSweepFixture) insertNativePlan(
	observationID uuid.UUID, retainDrops, amountDrops int64,
) error {
	return f.db.Exec(`
		INSERT INTO evm_sweep_native_plans (
			id, evm_sweep_item_id, balance_observation_id, blockchain_id, chain_asset_id,
			plan_generation, outcome, source_address, destination_address,
			eip155_chain_id, sweep_policy_digest, balance_ceiling_atomic,
			minimum_sweep_amount_atomic, retain_amount_atomic, fee_policy, fee_mode,
			fee_provider, fee_policy_digest, fee_observed_block_position,
			fee_observed_block_hash, fee_observed_base_fee_atomic, gas_limit,
			legacy_gas_price_atomic, max_priority_fee_atomic, max_fee_per_gas_atomic,
			maximum_fee_atomic, amount_atomic, fee_quote_started_at, planned_at
		)
		SELECT ?, ?, ?, ?, ?, 1, 'native_transfer', ?, ?, NULL, session.sweep_policy_digest,
		       ?::numeric, 1::numeric, ?::numeric, 'normal', 'xrpl_drops',
		       ?, ?, 1, ?, 0, 0, 0, 0, 0, ?::numeric, ?::numeric,
		       clock_timestamp(), clock_timestamp()
		  FROM evm_sweep_sessions AS session
		 WHERE session.id = ?
	`, uuid.New(), f.itemID, observationID, f.blockchainID, f.nativeAsset,
		f.deposit.address, f.treasury.address,
		xrplSweepConfirmedDrops, retainDrops,
		xrplSweepFixtureProvider, XRPLFeePolicyDigest(xrplSweepFeeDrops),
		strings.Repeat("AB", 32),
		xrplSweepFeeDrops, amountDrops, f.sessionID).Error
}

// Amount is a string because XRP drops are; an issued currency's object amount fails to decode.
type signedXRPLPayment struct {
	TransactionType    string `json:"TransactionType"`
	Account            string `json:"Account"`
	Destination        string `json:"Destination"`
	Amount             string `json:"Amount"`
	Fee                string `json:"Fee"`
	Sequence           uint32 `json:"Sequence"`
	LastLedgerSequence uint32 `json:"LastLedgerSequence"`
	SigningPubKey      string `json:"SigningPubKey"`
	TxnSignature       string `json:"TxnSignature"`
}

// decodeSignedXRPLPayment uses the SDK's codec; the raw map is what shows a field is absent.
func decodeSignedXRPLPayment(
	t *testing.T, blob string,
) (signedXRPLPayment, map[string]any) {
	t.Helper()
	fields, err := binarycodec.Decode(blob)
	if err != nil {
		t.Fatalf("the signed blob is not an XRPL serialization: %v", err)
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("re-encode the decoded XRPL fields: %v", err)
	}
	var payment signedXRPLPayment
	if err := json.Unmarshal(encoded, &payment); err != nil {
		t.Fatalf("the signed transaction is not an XRP Payment: %v\n%s", err, encoded)
	}
	return payment, fields
}

func assertXRPLDrops(t *testing.T, name string, got *big.Int, want int64) {
	t.Helper()
	if got == nil || got.Cmp(big.NewInt(want)) != 0 {
		t.Fatalf("the plan's %s is %v drops, want %d", name, got, want)
	}
}

// XRPL adds the account reserve the plan retains and the sequence the signature commits to.
type xrplSweepFixture struct {
	*consolidationCore
	worker        *XRPLSweepWorker
	node          *stubXRPLNode
	broadcaster   *stubXRPLBroadcaster
	resolver      xrplSweepFixtureResolver
	observation   XRPLObservationNetwork
	planning      XRPLPlanningNetwork
	blockPosition int64
	itemID        uuid.UUID
	deposit       *xrplSweepKey
	treasury      *xrplSweepKey
}

func newXRPLSweepFixtureWithPolicies(t *testing.T, policies PolicySet) *xrplSweepFixture {
	t.Helper()
	treasury, deposit := newXRPLSweepKey(t), newXRPLSweepKey(t)
	core := seedConsolidationChain(t, consolidationSeed{
		coinCode: "xrp", coinName: "XRP", symbol: "XRP", chainCode: "xrpl", chainName: "XRPL",
		network: string(models.XRPLTestnet), namespace: XRPLProfile.Namespace,
		reference: xrplSweepFixtureReference, checkpointStream: XRPLProfile.CheckpointStream,
		nativeDecimals: 6, signerProfile: "xrpl-sweep", coinType: 144, addressType: "xrpl_classic",
		treasuryAddress: treasury.address, depositAddress: deposit.address,
		owner: xrplSweepFixtureOwner, seedCredit: "1000",
		feeEventKind: xrplFeeEventKind, keyPrefix: xrplEventKeyPrefix, txHashWidth: 8,
	})
	core.requestAsset(t, core.nativeAsset)
	fixture := &xrplSweepFixture{
		consolidationCore: core, blockPosition: 1, deposit: deposit, treasury: treasury,
	}
	fixture.creditDeposit(t, core.nativeAsset, "100")
	db, blockchainID := core.db, core.blockchainID
	store, err := NewStore(db, policies)
	if err != nil {
		t.Fatal(err)
	}
	resolver := xrplSweepFixtureResolver{
		keys:  map[string]*xrplSweepKey{deposit.address: deposit, treasury.address: treasury},
		roles: map[string]SignerRole{},
	}
	executions, err := NewXRPLExecutionStore(db, policies, resolver)
	if err != nil {
		t.Fatal(err)
	}
	node := &stubXRPLNode{
		reference: xrplSweepFixtureReference,
		reading: XRPLAccountReading{
			Sequence:              xrplSweepAccountSequence,
			ValidatedLedger:       xrplSweepValidatedLedger,
			BalanceDrops:          xrplSweepNodeDrops,
			OwnerCount:            xrplSweepOwnerCount,
			ReserveBaseDrops:      xrplSweepReserveBase,
			ReserveIncrementDrops: xrplSweepReserveIncr,
		},
	}
	observation, err := NewXRPLObservationNetwork(
		blockchainID, xrplSweepFixtureReference, xrplSweepFixtureProvider, node,
	)
	if err != nil {
		t.Fatal(err)
	}
	planning, err := NewXRPLPlanningNetwork(
		blockchainID, xrplSweepFixtureReference, xrplSweepFixtureProvider, node,
		xrplSweepFeeDrops,
	)
	if err != nil {
		t.Fatal(err)
	}
	broadcaster := &stubXRPLBroadcaster{
		outcome: xrploutbound.SendAccepted, echoOwnHash: true,
	}
	worker, err := NewXRPLSweepWorker(
		store, executions, observation, planning, broadcaster,
		XRPLSweepWorkerConfig{
			Owner: xrplSweepFixtureOwner, LeaseDuration: 2 * time.Minute,
			PlanningPageSize: 50, NodeTimeout: 20 * time.Second,
			BroadcastTimeout: 15 * time.Second,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	fixture.store, fixture.executions, fixture.worker = store, executions, worker
	fixture.node, fixture.broadcaster, fixture.resolver = node, broadcaster, resolver
	fixture.observation, fixture.planning = observation, planning
	return fixture
}

// XRPL also records the transfer effect; without it the next round would still count the swept drops.
func (f *xrplSweepFixture) observeOutcome(
	t *testing.T, txHash string, feeDrops int64, succeeded bool,
) {
	t.Helper()
	blockID, txID, blockHash := f.writeOutcome(t, txHash, feeDrops, succeeded)
	if !succeeded {
		return
	}
	sweptDisplay := f.text(t, `
		SELECT amount_atomic::text FROM evm_sweep_native_plans AS plan
		  JOIN evm_sweep_leg_executions AS execution
		    ON execution.native_plan_id = plan.id
		  JOIN evm_sweep_signed_transaction_intents AS intent
		    ON intent.evm_sweep_leg_execution_id = execution.id
		 WHERE intent.tx_hash = ?`, txHash)
	swept, err := decimal.NewFromString(sweptDisplay)
	if err != nil {
		t.Fatalf("read the swept amount for %s: %v", txHash, err)
	}
	transferAmount := swept.Shift(-6).String()
	transferEventID, transferEffectID := uuid.New(), uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash,
			chain_transaction_id, event_key, tx_id, event_kind, source, status,
			finality, allowlist_revision, event_time, created_at, updated_at
		) VALUES (?, ?, ?, 42, ?, ?, ?, ?, 'transfer', 'node',
			'canonical', 'finalized', 1, now(), now(), now())`,
		transferEventID, f.blockchainID, blockID, blockHash, txID,
		"xrpl:"+txHash+":transfer", txHash)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind, created_at
		) VALUES (?, ?, ?, ?, 0, ?, ?, ?, (-?::numeric), ?, 'balance_delta', now())`,
		transferEffectID, f.blockchainID, transferEventID,
		"xrpl-sweep-out-"+txHash[2:10], f.nativeAsset, f.depositRowID,
		f.deposit.address, transferAmount, "-"+transferAmount)
}

func (f *xrplSweepFixture) core() *consolidationCore { return f.consolidationCore }

func (f *xrplSweepFixture) settle(t *testing.T) *SweepSettlementResult {
	t.Helper()
	if err := f.worker.SettleNext(context.Background()); err != nil {
		t.Fatalf("settle the XRP consolidation: %v", err)
	}
	return nil
}

// The landed consolidation is behind the new head, so the confirmed sum has already fallen by what was swept.
func (f *xrplSweepFixture) secondDeposit(t *testing.T) {
	t.Helper()
	f.advanceChain(t, 100)
	f.creditDeposit(t, f.nativeAsset, "40")
	f.node.reading.BalanceDrops = xrplSweepSecondNodeDrops
	f.node.reading.Sequence = xrplSweepAccountSequence + 1
	f.node.reading.ValidatedLedger = xrplSweepValidatedLedger + 100
}

func (f *xrplSweepFixture) queueSessions(ctx context.Context) error {
	return f.worker.QueueSessions(ctx)
}

func (f *xrplSweepFixture) secondRound(t *testing.T, first uuid.UUID) {
	t.Helper()
	second := f.sweepToBroadcast(t)
	if got := f.scalar(t, `
		SELECT count(DISTINCT tx_hash) FROM evm_sweep_signed_transaction_intents
		 WHERE blockchain_id = ?`, f.blockchainID); got != 2 {
		t.Fatalf("the two consolidations signed %d distinct transactions, want 2", got)
	}
	if got := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_sessions WHERE blockchain_id = ?
	`, f.blockchainID); got != 2 {
		t.Fatalf("the lane opened %d sessions, want 2 — a second round never started", got)
	}
	// The next sequence: reusing the first is refused as tefPAST_SEQ.
	if got := f.scalar(t, `
		SELECT account_sequence FROM xrpl_sweep_transaction_intents
		 WHERE blockchain_id = ? AND transaction_hash = ?
	`, f.blockchainID, second); got != int64(xrplSweepAccountSequence)+1 {
		t.Fatalf("the second consolidation signed sequence %d, want %d",
			got, xrplSweepAccountSequence+1)
	}
	// Planned against what is left; otherwise the same money would be swept twice.
	if got := f.text(t, `
		SELECT plan.amount_atomic::text
		  FROM evm_sweep_native_plans AS plan
		  JOIN evm_sweep_leg_executions AS execution
		    ON execution.native_plan_id = plan.id
		  JOIN evm_sweep_signed_transaction_intents AS intent
		    ON intent.evm_sweep_leg_execution_id = execution.id
		 WHERE intent.tx_hash = ?`, second); got != "40000000" {
		t.Fatalf("the second consolidation sweeps %s drops, want 40000000 "+
			"(41900020 confirmed - 1900000 retained - 20 fee)", got)
	}
}

func (f *xrplSweepFixture) signOnce(t *testing.T) (PreparationLease, *PreparedSweepAttempt) {
	t.Helper()
	return f.sweepToSignature(t)
}

// replay removes the keys and breaks the node first, so recovery must read committed evidence.
func (f *xrplSweepFixture) replay(t *testing.T, lease PreparationLease) *PreparedSweepAttempt {
	t.Helper()
	f.resolver.keys = map[string]*xrplSweepKey{}
	f.node.readingErr = errors.New("the node is gone")
	replayed, err := f.executions.PrepareXRPLSignedAttempt(context.Background(), lease, f.planning)
	if err != nil {
		t.Fatalf("replay the crashed XRP consolidation: %v", err)
	}
	return replayed
}

func (f *xrplSweepFixture) sidecar() string { return "xrpl_sweep_transaction_intents" }

// afterReplay hashes the replayed bytes rather than trusting the row's hash.
func (f *xrplSweepFixture) afterReplay(t *testing.T, first, replayed *PreparedSweepAttempt) {
	t.Helper()
	derived, err := xrploutbound.HashSignedBlob(replayed.SignedTransactionBytes())
	if err != nil {
		t.Fatalf("hash the replayed bytes: %v", err)
	}
	if derived != first.TxHash {
		t.Fatalf("the replayed bytes hash to %s, not to %s", derived, first.TxHash)
	}
}

// The XRPL fee shape ingestion writes; TestTheXRPLSweepFixtureSeedsWhatIngestionWrites pins it to the decoder.
const (
	xrplFeeEventKind   = "xrpl_transaction_fee"
	xrplEventKeyPrefix = "xrpl"
)

// Settlement needs the fee posting ingestion writes: run the real decoder and compare with what the fixture seeds.
func TestTheXRPLSweepFixtureSeedsWhatIngestionWrites(t *testing.T) {
	t.Parallel()
	source, destination := newXRPLSweepKey(t), newXRPLSweepKey(t)
	nativeID := uuid.New()
	decoder, err := chainxrpl.NewDecoder(chainxrpl.Asset{ChainAssetID: nativeID})
	if err != nil {
		t.Fatalf("build the XRPL decoder: %v", err)
	}
	txHash := strings.ToUpper(strings.Repeat("ab", 32))
	ledgerHash := strings.ToUpper(strings.Repeat("cd", 32))
	sent, fee := "99000000", "20"
	before, after := "100000000", "900000"
	target := destination.address
	decoded, err := decoder.Decode(chainxrpl.Observation{
		TxHash: txHash, LedgerHash: ledgerHash, LedgerIndex: 20_784_213,
		TransactionIndex: 0, Account: source.address, Destination: &target,
		TransactionType: "Payment", FeeDrops: fee,
		TransactionResult: chainxrpl.ResultSuccess,
		AffectedNodes: []chainxrpl.AffectedNode{
			{
				EntryType: chainxrpl.EntryTypeAccountRoot, Account: source.address,
				Balance: &after, PreviousBalance: &before,
			},
			{
				EntryType: chainxrpl.EntryTypeAccountRoot, Account: target,
				Balance: &sent, PreviousBalance: new(string),
			},
		},
	})
	if err != nil {
		t.Fatalf("decode a consolidation Payment: %v", err)
	}

	canonicalHash := txHash
	var fees []scanEventShape
	for _, event := range decoded.Events {
		if event.EventKind != xrplFeeEventKind {
			continue
		}
		fees = append(fees, scanEventShape{key: event.EventKey, effects: len(event.Effects),
			effectKey: event.Effects[0].EffectKey, kind: string(event.Effects[0].Kind),
			address: event.Effects[0].Address, raw: event.Effects[0].RawAmount})
	}
	if len(fees) != 1 {
		t.Fatalf("the decoder emitted %d %s events, and the fixtures seed exactly one; "+
			"events = %#v", len(fees), xrplFeeEventKind, decoded.Events)
	}
	got := fees[0]
	if want := xrplEventKeyPrefix + ":" + canonicalHash + ":fee"; got.key != want {
		t.Fatalf("fee event key = %s, want the seeded %s", got.key, want)
	}
	if got.effects != 1 || got.effectKey != "payer:"+source.address ||
		got.kind != string(models.ChainEffectKindFee) || got.address != source.address {
		t.Fatalf("fee effect = %+v, want one payer:%s fee effect", got, source.address)
	}
	if got.raw != "-"+fee {
		t.Fatalf("fee effect drops = %s, want -%s", got.raw, fee)
	}
}

type scanEventShape struct {
	key       string
	effects   int
	effectKey string
	kind      string
	address   string
	raw       string
}
