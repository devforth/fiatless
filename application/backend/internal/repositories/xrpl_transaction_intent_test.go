package repositories_test

import (
	"context"
	"strings"
	"testing"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Real-shaped XRPL classic addresses. They are base58 and CASE SIGNIFICANT, which
// is why nothing in migration 44 folds them.
const (
	xrplSource      = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	xrplDestination = "rPT1Sjq2YGrBMTttX4GZHjKu9dyfzbpAYe"
)

type xrplIntentFixture struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	assetID      uuid.UUID
	withdrawalID uuid.UUID
	owner        string
	fence        int64
	generation   int64
}

func seedXRPLIntentFixture(t *testing.T) *xrplIntentFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)

	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	testutil.MustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol, is_active)
		VALUES (?, ?, 'XRP', 'XRP', true)`, coinID, "xrp-"+suffix)
	testutil.MustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'XRPL', 'XRP', ?, true)`, chainID, "xrpl-"+suffix, coinID)
	testutil.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'XRPL intent test', 'XRP', 'testnet')`, blockchainID, chainID)

	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "xrpl", Reference: "1",
		NativeDecimals: 6, RequiredConfirmations: 1,
		ProvisioningReason: "xrpl intent test", VerificationSource: "test",
	}}, "xrpl-intent-test"); err != nil {
		t.Fatalf("provision the canonical XRPL configuration: %v", err)
	}

	var assetID uuid.UUID
	if err := db.Raw(`
		SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'
	`, blockchainID).Row().Scan(&assetID); err != nil {
		t.Fatalf("load the native asset: %v", err)
	}

	withdrawalID := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO withdrawals (
			id, project_id, blockchain_id, chain_asset_id, allowlist_revision,
			source, amount, raw_amount, destination_type, destination_address,
			fee_policy, status, next_attempt_at, requested_by, created_at, updated_at
		) VALUES (?, ?, ?, ?, 1, 'treasury', 10, '10', 'address', ?,
			'normal', 'queued', now(), 'xrpl-test', now(), now())`,
		withdrawalID, outboundDefaultProjectID, blockchainID, assetID, xrplDestination)

	owner := "xrpl-outbound-test"
	fence := claimOutboundWithdrawal(t, db, withdrawalID, owner)
	return &xrplIntentFixture{
		db: db, blockchainID: blockchainID, assetID: assetID,
		withdrawalID: withdrawalID, owner: owner, fence: fence, generation: 1,
	}
}

// xrplIntent is one signed XRPL transaction.
type xrplIntent struct {
	sequence       int64
	lastLedger     int64
	signedAtLedger int64
	source         string
	destination    string
	seed           byte
}

func (f *xrplIntentFixture) sign(t *testing.T, intent xrplIntent) error {
	t.Helper()
	f.generation++
	intentID := uuid.New()
	digest := make([]byte, 32)
	digest[0] = intent.seed
	source := intent.source
	if source == "" {
		source = xrplSource
	}
	destination := intent.destination
	if destination == "" {
		destination = xrplDestination
	}
	if err := f.db.Exec(`
		INSERT INTO signed_transaction_intents (
			id, withdrawal_id, project_id, blockchain_id, chain_asset_id,
			signing_generation, withdrawal_fencing_token, protocol,
			protocol_identity, tx_hash, signed_transaction_bytes,
			signed_transaction_sha256, serializer, signer_key_reference,
			signer_key_version, signed_by, signed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, 'xrpl', '{}'::jsonb, ?, ?, ?,
			'xrpl-binary-v1', ?, 'local-signer-v1', ?, now())
	`, intentID, f.withdrawalID, outboundDefaultProjectID, f.blockchainID,
		f.assetID, f.generation, f.fence,
		"0x"+strings.Repeat("0", 62)+strings.ToLower(string("0123456789abcdef"[intent.seed%16]))+"0",
		[]byte{intent.seed, 0x02}, digest,
		"local-chain-signer-binding-v1:"+f.blockchainID.String(), f.owner).Error; err != nil {
		t.Fatalf("seed the signed transaction intent: %v", err)
	}

	return f.db.Exec(`
		INSERT INTO xrpl_transaction_intents (
			signed_transaction_intent_id, withdrawal_id, project_id, blockchain_id,
			account_sequence, last_ledger_sequence, signed_at_ledger,
			source_address, destination_address, amount_drops, fee_drops
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 10000000, 12)
	`, intentID, f.withdrawalID, outboundDefaultProjectID, f.blockchainID,
		intent.sequence, intent.lastLedger, intent.signedAtLedger,
		source, destination).Error
}

