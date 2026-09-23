package confirmationworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"

	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

func TestAnOutsideCreditToTheTreasuryPostsOnceAndBecomesAvailable(t *testing.T) {
	f := seedTreasuryNetwork(t, tronTreasury)
	credit, _ := f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
		{address: f.network.foreign, amount: "-25"},
		{address: f.network.treasury, amount: "25"},
	}})
	f.completeHistory(t, 1, f.assetID)
	f.drain(t)

	if got, want := f.posted(t, credit), []string{f.network.treasury + " credit 25"}; !slices.Equal(got, want) {
		t.Fatalf("postings = %q, want %q: the sender is not ours", got, want)
	}
	if position, opened := f.gate(t, f.assetID); !opened || position != 10 {
		t.Fatalf("gate = %d/%t, want opened at the credit's block 10", position, opened)
	}
	if incidents := f.incidents(t); len(incidents) != 0 {
		t.Fatalf("incidents = %+v, want none for a credit", incidents)
	}
	f.requireIdle(t)
	if got := f.posted(t, credit); len(got) != 1 {
		t.Fatalf("postings after another pass = %q, want the one credit", got)
	}

	if err := f.reserve(t, "20"); err != nil {
		t.Fatalf("a payout could not reserve against the posted credit: %v", err)
	}
	testutil.RequireRefusal(t, f.reserve(t, "10"), "23514",
		"insufficient confirmed project asset balance for reservation", "reserve beyond the credit")
}

func TestAnOutsideDebitPostsAndRaisesOneIncidentAfterTheGateOpenedAndNoneForTheBacklog(t *testing.T) {
	f := seedTreasuryNetwork(t, tronTreasury)
	f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "100"},
	}})
	backlogDebit, _ := f.record(t, treasuryTransaction{position: 20, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "-30"},
		{address: f.network.foreign, amount: "30"},
		{address: f.network.treasury, amount: "-1.1", fee: true},
	}})
	f.completeHistory(t, 1, f.assetID)
	f.drain(t)

	if got, want := f.posted(t, backlogDebit), []string{
		f.network.treasury + " debit 30", f.network.treasury + " debit 1.1",
	}; !slices.Equal(got, want) {
		t.Fatalf("backlog debit postings = %q, want %q", got, want)
	}
	if incidents := f.incidents(t); len(incidents) != 0 {
		t.Fatalf("incidents after the catch-up = %+v, want none: the backlog is history", incidents)
	}

	// Confirmed by the cursor after the gate opened, as a live outside spend is.
	spend, _ := f.record(t, treasuryTransaction{position: 30, pending: true, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "-10"},
		{address: f.network.foreign, amount: "10"},
		{address: f.network.treasury, amount: "-1.1", fee: true},
	}})
	credit, _ := f.record(t, treasuryTransaction{position: 31, pending: true, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "7"},
	}})
	f.drain(t)

	if got, want := f.posted(t, spend), []string{
		f.network.treasury + " debit 10", f.network.treasury + " debit 1.1",
	}; !slices.Equal(got, want) {
		t.Fatalf("outside spend postings = %q, want %q", got, want)
	}
	if got := f.posted(t, credit); len(got) != 1 {
		t.Fatalf("outside credit postings = %q, want one", got)
	}
	incidents := f.incidents(t)
	if len(incidents) != 1 || incidents[0].TransactionID != spend || incidents[0].Kind != "outside_outflow" ||
		incidents[0].AssetID != f.assetID || incidents[0].WalletID != f.walletID ||
		!incidents[0].Amount.Equal(decimal.RequireFromString("-11.1")) {
		t.Fatalf("incidents = %+v, want one outside_outflow of -11.1 on the spend", incidents)
	}
	if got := f.balance(t, f.assetID); !got.Equal(decimal.RequireFromString("64.8")) {
		t.Fatalf("balance = %s, want 100 - 31.1 - 11.1 + 7", got)
	}
	var events int64
	if err := f.db.Raw(`SELECT count(*) FROM outbox_events WHERE aggregate_id IN (?, ?)`,
		spend.String(), credit.String()).Scan(&events).Error; err != nil {
		t.Fatal(err)
	}
	if events != 0 {
		t.Fatalf("the treasury's own movements emitted %d webhook events, want none", events)
	}

	// A second materialisation of each, as a late event would cause: the spend raises no second
	// incident, and the backlog's debit, at or below the gate's block, raises none at all.
	for _, transaction := range []uuid.UUID{spend, backlogDebit} {
		if err := f.db.Transaction(func(tx *gorm.DB) error {
			return raiseTreasuryIncidents(tx, transaction)
		}); err != nil {
			t.Fatalf("raise again: %v", err)
		}
	}
	if again := f.incidents(t); len(again) != 1 || again[0].TransactionID != spend {
		t.Fatalf("incidents after a second pass = %+v, want still the spend's one", again)
	}
}

