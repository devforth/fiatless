package confirmationworker

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The fee payer's lamport delta, fee added back, where CreateIdempotent found its address already holding some.
func recordRentPaid(t *testing.T, db *gorm.DB, txID uuid.UUID, lamports int64) {
	t.Helper()
	testutil.MustExec(t, db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision,
			event_time, created_at, updated_at
		) SELECT gen_random_uuid(), landed.blockchain_id, landed.inclusion_block_id, landed.inclusion_position,
		         landed.inclusion_block_hash, landed.id, 'solana:' || landed.tx_hash || ':lamports', landed.tx_hash,
		         'solana_native_transfer', 'node', 'canonical', 'finalized',
		         (SELECT max(revision) FROM asset_allowlist_revisions WHERE blockchain_id = landed.blockchain_id),
		         now(), now(), now()
		    FROM chain_transactions AS landed WHERE landed.id = ?`, txID)
	testutil.MustExec(t, db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind
		) SELECT gen_random_uuid(), event.blockchain_id, event.id, 'acct:0', 0, native.id, signer.main_address,
		         trim_scale(-?::numeric / power(10::numeric, native.decimals)), (-?::bigint)::text, 'balance_delta'
		    FROM chain_events AS event
		    JOIN chain_assets AS native ON native.blockchain_id = event.blockchain_id AND native.asset_key = 'native'
		    JOIN chain_signer_bindings AS signer ON signer.blockchain_id = event.blockchain_id
		   WHERE event.chain_transaction_id = ? AND event.event_kind = 'solana_native_transfer'`,
		lamports, lamports, txID)
}

// A failed Solana token payout re-included as a success whose address an outsider had funded: it charges the rent
// the re-inclusion paid, and the hold names the rest, as settlement does.
func TestASolanaReinclusionThatPaidPartOfItsRentPostsThePart(t *testing.T) {
	t.Parallel()
	orphan := settleSolanaLane(t, true, false, destinationRentLamports)
	projectCanonicalOrphan(t, orphan.db, orphan.transactionID, "reorg-projector")
	reincludeWithTheOtherOutcome(t, orphan, func(t *testing.T, db *gorm.DB, txID uuid.UUID) {
		testutil.RecordPayoutTransferToAnOpenAccount(t, db, txID)
		recordRentPaid(t, db, txID, destinationRentLamports-890_880)
	})
	if got := flippedPayout(t, orphan.db, orphan.withdrawalID); got != "confirmed/- cases=1/1 frozen=0 confirmed=1 failed=1" {
		t.Fatalf("the re-included payout is %q, want it confirmed", got)
	}
	if got := settledByRole(t, orphan.db, orphan.withdrawalID); got != "network_fee=0.000005 principal=2.5 rent=0.0011484" {
		t.Fatalf("the settlement charges %q, want the rent the re-inclusion paid", got)
	}
	var rent string
	if err := orphan.db.Raw(`
		SELECT status || ':' || COALESCE(release_reason_code, '-') FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND purpose = 'account_rent'`, orphan.withdrawalID).Row().Scan(&rent); err != nil {
		t.Fatal(err)
	}
	if rent != "consumed:rent_partially_charged" {
		t.Fatalf("the rent hold is %s, want consumed naming the part left unspent", rent)
	}
}

// Re-included as a success where the cluster's rent had risen past the hold: it charges what the re-inclusion paid,
// beside the incident naming the overrun, as settlement does.
func TestASolanaReinclusionThatPaidRentPastItsHoldPostsItBesideAnIncident(t *testing.T) {
	t.Parallel()
	orphan := settleSolanaLane(t, true, false, destinationRentLamports)
	metaID := uuid.New()
	testutil.MustExec(t, orphan.db, `INSERT INTO wallet_meta (id, blockchain_id)
		SELECT ?, blockchain_id FROM withdrawals WHERE id = ?`, metaID, orphan.withdrawalID)
	testutil.MustExec(t, orphan.db, `INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at,
		updated_at) VALUES (gen_random_uuid(), ?, ?, 0, 'm/44h/501h/0h', now(), now())`, solanaSourcePubkey, metaID)
	projectCanonicalOrphan(t, orphan.db, orphan.transactionID, "reorg-projector")
	reincludeWithTheOtherOutcome(t, orphan, func(t *testing.T, db *gorm.DB, txID uuid.UUID) {
		testutil.RecordPayoutTransferToAnOpenAccount(t, db, txID)
		recordRentPaid(t, db, txID, destinationRentLamports+1_000)
	})
	if got := settledByRole(t, orphan.db, orphan.withdrawalID); got != "network_fee=0.000005 principal=2.5 rent=0.00204028" {
		t.Fatalf("the settlement charges %q, want the rent the re-inclusion paid", got)
	}
	var incident string
	if err := orphan.db.Raw(`SELECT kind || ':' || trim_scale(amount)::text FROM treasury_incidents
		WHERE chain_transaction_id = ?`, orphan.transactionID).Row().Scan(&incident); err != nil ||
		incident != "rent_hold_overrun:-0.000001" {
		t.Fatalf("incident %q (%v), want the 1,000-lamport overrun named", incident, err)
	}
}
