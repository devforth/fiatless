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

// Deliberately not 9, so a native-decimals scaling bug is visible.
const splDecimals = 6

// The cluster's rent-exempt minimum for a 165-byte token account.
const destinationRentLamports int64 = 2_039_280

func newSPLFixture(t *testing.T) *fixture {
	t.Helper()
	f, _ := newSPLFixtureOf(t, 1)
	return f
}

type splToken struct {
	assetID uuid.UUID
	mint    string
}

// A network listing count SPL tokens at revision 2, each with a funded account; the fixture's asset and withdrawal
// are the first token's.
func newSPLFixtureOf(t *testing.T, count int) (*fixture, []splToken) {
	t.Helper()
	f := newNetworkFixture(t)
	var nativeIdentity, coinID string
	if err := f.db.Raw(`
		SELECT identity::text, coin_id::text FROM chain_assets WHERE id = ?
	`, f.nativeAssetID).Row().Scan(&nativeIdentity, &coinID); err != nil {
		t.Fatalf("load the native asset: %v", err)
	}
	entries := []map[string]any{{
		"asset_id": f.nativeAssetID, "asset_key": "native", "standard": "native",
		"amount_model": "atomic_integer", "decimals": 9,
		"identity": json.RawMessage(nativeIdentity),
	}}
	type listed struct {
		splToken
		key      string
		identity json.RawMessage
	}
	var tokens []listed
	for range count {
		mint := solanago.NewWallet().PublicKey().String()
		identity, err := assetidentity.NewSolanaFungible(
			string(assetidentity.SolanaOriginalTokenProgram), mint)
		if err != nil {
			t.Fatalf("canonical SPL identity: %v", err)
		}
		key := identity.Key().String()
		token := listed{splToken{provisioning.DeriveCanonicalAssetID(f.blockchainID, key), mint}, key,
			identity.IdentityJSON()}
		tokens = append(tokens, token)
		entries = append(entries, map[string]any{
			"asset_id": token.assetID, "asset_key": key, "standard": "solana_spl",
			"amount_model": "atomic_integer", "decimals": splDecimals,
			"identity": token.identity,
		})
	}
	manifest, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(manifest)
	mustExec(t, f.db, `
		INSERT INTO asset_allowlist_revisions (
			blockchain_id, revision, manifest, asset_count, content_hash,
			created_by, activated_at, created_at
		) VALUES (?, 2, ?::jsonb, ?, ?, 'solana-test', now(), now() - interval '1 second')`,
		f.blockchainID, string(manifest), len(entries), hex.EncodeToString(sum[:]))
	var listedTokens []splToken
	for _, token := range tokens {
		mustExec(t, f.db, `
			INSERT INTO chain_assets (
				id, coin_id, blockchain_id, asset_key, standard, amount_model,
				decimals, identity, registered_revision
			) VALUES (?, ?::uuid, ?, ?, 'solana_spl', 'atomic_integer', ?, ?::jsonb, 2)`,
			token.assetID, coinID, f.blockchainID, token.key, splDecimals, string(token.identity))
		mustExec(t, f.db, `
			INSERT INTO chain_asset_states (
				chain_asset_id, blockchain_id, state, deposit_enabled, withdraw_enabled,
				sweep_enabled, allowlist_revision, verified_position, verification,
				created_at, updated_at
			) VALUES (?, ?, 'active', true, true, false, 2, ?,
				'{"source":"test"}'::jsonb, now(), now())`,
			token.assetID, f.blockchainID, watermarkSlot)
		listedTokens = append(listedTokens, token.splToken)
	}

	// Publishing a revision without adopting it makes the spend gate refuse every reservation.
	mustExec(t, f.db, `
		UPDATE chain_sync_checkpoints SET allowlist_revision = 2,
		       updated_at = clock_timestamp()
		 WHERE blockchain_id = ?`, f.blockchainID)

	f.assetID, f.mint = listedTokens[0].assetID, listedTokens[0].mint
	for _, token := range listedTokens {
		f.seedAccount(t, token.assetID)
	}
	f.withdrawalID = f.seedWithdrawal(t, f.assetID, 2, destinationPubkey)
	return f, listedTokens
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

	// Rent 0: the destination already holds this mint.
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

// Rent is its own posting: the network-fee posting must equal chain_transactions.fee exactly.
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

// No chain reports rent on its own, so only the landed intent can justify a rent posting.
func TestTheDatabaseRefusesARentPostingNoIntentFunded(t *testing.T) {
	f := newSPLFixture(t)
	execution := f.claim(t)
	// Funds nothing: the intent records rent_lamports = 0.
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

	var nativeAccountID uuid.UUID
	if err := f.db.Raw(`
		SELECT id FROM project_asset_accounts
		 WHERE blockchain_id = ? AND chain_asset_id = ?
	`, f.blockchainID, f.nativeAssetID).Row().
		Scan(&nativeAccountID); err != nil {
		t.Fatalf("load the native asset account: %v", err)
	}
	err = f.db.Exec(`
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, blockchain_id, chain_asset_id,
			direction, amount, raw_amount, role, source_type, withdrawal_id,
			created_by, effective_at
		) VALUES (?, ?, ?, ?, 'debit', 0.00203928::numeric, '0.00203928',
			'rent', 'withdrawal_settlement', ?, 'settler-1', clock_timestamp())`,
		uuid.New(), nativeAccountID, f.blockchainID,
		f.nativeAssetID, f.withdrawalID).Error
	assertPostgresRefusal(t, err, "23514", "rent settlement requires the landed intent")
}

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
	if err := f.recover(t, pastExpiry, pastExpiry); err != nil {
		t.Fatalf("recovery after the blockhash aged out: %v", err)
	}
	if got := f.status(t); got != "queued" {
		t.Fatalf("withdrawal is %s after recovery, want queued", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'
	`, f.withdrawalID); got != "0" {
		t.Fatalf("active holds = %s after recovery, want none", got)
	}
}