func (f *xrplIntentFixture) count(t *testing.T) int64 {
	t.Helper()
	var total int64
	if err := f.db.Raw(`
		SELECT count(*) FROM xrpl_transaction_intents WHERE withdrawal_id = ?
	`, f.withdrawalID).Row().Scan(&total); err != nil {
		t.Fatalf("count intents: %v", err)
	}
	return total
}

// TestReSigningAtTheSameSequenceIsAllowed. XRPL consumes a sequence on inclusion
// and rejects any other transaction bearing it, so two signings at one sequence
// are mutually exclusive on chain. That makes a fee bump free — exactly as on EVM,
// and unlike Tron where nothing on chain would stop both.
func TestReSigningAtTheSameSequenceIsAllowed(t *testing.T) {
	f := seedXRPLIntentFixture(t)
	if err := f.sign(t, xrplIntent{
		sequence: 42, signedAtLedger: 1000, lastLedger: 1020, seed: 1,
	}); err != nil {
		t.Fatalf("first signing: %v", err)
	}
	// The same sequence, a later window, a higher fee.
	if err := f.sign(t, xrplIntent{
		sequence: 42, signedAtLedger: 1010, lastLedger: 1030, seed: 2,
	}); err != nil {
		t.Fatalf("re-signing at the same sequence must be allowed: %v", err)
	}
	if got := f.count(t); got != 2 {
		t.Fatalf("intents = %d, want both signings recorded", got)
	}
}

// TestADifferentSequenceIsRefusedWhileTheWindowIsOpen is the single-send rule.
//
// Two different sequences are two independently includable transactions: XRPL
// will accept both, in order, and the withdrawal would be paid twice.
func TestADifferentSequenceIsRefusedWhileTheWindowIsOpen(t *testing.T) {
	f := seedXRPLIntentFixture(t)
	if err := f.sign(t, xrplIntent{
		sequence: 42, signedAtLedger: 1000, lastLedger: 1020, seed: 1,
	}); err != nil {
		t.Fatalf("first signing: %v", err)
	}
	// Ledger 1010 is still inside the first intent's window, which closes at 1020.
	err := f.sign(t, xrplIntent{
		sequence: 43, signedAtLedger: 1010, lastLedger: 1030, seed: 2,
	})
	if err == nil {
		t.Fatal("a second sequence was accepted while the first could still be included")
	}
	if !strings.Contains(err.Error(), "still open") {
		t.Fatalf("refused for the wrong reason: %v", err)
	}
	if got := f.count(t); got != 1 {
		t.Fatalf("intents = %d, want only the first", got)
	}
}

// TestADifferentSequenceIsAllowedOnceTheLedgerHasPassed is XRPL's definitive
// proof of non-delivery, and the reason this chain needs no reconciliation lane.
//
// Once a ledger at or above LastLedgerSequence is validated, the transaction can
// never be included by anyone. A ledger index is not a timestamp: it cannot drift,
// so unlike a clock-based window there is nothing to be conservative about.
func TestADifferentSequenceIsAllowedOnceTheLedgerHasPassed(t *testing.T) {
	f := seedXRPLIntentFixture(t)
	if err := f.sign(t, xrplIntent{
		sequence: 42, signedAtLedger: 1000, lastLedger: 1020, seed: 1,
	}); err != nil {
		t.Fatalf("first signing: %v", err)
	}
	// The window closing is not enough on its own: the rule requires that THIS
	// deployment has read past it, because a node in a load-balanced pool can be
	// ahead of the one that accepted the first submit. Advance the canonical
	// checkpoint the way ingestion would.
	f.ingestThrough(t, 1021)

	// Signing at ledger 1021: the first intent's window closed at 1020.
	if err := f.sign(t, xrplIntent{
		sequence: 43, signedAtLedger: 1021, lastLedger: 1040, seed: 2,
	}); err != nil {
		t.Fatalf("a new sequence after the window closed must be allowed: %v", err)
	}
	if got := f.count(t); got != 2 {
		t.Fatalf("intents = %d, want both", got)
	}
}