// Merchant money is the deposit wallet's alone: the treasury's leg of the same transaction posts to the
// ledger but never reaches the webhook payload or /transactions.
func TestTheMixedTransactionLeavesTheWebhookPayloadAndTransactionAmountsAsBefore(t *testing.T) {
	f := seedTreasuryNetwork(t, tronTreasury)
	mustExec(t, f.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type,
			address, status, next_attempt_at, completed_at, requested_by
		) VALUES (?, ?, ?, 'customer-mixed', 'default', 'default', ?, 'active', NULL, now(), 'treasury-funding-test')`,
		uuid.New(), f.blockchainID, f.oursWalletID, f.network.ours)
	f.completeHistory(t, 1, f.assetID)
	f.drain(t)
	if _, opened := f.gate(t, f.assetID); !opened {
		t.Fatal("the gate did not open over an empty backlog")
	}

	mixed, _ := f.record(t, treasuryTransaction{position: 40, pending: true, effects: []treasuryEffect{
		{address: f.network.foreign, amount: "-2.5"},
		{address: f.network.ours, amount: "0.5", wallet: &f.oursWalletID},
		{address: f.network.treasury, amount: "2"},
	}})
	mustExec(t, f.db, `
		INSERT INTO project_chain_transaction_roles (chain_transaction_id, blockchain_id, role, created_at)
		VALUES (?, ?, 'deposit', now())`, mixed, f.blockchainID)
	f.drain(t)

	if got, want := f.posted(t, mixed), []string{
		f.network.ours + " credit 0.5", f.network.treasury + " credit 2",
	}; !slices.Equal(got, want) {
		t.Fatalf("ledger postings = %q, want %q", got, want)
	}
	// Disjoint from the deposit arm: a row both returned would be a duplicate posting.
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		outside, err := treasuryEffects(tx, mixed)
		if err != nil {
			return err
		}
		if len(outside) != 1 || outside[0].Amount != "2" {
			t.Errorf("the branch returned %+v, want the treasury's 2 alone", outside)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	var payload string
	if err := f.db.Raw(`
		SELECT payload::text FROM outbox_events
		 WHERE aggregate_id = ? AND event_type = 'transaction.confirmed'`, mixed.String()).
		Scan(&payload).Error; err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Amounts []struct {
			ChainAssetID string `json:"chain_asset_id"`
			Amount       string `json:"amount"`
		} `json:"amounts"`
	}
	if err := json.Unmarshal([]byte(payload), &decoded); err != nil {
		t.Fatalf("decode the webhook payload %q: %v", payload, err)
	}
	if len(decoded.Amounts) != 1 || decoded.Amounts[0].ChainAssetID != f.assetID.String() ||
		!decimal.RequireFromString(decoded.Amounts[0].Amount).Equal(decimal.RequireFromString("0.5")) {
		t.Fatalf("webhook amounts = %+v, want the deposit's 0.5 alone", decoded.Amounts)
	}

	store, err := repositories.NewSQLExternalAPIStore(f.db, []uuid.UUID{f.blockchainID}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	record, err := store.GetTransaction(t.Context(), mixed)
	if err != nil {
		t.Fatalf("read /transactions: %v", err)
	}
	if len(record.Amounts) != 1 || record.Amounts[0].ChainAssetID != f.assetID ||
		!decimal.RequireFromString(record.Amounts[0].Amount.String()).Equal(decimal.RequireFromString("0.5")) {
		t.Fatalf("/transactions amounts = %+v, want the deposit's 0.5 alone", record.Amounts)
	}
}

// Our own money between two of our addresses changes nothing but the fee, whether history or live.
func TestMovementsBetweenTheTreasuryAndOurDepositAddressNetToTheFee(t *testing.T) {
	f := seedTreasuryNetwork(t, tronTreasury)
	f.record(t, treasuryTransaction{position: 5, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "50"},
	}})
	topUp := func(position int64, pending bool) uuid.UUID {
		id, _ := f.record(t, treasuryTransaction{position: position, pending: pending, effects: []treasuryEffect{
			{address: f.network.treasury, amount: "-10"},
			{address: f.network.ours, amount: "10"},
			{address: f.network.treasury, amount: "-1.1", fee: true},
		}})
		return id
	}
	backlog := topUp(6, false)
	f.completeHistory(t, 1, f.assetID)
	f.drain(t)
	if got := f.balance(t, f.assetID); !got.Equal(decimal.RequireFromString("48.9")) {
		t.Fatalf("balance after the backlog move = %s, want 50 less the 1.1 fee", got)
	}
	if got := f.posted(t, backlog); len(got) != 3 {
		t.Fatalf("backlog move postings = %q, want both sides and the fee", got)
	}

	live := topUp(7, true)
	f.drain(t)
	if got := f.balance(t, f.assetID); !got.Equal(decimal.RequireFromString("47.8")) {
		t.Fatalf("balance after the live move = %s, want another 1.1 less", got)
	}
	incidents := f.incidents(t)
	// The treasury key signed it outside Fiatless: the older deployment, or someone with the key.
	if len(incidents) != 1 || incidents[0].TransactionID != live ||
		!incidents[0].Amount.Equal(decimal.RequireFromString("-11.1")) {
		t.Fatalf("incidents = %+v, want the live move's -11.1 alone", incidents)
	}
}

func TestAReorgOfAPostedOutsideCreditReversesIt(t *testing.T) {
	f := seedTreasuryNetwork(t, tronTreasury)
	f.completeHistory(t, 1, f.assetID)
	f.drain(t)
	credit, _ := f.record(t, treasuryTransaction{position: 50, pending: true, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "12"},
	}})
	f.drain(t)
	if got := f.balance(t, f.assetID); !got.Equal(decimal.RequireFromString("12")) {
		t.Fatalf("balance after the credit = %s, want 12", got)
	}

	projectCanonicalOrphan(t, f.db, credit, "treasury-reorg-test")

	if got := f.balance(t, f.assetID); !got.IsZero() {
		t.Fatalf("balance after the reorg = %s, want the credit reversed", got)
	}
	var reversals int64
	if err := f.db.Raw(`
		SELECT count(*) FROM project_asset_postings reversal
		  JOIN project_asset_postings original ON original.id = reversal.reverses_posting_id
		  JOIN chain_effects effect ON effect.id = original.chain_effect_id
		  JOIN chain_events event ON event.id = effect.event_id
		 WHERE event.chain_transaction_id = ? AND reversal.source_type = 'reversal'
		   AND reversal.direction = 'debit'`, credit).Scan(&reversals).Error; err != nil {
		t.Fatal(err)
	}
	if reversals != 1 {
		t.Fatalf("reversals of the credit = %d, want 1", reversals)
	}
	f.requireIdle(t)
}

// Imported newest first, as Tronscan pages; posted in one transaction, oldest block first.
func TestTheCatchUpPostsTheWholeBacklogInOneTransactionInChainOrder(t *testing.T) {
	f := seedTreasuryNetwork(t, tronTreasury)
	third, _ := f.record(t, treasuryTransaction{position: 30, history: true, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "-4"},
		{address: f.network.ours, amount: "4"},
	}})
	second, _ := f.record(t, treasuryTransaction{position: 20, history: true, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "-6"},
	}})
	first, _ := f.record(t, treasuryTransaction{position: 10, history: true, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "15"},
	}})
	f.completeHistory(t, 1, f.assetID)

	if err := f.processor.ProcessNext(t.Context(), f.blockchainID, f.stream); err != nil {
		t.Fatalf("the pass that opens the gate: %v", err)
	}
	var order []uuid.UUID
	if err := f.db.Raw(`
		SELECT event.chain_transaction_id
		  FROM project_asset_postings posting
		  JOIN chain_effects effect ON effect.id = posting.chain_effect_id
		  JOIN chain_events event ON event.id = effect.event_id
		 ORDER BY posting.ctid`).Scan(&order).Error; err != nil {
		t.Fatal(err)
	}
	if want := []uuid.UUID{first, second, third, third}; !slices.Equal(order, want) {
		t.Fatalf("posting order = %v, want %v", order, want)
	}
	var writers int64
	if err := f.db.Raw(`SELECT count(DISTINCT xmin::text) FROM project_asset_postings`).
		Scan(&writers).Error; err != nil {
		t.Fatal(err)
	}
	if writers != 1 {
		t.Fatalf("the backlog was written by %d transactions, want one: a reservation between them "+
			"would see a partial ledger", writers)
	}
	if position, opened := f.gate(t, f.assetID); !opened || position != 30 {
		t.Fatalf("gate = %d/%t, want opened at the backlog's top block 30", position, opened)
	}
	if got := f.balance(t, f.assetID); !got.Equal(decimal.RequireFromString("9")) {
		t.Fatalf("balance = %s, want 15 - 6 - 4 + 4", got)
	}
}

func TestTheCatchUpIsBoundedAndABacklogOverTheBoundStaysClosed(t *testing.T) {
	f := seedTreasuryNetwork(t, tronTreasury)
	for position := int64(1); position <= 3; position++ {
		f.record(t, treasuryTransaction{position: position, effects: []treasuryEffect{
			{address: f.network.treasury, amount: "1"},
		}})
	}
	f.completeHistory(t, 1, f.assetID)
	limit := treasuryCatchUpLimit
	t.Cleanup(func() { treasuryCatchUpLimit = limit })

	treasuryCatchUpLimit = 2
	f.requireIdle(t)
	if _, opened := f.gate(t, f.assetID); opened {
		t.Fatal("a backlog of 3 opened a gate bounded at 2")
	}
	if got := f.balance(t, f.assetID); !got.IsZero() {
		t.Fatalf("balance = %s, want nothing posted", got)
	}

	treasuryCatchUpLimit = 3
	f.drain(t)
	if got := f.balance(t, f.assetID); !got.Equal(decimal.RequireFromString("3")) {
		t.Fatalf("balance = %s, want the whole backlog of 3", got)
	}
}

func TestTheGateStaysClosedUntilTheTreasuryHistoryCoversTheAsset(t *testing.T) {
	t.Run("history pending", func(t *testing.T) {
		f := seedTreasuryNetwork(t, tronTreasury)
		credit, _ := f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
			{address: f.network.treasury, amount: "5"},
		}})
		f.requireIdle(t)
		if got := f.posted(t, credit); len(got) != 0 {
			t.Fatalf("postings with the treasury's history pending = %q, want none", got)
		}
		f.completeHistory(t, 1, f.assetID)
		f.drain(t)
		if got := f.posted(t, credit); len(got) != 1 {
			t.Fatalf("postings after the walk completed = %q, want the credit", got)
		}
	})

	t.Run("re-walk pauses posting and catches up afterwards", func(t *testing.T) {
		f := seedTreasuryNetwork(t, tronTreasury)
		f.completeHistory(t, 1, f.assetID)
		f.drain(t)
		f.rewalk(t)
		credit, _ := f.record(t, treasuryTransaction{position: 60, pending: true, effects: []treasuryEffect{
			{address: f.network.treasury, amount: "8"},
		}})
		f.drain(t)
		if got := f.posted(t, credit); len(got) != 0 {
			t.Fatalf("postings during the re-walk = %q, want none", got)
		}
		f.completeHistory(t, 1, f.assetID)
		f.drain(t)
		if got := f.posted(t, credit); len(got) != 1 {
			t.Fatalf("postings after the re-walk = %q, want the paused credit", got)
		}
	})

	t.Run("an asset admitted after the walk waits for a walk that covers it", func(t *testing.T) {
		f := seedTreasuryNetwork(t, tronTreasury)
		token := f.token(t, "tron:trc20:TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t", 2)
		native, _ := f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
			{address: f.network.treasury, amount: "3"},
		}})
		tokens, _ := f.record(t, treasuryTransaction{position: 11, effects: []treasuryEffect{
			{address: f.network.treasury, amount: "40", asset: token},
			{address: f.network.treasury, amount: "-0.5", fee: true},
		}})
		f.completeHistory(t, 1, f.assetID)
		f.drain(t)
		if got, want := f.posted(t, tokens), []string{f.network.treasury + " debit 0.5"}; !slices.Equal(got, want) {
			t.Fatalf("postings with the token unwalked = %q, want only the native fee %q", got, want)
		}
		if got := f.posted(t, native); len(got) != 1 {
			t.Fatalf("native postings = %q, want the credit", got)
		}
		if _, opened := f.gate(t, token); opened {
			t.Fatal("the token's gate opened on a walk that did not cover it")
		}
		f.completeHistory(t, 2, f.assetID, token)
		f.drain(t)
		if got := f.posted(t, tokens); len(got) != 2 {
			t.Fatalf("postings after the covering walk = %q, want the token credit too", got)
		}
	})

	t.Run("a covered asset waits for its own catch-up", func(t *testing.T) {
		f := seedTreasuryNetwork(t, tronTreasury)
		token := f.token(t, "tron:trc20:TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t", 1)
		f.completeHistory(t, 1, f.assetID)
		f.drain(t)
		// Walked now, but a token history transaction below the top still holds the token's gate.
		f.completeHistory(t, 1, f.assetID, token)
		held, _ := f.record(t, treasuryTransaction{position: 20, stalled: true, history: true, effects: []treasuryEffect{
			{address: f.network.treasury, amount: "5", asset: token},
		}})
		credit, _ := f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
			{address: f.network.treasury, amount: "7", asset: token},
			{address: f.network.treasury, amount: "-0.1", fee: true},
		}})
		f.drain(t)
		if got, want := f.posted(t, credit), []string{f.network.treasury + " debit 0.1"}; !slices.Equal(got, want) {
			t.Fatalf("postings with the token's gate held = %q, want the native fee alone %q", got, want)
		}
		confirmStalled(t, f, held)
		f.drain(t)
		if got := f.balance(t, token); !got.Equal(decimal.RequireFromString("12")) {
			t.Fatalf("token balance = %s, want its whole backlog 7 + 5", got)
		}
	})

	t.Run("an unconfirmed history transaction holds the gate", func(t *testing.T) {
		f := seedTreasuryNetwork(t, tronTreasury)
		f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
			{address: f.network.treasury, amount: "9"},
		}})
		// Above the backlog's top, so only its being history holds the gate.
		pending, _ := f.record(t, treasuryTransaction{position: 15, stalled: true, history: true, effects: []treasuryEffect{
			{address: f.network.treasury, amount: "-2"},
		}})
		f.completeHistory(t, 1, f.assetID)
		f.requireIdle(t)
		if _, opened := f.gate(t, f.assetID); opened {
			t.Fatal("the gate opened while a history transaction was unconfirmed")
		}
		confirmStalled(t, f, pending)
		f.drain(t)
		if got := f.balance(t, f.assetID); !got.Equal(decimal.RequireFromString("7")) {
			t.Fatalf("balance = %s, want the whole history of 9 - 2", got)
		}
		if incidents := f.incidents(t); len(incidents) != 0 {
			t.Fatalf("incidents = %+v, want none: the debit was history", incidents)
		}
	})

	t.Run("an unconfirmed live transaction below the backlog's top holds the gate", func(t *testing.T) {
		f := seedTreasuryNetwork(t, tronTreasury)
		f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
			{address: f.network.treasury, amount: "9"},
		}})
		pending, _ := f.record(t, treasuryTransaction{position: 8, stalled: true, effects: []treasuryEffect{
			{address: f.network.treasury, amount: "-2"},
		}})
		f.completeHistory(t, 1, f.assetID)
		f.requireIdle(t)
		if _, opened := f.gate(t, f.assetID); opened {
			t.Fatal("the gate opened while a transaction below its block was unconfirmed")
		}
		confirmStalled(t, f, pending)
		f.drain(t)
		if incidents := f.incidents(t); len(incidents) != 0 {
			t.Fatalf("incidents = %+v, want none: the debit was below the gate's block", incidents)
		}
	})
}

// What the cursor would do once the stalled transaction is deep enough.
func confirmStalled(t *testing.T, f *treasuryFixture, transactionID uuid.UUID) {
	t.Helper()
	mustExec(t, f.db, `
		UPDATE chain_transactions
		   SET state = 'confirmed', confirmed_at = clock_timestamp(),
		       current_confirmation_count = required_confirmation_count,
		       remaining_confirmation_count = 0, progress_percent = 100, updated_at = clock_timestamp()
		 WHERE id = ?`, transactionID)
	mustExec(t, f.db, `
		UPDATE chain_events SET status = 'canonical', finality = 'confirmed', updated_at = now()
		 WHERE chain_transaction_id = ?`, transactionID)
}

func TestOnlyFamiliesWhoseTreasuryHistoryCertifiesPost(t *testing.T) {
	for _, test := range []struct {
		name    string
		network treasuryNetwork
		binding string
		posts   bool
	}{
		{"tron", tronTreasury, "", true},
		{"xrpl", xrplTreasury, "", true},
		{"solana", solanaTreasury, "", true},
		{"bitcoin segwit", segwitTreasury, "", true},
		{"bitcoin taproot", taprootTreasury, "", true},
		{"bitcoin legacy", legacyTreasury, "", false},
		{"bitcoin nested segwit", nestedSegwitTreasury, "", false},
		{"eip155", evmTreasury, "", false},
		{"a signer bound elsewhere", tronTreasury, "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t", false},
		{"the signer bound here", tronTreasury, tronTreasury.treasury, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := seedTreasuryNetwork(t, test.network)
			if test.binding != "" {
				mustExec(t, f.db, `
					INSERT INTO chain_signer_bindings (
						blockchain_id, signer_profile, derivation_scheme, coin_type, main_address,
						main_derivation_path, activated_at, created_by, change_reason
					) VALUES (?, 'local', 'bip44', 195, ?, 'm/44h/195h/0h/0/0', now(), 'test', 'fixture')`,
					f.blockchainID, test.binding)
			}
			credit, _ := f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
				{address: f.network.treasury, amount: "1"},
			}})
			f.completeHistory(t, 1, f.assetID)
			f.drain(t)
			f.record(t, treasuryTransaction{position: 20, pending: true, effects: []treasuryEffect{
				{address: f.network.treasury, amount: "-0.5"},
			}})
			f.drain(t)

			_, opened := f.gate(t, f.assetID)
			posted := len(f.posted(t, credit)) == 1
			incidents := len(f.incidents(t))
			if test.posts && (!opened || !posted || incidents != 1) {
				t.Fatalf("gate %t, credit posted %t, %d incidents; want the branch on", opened, posted, incidents)
			}
			if !test.posts && (opened || posted || incidents != 0 || !f.balance(t, f.assetID).IsZero()) {
				t.Fatalf("gate %t, credit posted %t, %d incidents; want the branch off", opened, posted, incidents)
			}
		})
	}
}

// Exact, not timed: an early branch let an idle claim go quadratic, a nested loop over every posting (12.5M rows
// discarded at 5,000 effects, 0.5 s per idle pass). Each idle claim must discard at most a few rows per effect.
func TestAnIdleClaimOverAPostedTreasuryHistoryStaysLinear(t *testing.T) {
	const rows = 1500
	f := seedTreasuryNetwork(t, tronTreasury)
	blockID := f.block(t, 100)
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash,
			state, succeeded, effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count, remaining_confirmation_count,
			progress_percent, confirmed_at, confirmation_calculated_at, scanner_stale, processed_position,
			scanner_lag, created_at, updated_at
		) SELECT gen_random_uuid(), ?, 'bulk' || n, ?, 100, ?, 'confirmed', true, ?, ?, 'count', ?, ?, 0, 100,
		         now(), now(), false, 999, 0, now(), now()
		    FROM generate_series(1, ?) n`,
		f.blockchainID, blockID, f.blockHash(100), f.policyID, f.policyVersion, f.required, f.required, rows)
	mustExec(t, f.db, `
		INSERT INTO chain_events (id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision, event_time)
		SELECT gen_random_uuid(), ?, ?, 100, ?, tx.id, 'bulk:' || tx.tx_hash, tx.tx_hash, 'k', 'node', 'canonical',
		       'confirmed', 1, now()
		  FROM chain_transactions tx WHERE tx.blockchain_id = ?`, f.blockchainID, blockID, f.blockHash(100),
		f.blockchainID)
	for index, address := range []string{f.network.treasury, f.network.foreign} {
		mustExec(t, f.db, `
			INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
				wallet_id, address, amount, raw_amount, kind)
			SELECT gen_random_uuid(), ?, event.id, ?, ?, ?, NULL, ?, ?::numeric, ?, 'balance_delta'
			  FROM chain_events event WHERE event.blockchain_id = ?`,
			f.blockchainID, address, index, f.assetID, address, 1-2*index, fmt.Sprint(1-2*index), f.blockchainID)
	}
	f.completeHistory(t, 1, f.assetID)
	mustExec(t, f.db, `ANALYZE`)
	f.drain(t)
	if got := f.balance(t, f.assetID); !got.Equal(decimal.NewFromInt(rows)) {
		t.Fatalf("balance = %s, want the %d credits the catch-up posted", got, rows)
	}
	mustExec(t, f.db, `ANALYZE`)
	f.requireIdle(t)

	for name, claimed := range map[string]claim{
		"late link": lateLinkClaim(f.blockchainID), "late treasury": lateTreasuryClaim(f.blockchainID),
	} {
		var plan string
		if err := f.db.Transaction(func(tx *gorm.DB) error {
			return tx.Raw("EXPLAIN (ANALYZE, FORMAT JSON) "+claimed.sql, append(claimed.args, skipArray(nil))...).
				Scan(&plan).Error
		}); err != nil {
			t.Fatal(err)
		}
		var explained []struct {
			Plan map[string]any `json:"Plan"`
		}
		if err := json.Unmarshal([]byte(plan), &explained); err != nil || len(explained) != 1 {
			t.Fatalf("decode EXPLAIN output: %v\n%s", err, plan)
		}
		worst := 0.0
		var walk func(node map[string]any)
		walk = func(node map[string]any) {
			removed, _ := node["Rows Removed by Join Filter"].(float64)
			loops, _ := node["Actual Loops"].(float64)
			worst = max(worst, removed*max(loops, 1))
			children, _ := node["Plans"].([]any)
			for _, child := range children {
				if childNode, ok := child.(map[string]any); ok {
					walk(childNode)
				}
			}
		}
		walk(explained[0].Plan)
		if worst > 4*rows {
			t.Fatalf("the %s claim's join discarded %.0f rows over %d posted effects, want at most %d: "+
				"it went quadratic\n%s", name, worst, rows, 4*rows, plan)
		}
	}
}

