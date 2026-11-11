package solanaoutbound

import (
	"context"
	"strconv"
	"testing"

	"github.com/shopspring/decimal"
)

// Round 22b: lamports anyone sends to a token account's address before it is opened. 890,880 is the least a
// System transfer may leave in a new account.
const prefundedLamports = int64(890_880)

// The landing as the decoder reads it when CreateIdempotent found rentPaid lamports short at the address.
func (f *fixture) landWithRentPaid(t *testing.T, txHash string, position int64, rentPaid int64) {
	t.Helper()
	f.landAt(t, txHash, position, false)
	txID := f.scalar(t, `SELECT id::text FROM chain_transactions WHERE tx_hash = ?`, txHash)
	rentKey := "solana:" + txHash + ":lamports"
	mustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision,
			event_time, created_at, updated_at
		) SELECT gen_random_uuid(), landed.blockchain_id, landed.inclusion_block_id, landed.inclusion_position,
		         landed.inclusion_block_hash, landed.id, ?, landed.tx_hash, 'solana_native_transfer', 'node',
		         'canonical', 'finalized',
		         (SELECT max(revision) FROM asset_allowlist_revisions WHERE blockchain_id = landed.blockchain_id),
		         now(), now(), now()
		    FROM chain_transactions AS landed WHERE landed.id = ?::uuid`, rentKey, txID)
	mustExec(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			address, amount, raw_amount, kind
		) SELECT gen_random_uuid(), event.blockchain_id, event.id, 'acct:0', 0, ?, ?,
		         ?::numeric, ?, 'balance_delta'
		    FROM chain_events AS event WHERE event.blockchain_id = ? AND event.event_key = ?`,
		f.nativeAssetID, sourcePubkey, decimal.NewFromInt(-rentPaid).Shift(-lamportDecimals).String(),
		strconv.FormatInt(-rentPaid, 10), f.blockchainID, rentKey)
}

// A payout signed from a finalized read of a missing account; returns its hash.
func (f *fixture) signToAMissingAccount(t *testing.T) string {
	t.Helper()
	node := &treasuryNode{treasury: fundedTreasury, rent: destinationRentLamports, tokens: 1_000_000_000}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("payout cycle: %v", err)
		}
	})
	return f.scalar(t, `SELECT tx_hash FROM signed_transaction_intents WHERE withdrawal_id = ?`, f.withdrawalID)
}

// The recipient funded its account's address after the lane read it missing: the transaction paid only the rest.
func TestARecipientPrefundingItsTokenAccountPostsTheRentThePayoutPaid(t *testing.T) {
	f := newSPLFixture(t)
	f.landWithRentPaid(t, f.signToAMissingAccount(t), 700_001, destinationRentLamports-prefundedLamports)
	if err := f.settleAsRuntime(t); err != nil {
		t.Fatalf("settle a payout that paid part of its rent: %v", err)
	}
	want := "confirmed/-: - holds=account_rent:consumed:rent_partially_charged,network_fee:consumed," +
		"principal:consumed postings=network_fee:0.000005,principal:2.5,rent:0.0011484 events=withdrawal.confirmed"
	if got := f.scalar(t, settledPayout, f.withdrawalID); got != want {
		t.Fatalf("payout settled\n%s\nwant\n%s", got, want)
	}
}

