package confirmationworker

import (
	"encoding/json"
	"testing"
	"time"

	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// A move from a customer address to the treasury that no lane of ours made (a reused seed's earlier sweep) posts both
// legs. Before, the webhook and /transactions read the customer's whole outflow; now, as for a sweep, the fee alone.
// Money from outside to the treasury stays out of a merchant's amounts.
func TestAnOutsideMoveFromACustomerToTheTreasuryReadsItsFeeAsASweepDoes(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		effects func(f *treasuryFixture) []treasuryEffect
		want    string
	}{
		{name: "customer to treasury", want: "-0.00000226", effects: func(f *treasuryFixture) []treasuryEffect {
			return []treasuryEffect{
				{address: f.network.ours, amount: "-0.01388798", wallet: &f.oursWalletID},
				{address: f.network.treasury, amount: "0.01388572"},
			}
		}},
		{name: "customer to treasury and an outsider", want: "-0.00500226", effects: func(f *treasuryFixture) []treasuryEffect {
			return []treasuryEffect{
				{address: f.network.ours, amount: "-0.01388798", wallet: &f.oursWalletID},
				{address: f.network.foreign, amount: "0.005"},
				{address: f.network.treasury, amount: "0.00888572"},
			}
		}},
		{name: "an outsider to a customer and the treasury", want: "0.5", effects: func(f *treasuryFixture) []treasuryEffect {
			return []treasuryEffect{
				{address: f.network.foreign, amount: "-2.5"},
				{address: f.network.ours, amount: "0.5", wallet: &f.oursWalletID},
				{address: f.network.treasury, amount: "2"},
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := seedTreasuryNetwork(t, segwitTreasury)
			mustExec(t, f.db, `
				INSERT INTO deposit_wallets (
					id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type,
					address, status, next_attempt_at, completed_at, requested_by
				) VALUES (?, ?, ?, 'customer-moved', 'bech32', 'bech32', ?, 'active', NULL, now(), 'outside-move-test')`,
				uuid.New(), f.blockchainID, f.oursWalletID, f.network.ours)
			f.record(t, treasuryTransaction{position: 30, effects: []treasuryEffect{
				{address: f.network.foreign, amount: "-0.02"},
				{address: f.network.ours, amount: "0.02", wallet: &f.oursWalletID},
			}})
			f.completeHistory(t, 1, f.assetID)
			f.drain(t)

			moved, _ := f.record(t, treasuryTransaction{position: 40, pending: true, effects: test.effects(f)})
			mustExec(t, f.db, `
				INSERT INTO project_chain_transaction_roles (chain_transaction_id, blockchain_id, role, created_at)
				VALUES (?, ?, 'deposit', now())`, moved, f.blockchainID)
			f.drain(t)

			var payload string
			if err := f.db.Raw(`SELECT payload::text FROM outbox_events
				 WHERE aggregate_id = ? AND event_type = 'transaction.confirmed'`, moved.String()).
				Scan(&payload).Error; err != nil {
				t.Fatal(err)
			}
			var confirmed struct {
				Amounts []struct {
					Amount string `json:"amount"`
				} `json:"amounts"`
			}
			if err := json.Unmarshal([]byte(payload), &confirmed); err != nil {
				t.Fatalf("decode the webhook payload %q: %v", payload, err)
			}
			if len(confirmed.Amounts) != 1 ||
				!decimal.RequireFromString(confirmed.Amounts[0].Amount).Equal(decimal.RequireFromString(test.want)) {
				t.Fatalf("transaction.confirmed amounts = %+v, want %s", confirmed.Amounts, test.want)
			}

			store, err := repositories.NewSQLExternalAPIStore(f.db, []uuid.UUID{f.blockchainID}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			record, err := store.GetTransaction(t.Context(), moved)
			if err != nil {
				t.Fatalf("read /transactions: %v", err)
			}
			if len(record.Amounts) != 1 || !decimal.RequireFromString(record.Amounts[0].Amount.String()).
				Equal(decimal.RequireFromString(test.want)) {
				t.Fatalf("/transactions amounts = %+v, want %s", record.Amounts, test.want)
			}
		})
	}
}

// Attacker-chosen: one transaction paying a customer and 20,000 treasury outputs. Whether it moved money out of a
// customer is asked once for the transaction, not once per treasury output, so the webhook and /transactions read it
// inside a second each; the outputs are money from outside and stay out.
func TestAnOutsideMoveIsAskedOncePerTransactionWhateverItsTreasuryOutputs(t *testing.T) {
	testutil.Budget(t)
	if testing.Short() {
		t.Skip("seeds 20,000 effects")
	}
	const outputs = 20_000
	f := seedTreasuryNetwork(t, segwitTreasury)
	mustExec(t, f.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type,
			address, status, next_attempt_at, completed_at, requested_by
		) VALUES (?, ?, ?, 'customer-paid', 'bech32', 'bech32', ?, 'active', NULL, now(), 'outside-move-test')`,
		uuid.New(), f.blockchainID, f.oursWalletID, f.network.ours)
	moved, _ := f.record(t, treasuryTransaction{position: 40, pending: true, effects: []treasuryEffect{
		{address: f.network.foreign, amount: "-2.5"},
		{address: f.network.ours, amount: "0.5", wallet: &f.oursWalletID},
		{address: f.network.treasury, amount: "0.00001"},
	}})
	mustExec(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind)
		SELECT gen_random_uuid(), effect.blockchain_id, effect.event_id, 'storm:' || i, 2 + i, effect.chain_asset_id,
		       effect.address, effect.amount, effect.raw_amount, effect.kind
		  FROM chain_effects AS effect
		  JOIN chain_events AS event ON event.id = effect.event_id AND event.chain_transaction_id = ?,
		       generate_series(1, ?) AS i
		 WHERE effect.address = ?`, moved, outputs-1, f.network.treasury)
	mustExec(t, f.db, `
		INSERT INTO project_chain_transaction_roles (chain_transaction_id, blockchain_id, role, created_at)
		VALUES (?, ?, 'deposit', now())`, moved, f.blockchainID)
	mustExec(t, f.db, `ANALYZE chain_effects, chain_events`)

	started := time.Now()
	f.drain(t)
	drained := time.Since(started)
	var amount string
	if err := f.db.Raw(`SELECT payload->'amounts'->0->>'amount' FROM outbox_events
		 WHERE aggregate_id = ? AND event_type = 'transaction.confirmed'`, moved.String()).Row().Scan(&amount); err != nil {
		t.Fatal(err)
	}
	store, err := repositories.NewSQLExternalAPIStore(f.db, []uuid.UUID{f.blockchainID}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	started = time.Now()
	record, err := store.GetTransaction(t.Context(), moved)
	read := time.Since(started)
	t.Logf("%d treasury outputs: the confirmation drained in %s, /transactions read in %s", outputs, drained, read)
	if err != nil || len(record.Amounts) != 1 ||
		!decimal.RequireFromString(record.Amounts[0].Amount.String()).Equal(decimal.RequireFromString("0.5")) ||
		!decimal.RequireFromString(amount).Equal(decimal.RequireFromString("0.5")) {
		t.Fatalf("amounts = %v (%v) and %s, want the customer's 0.5 alone", record, err, amount)
	}
	if drained > time.Second || read > time.Second {
		t.Fatalf("the confirmation took %s and /transactions %s, want a second each", drained, read)
	}
}