// Every EVM network, and every other one before its catch-up, runs the claim each idle cycle: it must not
// read the treasury's history there at all, whichever plan the statistics of the day produce.
func TestTheTreasuryClaimReadsNothingOnANetworkWithNoOpenGate(t *testing.T) {
	f := seedTreasuryNetwork(t, tronTreasury)
	for position := int64(1); position <= 3; position++ {
		f.record(t, treasuryTransaction{position: position, effects: []treasuryEffect{
			{address: f.network.treasury, amount: "1"},
		}})
	}
	f.completeHistory(t, 1, f.assetID)
	claimed := lateTreasuryClaim(f.blockchainID)
	// Hash joins build the treasury's side before asking about gates; the planner's default here does not.
	for _, planner := range []string{"SET LOCAL enable_nestloop = on", "SET LOCAL enable_nestloop = off"} {
		var plan string
		if err := f.db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec(planner).Error; err != nil {
				return err
			}
			return tx.Raw("EXPLAIN (ANALYZE, FORMAT JSON) "+claimed.sql, append(claimed.args, skipArray(nil))...).
				Scan(&plan).Error
		}); err != nil {
			t.Fatal(err)
		}
		var explained []struct {
			Plan map[string]any `json:"Plan"`
		}
		if err := json.Unmarshal([]byte(plan), &explained); err != nil || len(explained) != 1 {
			t.Fatalf("decode EXPLAIN output: %v\n%s", err, plan)
		}
		read := 0.0
		var walk func(node map[string]any)
		walk = func(node map[string]any) {
			if node["Relation Name"] == "chain_effects" {
				read += node["Actual Loops"].(float64)
			}
			children, _ := node["Plans"].([]any)
			for _, child := range children {
				if childNode, ok := child.(map[string]any); ok {
					walk(childNode)
				}
			}
		}
		walk(explained[0].Plan)
		if read != 0 {
			t.Fatalf("%s: the claim scanned chain_effects %.0f times with no gate open, want never\n%s",
				planner, read, plan)
		}
	}
}