// TestTheLedgerWindowMustBeForwardLookingAndBounded. A window that has already
// closed is dead on arrival; one far ahead leaves a signed transaction includable
// for hours and makes the no-send proof unreachable in practice.
func TestTheLedgerWindowMustBeForwardLookingAndBounded(t *testing.T) {
	for name, intent := range map[string]xrplIntent{
		"already closed": {sequence: 42, signedAtLedger: 1000, lastLedger: 1000, seed: 1},
		"behind":         {sequence: 42, signedAtLedger: 1000, lastLedger: 999, seed: 1},
		"too far ahead":  {sequence: 42, signedAtLedger: 1000, lastLedger: 1400, seed: 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := seedXRPLIntentFixture(t)
			err := f.sign(t, intent)
			if err == nil {
				t.Fatal("an unusable ledger window was accepted")
			}
			if !strings.Contains(err.Error(), "ck_xrpl_transaction_intents_window") {
				t.Fatalf("refused for the wrong reason: %v", err)
			}
		})
	}
}

// TestXRPLAddressesAreNotCaseFolded. Classic addresses are base58 and case
// significant. A CHECK that admitted only one case — or any lower() in the
// predicate — would refuse legitimate addresses, and the mixed case here is what
// proves it does not.
func TestXRPLAddressesAreNotCaseFolded(t *testing.T) {
	f := seedXRPLIntentFixture(t)
	if !strings.ContainsAny(xrplSource, "ABCDEFGHJKLMNPQRSTUVWXYZ") ||
		!strings.ContainsAny(xrplSource, "abcdefghijkmnopqrstuvwxyz") {
		t.Fatal("the fixture address is not mixed case, so it proves nothing")
	}
	if err := f.sign(t, xrplIntent{
		sequence: 42, signedAtLedger: 1000, lastLedger: 1020, seed: 1,
	}); err != nil {
		t.Fatalf("a mixed-case XRPL address was refused: %v", err)
	}
}

// TestAnXRPLIntentIsImmutable.
func TestAnXRPLIntentIsImmutable(t *testing.T) {
	f := seedXRPLIntentFixture(t)
	if err := f.sign(t, xrplIntent{
		sequence: 42, signedAtLedger: 1000, lastLedger: 1020, seed: 1,
	}); err != nil {
		t.Fatalf("sign: %v", err)
	}
	for name, query := range map[string]string{
		"update": `UPDATE xrpl_transaction_intents SET fee_drops = 1 WHERE withdrawal_id = ?`,
		"delete": `DELETE FROM xrpl_transaction_intents WHERE withdrawal_id = ?`,
	} {
		t.Run(name, func(t *testing.T) {
			err := f.db.Exec(query, f.withdrawalID).Error
			if err == nil || !strings.Contains(err.Error(), "immutable") {
				t.Fatalf("expected an immutability refusal, got %v", err)
			}
		})
	}
}

// TestAPaymentToItselfIsRefused. XRPL would accept it, and it would burn the fee
// while moving nothing — a withdrawal that reports success and delivers nothing.
func TestAPaymentToItselfIsRefused(t *testing.T) {
	f := seedXRPLIntentFixture(t)
	err := f.sign(t, xrplIntent{
		sequence: 42, signedAtLedger: 1000, lastLedger: 1020,
		source: xrplSource, destination: xrplSource, seed: 1,
	})
	if err == nil {
		t.Fatal("a self-payment was accepted")
	}
	// xrplSource is a well-formed r-address, so the destination-format half of
	// this compound CHECK is satisfied by construction; only the source<>
	// destination half can be failing, which is what makes naming the
	// constraint here still identify this specific rule despite the CHECK
	// covering two conditions at once.
	if got := postgresConstraint(err); got != "xrpl_transaction_intents_check" {
		t.Fatalf("self-payment was refused by %q, want xrpl_transaction_intents_check: %v", got, err)
	}
}