// The schema's half: a hold consumed below its amount must name it, and only an account_rent hold so consumed may.
func TestARentHoldConsumedBelowItsAmountMustSayWhy(t *testing.T) {
	for _, test := range []struct {
		name, rewrite, sqlstate, refusal string
		paid                             int64
	}{
		{"part of the rent, unnamed", `NEW.purpose = 'account_rent' THEN NEW.release_reason_code := NULL`,
			"23514", "withdrawal settlement posting requires one matching consumed reservation",
			destinationRentLamports - prefundedLamports},
		{"all of the rent, named partial", `NEW.purpose = 'account_rent' THEN
			NEW.release_reason_code := 'rent_partially_charged'`,
			"23514", "withdrawal settlement posting requires one matching consumed reservation",
			destinationRentLamports},
		{"part of the rent, under another name", `NEW.purpose = 'account_rent' THEN
			NEW.release_reason_code := 'rent_not_charged'`,
			"23514", "ck_withdrawal_reservations_result", destinationRentLamports - prefundedLamports},
		{"the principal, named partial", `NEW.purpose = 'principal' THEN
			NEW.release_reason_code := 'rent_partially_charged'`,
			"23514", "ck_withdrawal_reservations_result", destinationRentLamports - prefundedLamports},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newSPLFixture(t)
			f.landWithRentPaid(t, f.signToAMissingAccount(t), 700_001, test.paid)
			// Sorts before the reservation guards: rewrites what settlement writes, as a broken settlement would.
			mustExec(t, f.db, `
				CREATE FUNCTION public.zz_rewrite_consumption() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
					IF NEW.status = 'consumed' AND `+test.rewrite+`;
					END IF;
					RETURN NEW;
				END $$`)
			mustExec(t, f.db, `CREATE TRIGGER a_rewrite_consumption BEFORE UPDATE ON withdrawal_reservations
				FOR EACH ROW EXECUTE FUNCTION public.zz_rewrite_consumption()`)
			assertPostgresRefusal(t, f.settleAsRuntime(t), test.sqlstate, test.refusal)
			if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`, f.withdrawalID); got != "broadcast" {
				t.Fatalf("payout is %s after a refused settlement, want broadcast", got)
			}
		})
	}
}

// The lane read the address funded by an outsider: it opens the account and holds the whole minimum all the same.
func TestAPayoutToAnAddressAnOutsiderFundedOpensItAndHoldsTheWholeRent(t *testing.T) {
	for _, test := range []struct {
		name string
		node treasuryNode
	}{
		{"below the minimum", treasuryNode{rent: destinationRentLamports - prefundedLamports}},
		{"at the minimum", treasuryNode{missing: true}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newSPLFixture(t)
			f.signToAFundedAddress(t, test.node)
			if got := f.scalar(t, `SELECT COALESCE((SELECT amount::text FROM withdrawal_reservations
				WHERE withdrawal_id = ? AND purpose = 'account_rent'), '<none>')`, f.withdrawalID); got != "0.00203928" {
				t.Fatalf("rent hold = %s, want the whole minimum 0.00203928", got)
			}
			if got := f.intentScalar(t, "rent_lamports"); got != "2039280" {
				t.Fatalf("intent rent = %s, want 2039280", got)
			}
		})
	}
}

// Signs one payout from a read of the destination's address; returns its hash.
func (f *fixture) signToAFundedAddress(t *testing.T, read treasuryNode) string {
	t.Helper()
	node := read
	node.treasury, node.tokens = fundedTreasury, 1_000_000_000
	f.asRuntime(t, &node, func(_ *Store, worker *Worker) {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("payout cycle: %v", err)
		}
	})
	if node.sent != 1 || !f.signer.seen.CreateDestinationAccount {
		t.Fatalf("%d sends, CreateIdempotent %t: want one send that opens the account",
			node.sent, f.signer.seen.CreateDestinationAccount)
	}
	return f.scalar(t, `SELECT tx_hash FROM signed_transaction_intents WHERE withdrawal_id = ?`, f.withdrawalID)
}

// Round 24 (R24-SOL-RENT-EMPTIED): after the read, the recipient opens and closes its own account in one transaction,
// emptying the address, so CreateIdempotent charges the whole minimum; a prefund left alone charges the rest or none.
func TestAPayoutToAPrefundedAddressPostsWhateverItsTransactionCharged(t *testing.T) {
	charged := "confirmed/-: - holds=account_rent:consumed,network_fee:consumed,principal:consumed " +
		"postings=network_fee:0.000005,principal:2.5,rent:0.00203928 events=withdrawal.confirmed"
	for _, test := range []struct {
		name string
		read treasuryNode
		paid int64
		want string
	}{
		{"funded to the minimum, emptied by its owner", treasuryNode{missing: true}, destinationRentLamports, charged},
		{"funded below the minimum, emptied by its owner",
			treasuryNode{rent: destinationRentLamports - prefundedLamports}, destinationRentLamports, charged},
		{"funded to the minimum and left so", treasuryNode{missing: true}, 0,
			"confirmed/-: - holds=account_rent:released:rent_not_charged,network_fee:consumed,principal:consumed " +
				"postings=network_fee:0.000005,principal:2.5 events=withdrawal.confirmed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newSPLFixture(t)
			hash := f.signToAFundedAddress(t, test.read)
			if test.paid == 0 {
				f.landAt(t, hash, 700_001, false)
			} else {
				f.landWithRentPaid(t, hash, 700_001, test.paid)
			}
			if err := f.settleAsRuntime(t); err != nil {
				t.Fatalf("settle the payout: %v", err)
			}
			if got := f.scalar(t, settledPayout, f.withdrawalID); got != test.want {
				t.Fatalf("payout settled\n%s\nwant\n%s", got, test.want)
			}
		})
	}
}
