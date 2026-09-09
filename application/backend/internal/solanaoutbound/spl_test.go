package solanaoutbound

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	assetidentity "fiatless/internal/assets"
	"fiatless/internal/chainsync/provisioning"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
)

// splDecimals is deliberately NOT nine. A token amount scaled by the native
// decimals instead of the mint's own would be four hundred times the payment
// requested, and a six-decimal fixture is what makes that visible.
const splDecimals = 6

// destinationRentLamports is what a cluster reports as the rent-exempt minimum
// for a 165-byte token account. Written as its own constant so it can never be
// confused with the fee.
const destinationRentLamports int64 = 2_039_280

// newSPLFixture provisions a network whose withdrawal is an SPL token.
//
// The token account of the destination is NOT part of this fixture: whether it
// exists is what the node reports, and both answers are exercised.
func newSPLFixture(t *testing.T) *fixture {
	t.Helper()
	f := newNetworkFixture(t)
	f.mint = solanago.NewWallet().PublicKey().String()
	identity, err := assetidentity.NewSolanaFungible(
		string(assetidentity.SolanaOriginalTokenProgram), f.mint)
	if err != nil {
		t.Fatalf("canonical SPL identity: %v", err)
	}
	assetKey := identity.Key().String()
	tokenID := provisioning.DeriveCanonicalAssetID(f.blockchainID, assetKey)

	var nativeIdentity, coinID string
	if err := f.db.Raw(`
		SELECT identity::text, coin_id::text FROM chain_assets WHERE id = ?
	`, f.nativeAssetID).Row().Scan(&nativeIdentity, &coinID); err != nil {
		t.Fatalf("load the native asset: %v", err)
	}
	manifest, err := json.Marshal([]map[string]any{
		{
			"asset_id": f.nativeAssetID, "asset_key": "native", "standard": "native",
			"amount_model": "atomic_integer", "decimals": 9,
			"identity": json.RawMessage(nativeIdentity),
		},
		{
			"asset_id": tokenID, "asset_key": assetKey, "standard": "solana_spl",
			"amount_model": "atomic_integer", "decimals": splDecimals,
			"identity": identity.IdentityJSON(),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(manifest)
	mustExec(t, f.db, `
		INSERT INTO asset_allowlist_revisions (
			blockchain_id, revision, manifest, asset_count, content_hash,
			created_by, activated_at, created_at
		) VALUES (?, 2, ?::jsonb, 2, ?, 'solana-test', now(), now() - interval '1 second')`,
		f.blockchainID, string(manifest), hex.EncodeToString(sum[:]))
	mustExec(t, f.db, `
		INSERT INTO chain_assets (
			id, coin_id, blockchain_id, asset_key, standard, amount_model,
			decimals, identity, registered_revision
		) VALUES (?, ?::uuid, ?, ?, 'solana_spl', 'atomic_integer', ?, ?::jsonb, 2)`,
		tokenID, coinID, f.blockchainID, assetKey, splDecimals,
		string(identity.IdentityJSON()))
	// Active and withdrawable at revision 2, which is what loadExecution joins
	// the withdrawal's own allowlist_revision against.
	mustExec(t, f.db, `
		INSERT INTO chain_asset_states (
			chain_asset_id, blockchain_id, state, deposit_enabled, withdraw_enabled,
			sweep_enabled, allowlist_revision, verified_position, verification,
			created_at, updated_at
		) VALUES (?, ?, 'active', true, true, false, 2, ?,
			'{"source":"test"}'::jsonb, now(), now())`,
		tokenID, f.blockchainID, watermarkSlot)

	// Adopting the revision moves the scanner's checkpoint onto it. Publishing
	// without adopting is a chain-wide outage in production and, here, a spend
	// gate that refuses every reservation on the new revision.
	mustExec(t, f.db, `
		UPDATE chain_sync_checkpoints SET allowlist_revision = 2,
		       updated_at = clock_timestamp()
		 WHERE blockchain_id = ?`, f.blockchainID)

	f.assetID = tokenID
	f.seedAccount(t, tokenID)
	f.withdrawalID = f.seedWithdrawal(t, tokenID, 2, destinationPubkey)
	return f
}

func (f *fixture) splRequest(height, lastValid uint64, rent int64) SigningRequest {
	request := f.request(height, lastValid)
	request.DestinationAccountRentLamports = rent
	return request
}

func (f *fixture) intentScalar(t *testing.T, column string) string {
	t.Helper()
	return f.scalar(t, `
		SELECT COALESCE(`+column+`::text, '<null>')
		  FROM solana_transaction_intents WHERE withdrawal_id = ?`, f.withdrawalID)
}

// TestADisabledAssetIsNotAdmittedForSigning.
//
// withdraw_enabled is the operator's stop button, and outbound.ExecutionSource
// applies it for every chain that shares that statement. Until this test
// nothing anywhere asserted that it refuses: every other case crosses the
// predicate in the admitting direction only, so dropping it would have left
// the whole suite green while a deployment paid out of an asset its operator
// had closed. The sibling fence, state = 'active', needs no case of its own —
// ck_chain_asset_states_capabilities refuses a non-active state that still has
// withdraw_enabled set, so it cannot be reached independently of this one.
//
// The assertion names ErrNotAdmitted: "the claim failed" would also pass on a
// typo in this test's own UPDATE.
func TestADisabledAssetIsNotAdmittedForSigning(t *testing.T) {
	f := newSPLFixture(t)
	mustExec(t, f.db, `
		UPDATE chain_asset_states SET withdraw_enabled = false,
		       updated_at = clock_timestamp()
		 WHERE chain_asset_id = ? AND blockchain_id = ?`, f.assetID, f.blockchainID)
	_, err := f.store.Claim(
		context.Background(), "worker-1", []uuid.UUID{f.blockchainID}, 5*time.Minute)
	if !errors.Is(err, ErrNotAdmitted) {
		t.Fatalf("claim error = %v, want %v", err, ErrNotAdmitted)
	}
}

// TestAnSPLWithdrawalSignsInTheMintsOwnDecimals.
//
// The store used to hardcode standard='native', so a deployment could take SPL
// deposits — the canonical decoder has parsed them since the scanner landed —
// and never pay one out. The scaling is the part that has to be right twice: the
// amount is the WITHDRAWAL ASSET's atomic unit, so 2.5 of a six-decimal token is
// 2500000. Scaling it by the native nine would sign away four hundred times the
// payment, and every constraint on the row would still pass.
func TestAnSPLWithdrawalSignsInTheMintsOwnDecimals(t *testing.T) {
	f := newSPLFixture(t)
	execution := f.claim(t)
	if execution.Mint != f.mint {
		t.Fatalf("execution mint = %q, want the allowlisted %q", execution.Mint, f.mint)
	}
	if execution.AmountAtomic != 2_500_000 {
		t.Fatalf("amount = %d, want 2500000 at the mint's six decimals", execution.AmountAtomic)
	}
	if execution.AssetDecimals != splDecimals || execution.NativeDecimals != lamportDecimals {
		t.Fatalf("decimals = asset %d native %d",
			execution.AssetDecimals, execution.NativeDecimals)
	}

	// The destination already holds this mint, so nothing is created and no rent
	// is spent.
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.splRequest(100_000, 100_100, 0))
	if err != nil {
		t.Fatalf("prepare an SPL withdrawal: %v", err)
	}
	if prepared.RentReservationID != nil || prepared.RentLamports != 0 {
		t.Fatalf("an existing token account was charged rent: %#v", prepared)
	}

	plan := f.signer.seen
	if plan.Mint != f.mint || plan.Amount != 2_500_000 || plan.Decimals != splDecimals {
		t.Fatalf("signed plan = %#v", plan)
	}
	if plan.CreateDestinationAccount {
		t.Fatal("an existing token account was created again")
	}
	// The instruction names ACCOUNTS. Signing the owners would move the token to
	// addresses that hold nothing.
	source, err := AssociatedTokenAccount(sourcePubkey, f.mint)
	if err != nil {
		t.Fatal(err)
	}
	destination, err := AssociatedTokenAccount(destinationPubkey, f.mint)
	if err != nil {
		t.Fatal(err)
	}
	if plan.SourceTokenAccount != source || plan.DestinationTokenAccount != destination {
		t.Fatalf("plan token accounts = %q -> %q, want %q -> %q",
			plan.SourceTokenAccount, plan.DestinationTokenAccount, source, destination)
	}
	if source == sourcePubkey || destination == destinationPubkey {
		t.Fatal("the fixture cannot tell an owner from its token account")
	}

	// And the durable intent records the token shape, not a lamport one.
	if got := f.intentScalar(t, "amount_lamports"); got != "<null>" {
		t.Fatalf("SPL intent carries amount_lamports = %s", got)
	}
	if got := f.intentScalar(t, "token_amount"); got != "2500000" {
		t.Fatalf("intent token_amount = %s, want 2500000", got)
	}
	if got := f.intentScalar(t, "token_mint"); got != f.mint {
		t.Fatalf("intent mint = %s, want %s", got, f.mint)
	}
	if got := f.intentScalar(t, "rent_lamports"); got != "0" {
		t.Fatalf("intent rent = %s, want none", got)
	}
}

// TestAMissingDestinationTokenAccountIsCreatedAndItsRentIsPosted.
//
// A Solana wallet does not hold a token; a separate account derived from
// (owner, mint) does, and it must be rent-exempt before anything can be sent to
// it. Creating it costs the treasury roughly four hundred times a signature fee,
// and that cost cannot ride on the network-fee posting — that one must equal
// chain_transactions.fee exactly, which is the signature fee alone. Leaving it
// out entirely is what makes it an unexplained balance drop: the ledger would
// claim more SOL than the chain holds, by the rent of every account this system
// has ever opened.
func TestAMissingDestinationTokenAccountIsCreatedAndItsRentIsPosted(t *testing.T) {
	f := newSPLFixture(t)
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(context.Background(),
		execution.Lease, f.signer,
		f.splRequest(100_000, 100_100, destinationRentLamports))
	if err != nil {
		t.Fatalf("prepare an SPL withdrawal to a fresh destination: %v", err)
	}
	if !f.signer.seen.CreateDestinationAccount {
		t.Fatal("a missing token account was not created in the same transaction")
	}
	if prepared.RentReservationID == nil ||
		prepared.RentLamports != destinationRentLamports {
		t.Fatalf("prepared = %#v, want a rent hold of %d",
			prepared, destinationRentLamports)
	}
	if got := f.intentScalar(t, "rent_lamports"); got != "2039280" {
		t.Fatalf("intent rent = %s, want the funded amount", got)
	}

	// Held, not merely intended. Without the hold two withdrawals opening two
	// accounts can each believe the same lamports are theirs.
	if got := f.scalar(t, `
		SELECT COALESCE((SELECT amount::text FROM withdrawal_reservations
		  WHERE withdrawal_id = ? AND purpose = 'account_rent' AND status = 'active'),
		  '<none>')
	`, f.withdrawalID); got != "0.00203928" {
		t.Fatalf("rent hold = %s SOL, want 0.00203928", got)
	}

	if _, err := f.store.Broadcast(context.Background(), prepared,
		func(context.Context, string) (SendOutcome, string, error) {
			return SendAccepted, "sig", nil
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	f.observeInclusion(t, prepared.TxHash, prepared.FeeLamports)
	if err := f.store.SettleNext(context.Background(), "settler-1"); err != nil {
		t.Fatalf("settle an SPL withdrawal: %v", err)
	}
	if got := f.status(t); got != "confirmed" {
		t.Fatalf("withdrawal is %s, want confirmed", got)
	}

	// Three debits, each naming what it was: the token principal, the signature
	// fee, and the rent.
	for _, expected := range []struct{ role, asset, amount string }{
		{"principal", f.assetID.String(), "2.5"},
		{"network_fee", f.nativeAssetID.String(), "0.000005"},
		{"rent", f.nativeAssetID.String(), "0.00203928"},
	} {
		got := f.scalar(t, `
			SELECT COALESCE(
				(SELECT chain_asset_id::text || ' ' || amount::text
				   FROM project_asset_postings
				  WHERE withdrawal_id = ? AND source_type = 'withdrawal_settlement'
				    AND role = ? AND direction = 'debit'), '<none>')
		`, f.withdrawalID, expected.role)
		if got != expected.asset+" "+expected.amount {
			t.Fatalf("%s posting = %s, want %s %s",
				expected.role, got, expected.asset, expected.amount)
		}
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'consumed'
	`, f.withdrawalID); got != "3" {
		t.Fatalf("consumed holds = %s, want principal, fee and rent", got)
	}
}

// TestTheDatabaseRefusesARentPostingNoIntentFunded.
//
// Rent is the one settlement amount no chain reports on its own — a payer's
// native debit is the fee plus the rent as a single number — so the amount here
// comes from this system's own record rather than from the chain. That makes the
// evidence tying it to a landed transaction the whole guard, and it is the
// database's to hold: a rent posting whose amount no intent funded is a debit
// against a project for money nothing spent.
func TestTheDatabaseRefusesARentPostingNoIntentFunded(t *testing.T) {
	f := newSPLFixture(t)
	execution := f.claim(t)
	// The destination already had its token account, so this transaction funded
	// NOTHING: its intent records rent_lamports = 0.
	prepared, err := f.store.PrepareSignedTransaction(context.Background(),
		execution.Lease, f.signer, f.splRequest(100_000, 100_100, 0))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared,
		func(context.Context, string) (SendOutcome, string, error) {
			return SendAccepted, "sig", nil
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	f.observeInclusion(t, prepared.TxHash, prepared.FeeLamports)
	if err := f.store.SettleNext(context.Background(), "settler-1"); err != nil {
		t.Fatalf("settle: %v", err)
	}

	// Nothing in this lane writes the posting below; that is the point. The
	// question is what stops it once something does, and on a money path the
	// answer has to be the database rather than the worker that chose not to.
	var nativeAccountID uuid.UUID
	if err := f.db.Raw(`
		SELECT id FROM project_asset_accounts
		 WHERE project_id = ? AND blockchain_id = ? AND chain_asset_id = ?
	`, defaultProjectID, f.blockchainID, f.nativeAssetID).Row().
		Scan(&nativeAccountID); err != nil {
		t.Fatalf("load the native project account: %v", err)
	}
	err = f.db.Exec(`
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, project_id, blockchain_id, chain_asset_id,
			direction, amount, raw_amount, role, source_type, withdrawal_id,
			created_by, effective_at
		) VALUES (?, ?, ?, ?, ?, 'debit', 0.00203928::numeric, '0.00203928',
			'rent', 'withdrawal_settlement', ?, 'settler-1', clock_timestamp())`,
		uuid.New(), nativeAccountID, defaultProjectID, f.blockchainID,
		f.nativeAssetID, f.withdrawalID).Error
	assertPostgresRefusal(t, err, "23514", "rent settlement requires the landed intent")
}

// TestASignerRefusesATokenAccountItDoesNotDerive.
//
// An SPL instruction names token ACCOUNTS, never owners. A wrong destination
// account sends the right amount of the right token to somebody else, and every
// check on the owner addresses still passes — which is why the signer re-derives
// rather than trusting what it is handed.
func TestASignerRefusesATokenAccountItDoesNotDerive(t *testing.T) {
	signer := deterministicSigner(t, 11)
	mint := solanago.NewWallet().PublicKey().String()
	destination := solanago.NewWallet().PublicKey().String()
	source, err := AssociatedTokenAccount(signer.Address(), mint)
	if err != nil {
		t.Fatal(err)
	}
	destinationAccount, err := AssociatedTokenAccount(destination, mint)
	if err != nil {
		t.Fatal(err)
	}
	plan := TransferPlan{
		From: signer.Address(), To: destination, Amount: 2_500_000,
		Blockhash: aBlockhash(t), Mint: mint, Decimals: splDecimals,
		SourceTokenAccount: source, DestinationTokenAccount: destinationAccount,
	}
	if _, _, err := signer.Sign(plan); err != nil {
		t.Fatalf("sign a correctly derived SPL transfer: %v", err)
	}

	// Somebody else's token account for the same mint.
	stranger, err := AssociatedTokenAccount(
		solanago.NewWallet().PublicKey().String(), mint)
	if err != nil {
		t.Fatal(err)
	}
	plan.DestinationTokenAccount = stranger
	_, _, err = signer.Sign(plan)
	if !errors.Is(err, ErrInvalidSigner) ||
		!strings.Contains(err.Error(), "which derives") {
		t.Fatalf("signer accepted a foreign destination token account: %v", err)
	}
}

// TestRecoveryStillResolvesAnSPLWithdrawal proves the token shape did not slip
// out of the one guarantee this chain rests on. Solana has no nonce, so a
// withdrawal that never landed is only safe to re-sign once its blockhash has
// aged out and ingestion has read past it — and that reasoning is stated in
// solana_transaction_intents, which an SPL row populates differently.
func TestRecoveryStillResolvesAnSPLWithdrawal(t *testing.T) {
	f := newSPLFixture(t)
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(context.Background(),
		execution.Lease, f.signer,
		f.splRequest(100_000, 100_100, destinationRentLamports))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared,
		func(context.Context, string) (SendOutcome, string, error) {
			return SendAmbiguous, "", errors.New("connection reset")
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	if err := f.recover(t, 100_050, 100_050); !errors.Is(err, ErrStillLive) {
		t.Fatalf("recovery acted while the blockhash was still valid: %v", err)
	}
	if err := f.recover(t, 100_101, 100_101); err != nil {
		t.Fatalf("recovery after the blockhash aged out: %v", err)
	}
	if got := f.status(t); got != "queued" {
		t.Fatalf("withdrawal is %s after recovery, want queued", got)
	}
	// Including the rent hold: nothing was funded, so nothing stays reserved.
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'
	`, f.withdrawalID); got != "0" {
		t.Fatalf("active holds = %s after recovery, want none", got)
	}
}