// ingestThrough records that this deployment has read the XRPL ledger through
// the given index, which is what the single-send rule asks about — not what a
// node claims the current ledger is. A deployment with no canonical checkpoint
// has read nothing and can prove nothing absent, which is why the rule refuses
// a second sequence until this row exists and has passed the window.
func (f *xrplIntentFixture) ingestThrough(t *testing.T, ledger int64) {
	t.Helper()
	if err := f.db.Exec(`
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, allowlist_revision, version,
			next_position, scanner_stale, created_at, updated_at
		) VALUES (gen_random_uuid(), ?, 'live:xrpl:canonical:v1', 1, 1, ?,
			false, now(), now())
		ON CONFLICT (blockchain_id, stream) DO UPDATE
		   SET next_position = GREATEST(chain_sync_checkpoints.next_position, EXCLUDED.next_position),
		       updated_at = clock_timestamp()
	`, f.blockchainID, ledger+1).Error; err != nil {
		t.Fatalf("record ingestion through ledger %d: %v", ledger, err)
	}
}

// TestADifferentSequenceIsRefusedUntilThisDeploymentHasReadThatFar is the other
// half of the rule, and the reason it is not simply "has the window closed".
//
// The window index the worker compares against comes from a NODE. In a
// load-balanced rippled pool the node answering now can be ahead of the one
// that accepted the first submit, so a worker can believe the window closed
// while this deployment has not read those ledgers — and therefore has not seen
// the transaction that may be sitting in them. Signing a second sequence then
// pays twice.
func TestADifferentSequenceIsRefusedUntilThisDeploymentHasReadThatFar(t *testing.T) {
	f := seedXRPLIntentFixture(t)
	if err := f.sign(t, xrplIntent{
		sequence: 42, signedAtLedger: 1000, lastLedger: 1020, seed: 1,
	}); err != nil {
		t.Fatalf("first signing: %v", err)
	}
	// The node says 1021 — past the first window — while ingestion has only
	// reached 1005.
	f.ingestThrough(t, 1005)

	err := f.sign(t, xrplIntent{
		sequence: 43, signedAtLedger: 1021, lastLedger: 1040, seed: 2,
	})
	if err == nil {
		t.Fatal("a second sequence was admitted on a node's word alone")
	}
	if !strings.Contains(err.Error(), "still open as far as this deployment has ingested") {
		t.Fatalf("refused for the wrong reason: %v", err)
	}
	if got := f.count(t); got != 1 {
		t.Fatalf("intents = %d, want only the first", got)
	}
}

// TestAnXRPLAccountReserveObservationOnlyMovesForward pins
// xrpl_account_reserves_move_forward (migration 8). The reserve is what the
// ledger will enforce on the next Payment; a row that could be deleted or wound
// back to an older ledger would let a plan spend the reserve the account no
// longer has.
func TestAnXRPLAccountReserveObservationOnlyMovesForward(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedConfirmationBlockchain(t, db, "xrplreserve", "testnet")
	const account = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	testutil.MustExec(t, db, `
		INSERT INTO xrpl_account_reserves (
			blockchain_id, account_address, xrp_balance_drops, owner_count,
			reserve_base_drops, reserve_increment_drops, observed_ledger, observed_at
		) VALUES (?, ?, 100000000, 2, 1000000, 200000, 4200000, clock_timestamp())`,
		blockchainID, account)
	err := db.Exec(`
		UPDATE xrpl_account_reserves SET observed_ledger = 4199999
		 WHERE blockchain_id = ? AND account_address = ?`, blockchainID, account).Error
	if postgresCode(err) != "55000" || !strings.Contains(err.Error(), "moves backwards") {
		t.Fatalf("backwards reserve observation error = %v, want 55000 naming the regression", err)
	}
	err = db.Exec(`
		DELETE FROM xrpl_account_reserves WHERE blockchain_id = ? AND account_address = ?`,
		blockchainID, account).Error
	if postgresCode(err) != "55000" || !strings.Contains(err.Error(), "not deleted") {
		t.Fatalf("reserve observation delete error = %v, want 55000", err)
	}
	// The positive half: a newer ledger is accepted, so the guard is not "refuse
	// every update".
	testutil.MustExec(t, db, `
		UPDATE xrpl_account_reserves SET observed_ledger = 4200001, owner_count = 3
		 WHERE blockchain_id = ? AND account_address = ?`, blockchainID, account)
}