// Tests run as the schema owner; the worker runs as fiatless_runtime, so prove its grants.
func TestTheTreasuryBranchRunsAsTheRuntimeRole(t *testing.T) {
	f := seedTreasuryNetwork(t, tronTreasury)
	f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "20"},
	}})
	f.completeHistory(t, 1, f.assetID)
	spend, _ := f.record(t, treasuryTransaction{position: 30, pending: true, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "-5"},
	}})
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		processor, err := NewProcessor(runtime, "treasury-runtime-test")
		if err != nil {
			t.Fatal(err)
		}
		// The first pass confirms the spend before the gate exists; the catch-up takes it as backlog.
		for pass := 0; pass < 10; pass++ {
			err := processor.ProcessNext(context.Background(), f.blockchainID, f.stream)
			if errors.Is(err, ErrNoTransaction) {
				break
			}
			if err != nil {
				t.Fatalf("pass %d as the runtime role: %v", pass, err)
			}
		}
	})
	if position, opened := f.gate(t, f.assetID); !opened || position != 30 {
		t.Fatalf("gate = %d/%t, want opened by the runtime role at block 30", position, opened)
	}
	if got := f.balance(t, f.assetID); !got.Equal(decimal.RequireFromString("15")) {
		t.Fatalf("balance = %s, want 20 - 5", got)
	}
	later, _ := f.record(t, treasuryTransaction{position: 40, pending: true, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "-2"},
	}})
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		processor, err := NewProcessor(runtime, "treasury-runtime-test")
		if err != nil {
			t.Fatal(err)
		}
		if err := processor.ProcessNext(context.Background(), f.blockchainID, f.stream); err != nil {
			t.Fatalf("confirm the later spend as the runtime role: %v", err)
		}
	})
	incidents := f.incidents(t)
	if len(incidents) != 1 || incidents[0].TransactionID != later || incidents[0].TransactionID == spend {
		t.Fatalf("incidents = %+v, want the later spend's alone", incidents)
	}
}
