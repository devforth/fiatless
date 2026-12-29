package confirmationworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

func TestAnOutsideCreditToTheTreasuryPostsOnceAndBecomesAvailable(t *testing.T) {
	t.Parallel()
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
		"insufficient confirmed ledger balance for reservation", "reserve beyond the credit")
}

func TestAnOutsideDebitPostsAndRaisesOneIncidentAfterTheGateOpenedAndNoneForTheBacklog(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
	f := seedTreasuryNetwork(t, tronTreasury)
	mustExec(t, f.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, actual_address_type,
			address, status, requested_by
		) VALUES (?, ?, ?, 'customer-mixed', 'default', ?, 'active', 'treasury-funding-test')`,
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
		INSERT INTO ledger_chain_transaction_roles (chain_transaction_id, blockchain_id, role, created_at)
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
		Credits []namedCredit `json:"credits"`
	}
	if err := json.Unmarshal([]byte(payload), &decoded); err != nil {
		t.Fatalf("decode the webhook payload %q: %v", payload, err)
	}
	if len(decoded.Credits) != 1 || decoded.Credits[0].AssetID != f.assetID.String() ||
		!decimal.RequireFromString(decoded.Credits[0].Amount).Equal(decimal.RequireFromString("0.5")) {
		t.Fatalf("webhook credits = %+v, want the deposit's 0.5 alone", decoded.Credits)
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

// A move between the treasury and another address of ours posts that address's debits too when the ledger already
// tracks the address in that asset, so a recovery into the treasury moves the ledger by the fee as custody does. A
// credit there never posts: it can leave in a transaction that does not touch the treasury, which the branch never
// reads. An untracked address's balance was never the ledger's (a third party's payment to it never posted), so its
// side stays out. Either way the move leaves the ledger at or below the chain.
func TestAMoveWithOurOtherAddressPostsItsSideOnlyWhereTheLedgerTracksIt(t *testing.T) {
	t.Parallel()
	t.Run("treasury to an untracked address stays conservative", func(t *testing.T) {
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
		if got, want := f.posted(t, backlog), []string{
			f.network.treasury + " debit 10", f.network.treasury + " debit 1.1",
		}; !slices.Equal(got, want) {
			t.Fatalf("backlog move postings = %q, want the treasury's side alone %q", got, want)
		}
		if got := f.balance(t, f.assetID); !got.Equal(decimal.RequireFromString("38.9")) {
			t.Fatalf("balance after the backlog move = %s, want 50 - 10 - 1.1", got)
		}

		live := topUp(7, true)
		f.drain(t)
		if got := f.balance(t, f.assetID); !got.Equal(decimal.RequireFromString("27.8")) {
			t.Fatalf("balance after the live move = %s, want another 11.1 less", got)
		}
		incidents := f.incidents(t)
		// The treasury key signed it outside Fiatless: the older deployment, or someone with the key.
		if len(incidents) != 1 || incidents[0].TransactionID != live ||
			!incidents[0].Amount.Equal(decimal.RequireFromString("-11.1")) {
			t.Fatalf("incidents = %+v, want the live move's -11.1 alone", incidents)
		}
		f.requireIncidentsMatchPostings(t)
	})

	// The money checker's probe: had our address's +10 posted, its exit to a foreign address would have left the
	// ledger 12 above the chain.
	t.Run("treasury to a tracked address stays conservative", func(t *testing.T) {
		f := seedTreasuryNetwork(t, tronTreasury)
		f.record(t, treasuryTransaction{position: 5, effects: []treasuryEffect{
			{address: f.network.treasury, amount: "50"},
		}})
		f.completeHistory(t, 1, f.assetID)
		f.drain(t)
		f.track(t, 6, "2")
		move, _ := f.record(t, treasuryTransaction{position: 7, pending: true, effects: []treasuryEffect{
			{address: f.network.treasury, amount: "-10"},
			{address: f.network.ours, amount: "10"},
			{address: f.network.treasury, amount: "-1.1", fee: true},
		}})
		f.drain(t)
		if got, want := f.posted(t, move), []string{
			f.network.treasury + " debit 10", f.network.treasury + " debit 1.1",
		}; !slices.Equal(got, want) {
			t.Errorf("move postings = %q, want the treasury's side alone %q", got, want)
		}
		if got, held := f.balance(t, f.assetID), f.custody(t, f.assetID); !got.Equal(decimal.RequireFromString("40.9")) ||
			!held.Equal(decimal.RequireFromString("50.9")) {
			t.Errorf("balance = %s against %s held, want 52 - 11.1 against 50.9", got, held)
		}
		// The incident states the treasury's own movement.
		incidents := f.incidents(t)
		if len(incidents) != 1 || incidents[0].TransactionID != move || incidents[0].Kind != "outside_outflow" ||
			!incidents[0].Amount.Equal(decimal.RequireFromString("-11.1")) {
			t.Fatalf("incidents = %+v, want one outside_outflow of the treasury's -11.1", incidents)
		}
		f.requireIncidentsMatchPostings(t)

		exit, _ := f.record(t, treasuryTransaction{position: 8, pending: true, effects: []treasuryEffect{
			{address: f.network.ours, amount: "-11.5"},
			{address: f.network.foreign, amount: "11.5"},
			{address: f.network.ours, amount: "-0.5", fee: true},
		}})
		f.drain(t)
		if got := f.posted(t, exit); len(got) != 0 {
			t.Fatalf("exit postings = %q, want none: it does not touch the treasury", got)
		}
		f.requireIdle(t)
		// Above the chain only by the 2 counted there before the move: the known residual of an unseen exit.
		if got, held := f.balance(t, f.assetID), f.custody(t, f.assetID); !got.Equal(decimal.RequireFromString("40.9")) ||
			!held.Equal(decimal.RequireFromString("38.9")) {
			t.Fatalf("after the exit the ledger reads %s against %s held, want 40.9 against 38.9", got, held)
		}
	})

	t.Run("an untracked address of ours to the treasury reads what the treasury gained", func(t *testing.T) {
		f := seedTreasuryNetwork(t, tronTreasury)
		f.completeHistory(t, 1, f.assetID)
		f.drain(t)
		inflow, _ := f.record(t, treasuryTransaction{position: 20, pending: true, effects: []treasuryEffect{
			{address: f.network.foreign, amount: "-100"},
			{address: f.network.ours, amount: "100"},
		}})
		f.drain(t)
		if got := f.posted(t, inflow); len(got) != 0 {
			t.Fatalf("a payment to our untracked address posted %q, want nothing: no lane owns it", got)
		}
		// The older deployment, or an operator's wallet app, recovers it into the treasury.
		move, _ := f.record(t, treasuryTransaction{position: 21, pending: true, effects: []treasuryEffect{
			{address: f.network.ours, amount: "-99"},
			{address: f.network.treasury, amount: "99"},
			{address: f.network.ours, amount: "-1", fee: true},
		}})
		f.drain(t)
		if got, want := f.posted(t, move), []string{f.network.treasury + " credit 99"}; !slices.Equal(got, want) {
			t.Fatalf("move postings = %q, want the treasury's credit alone %q", got, want)
		}
		if got := f.balance(t, f.assetID); !got.Equal(decimal.RequireFromString("99")) {
			t.Fatalf("balance = %s, want the 99 the treasury gained", got)
		}
		if incidents := f.incidents(t); len(incidents) != 0 {
			t.Fatalf("incidents = %+v, want none: the treasury was only credited", incidents)
		}
		if err := f.reserve(t, "99"); err != nil {
			t.Fatalf("a payout could not reserve the recovered 99: %v", err)
		}
		testutil.RequireRefusal(t, f.reserve(t, "1"), "23514",
			"insufficient confirmed ledger balance for reservation", "reserve beyond the recovered 99")
	})

	t.Run("a tracked address to the treasury nets to the fee", func(t *testing.T) {
		f := seedTreasuryNetwork(t, tronTreasury)
		f.completeHistory(t, 1, f.assetID)
		f.drain(t)
		// In the move's own block.
		f.track(t, 20, "5")
		move, _ := f.record(t, treasuryTransaction{position: 20, pending: true, effects: []treasuryEffect{
			{address: f.network.ours, amount: "-4.99"},
			{address: f.network.treasury, amount: "4.99"},
			{address: f.network.ours, amount: "-0.01", fee: true},
		}})
		f.drain(t)
		if got, want := f.posted(t, move), []string{
			f.network.ours + " debit 4.99", f.network.treasury + " credit 4.99", f.network.ours + " debit 0.01",
		}; !slices.Equal(got, want) {
			t.Fatalf("move postings = %q, want both sides %q", got, want)
		}
		if got, held := f.balance(t, f.assetID), f.custody(t, f.assetID); !got.Equal(decimal.RequireFromString("4.99")) ||
			!got.Equal(held) {
			t.Fatalf("balance = %s against %s held, want 5 - 0.01, exactly what is held", got, held)
		}
		if incidents := f.incidents(t); len(incidents) != 0 {
			t.Fatalf("incidents = %+v, want none: the treasury was only credited", incidents)
		}
		// Then it empties into the treasury together with a second address, which the ledger never tracked.
		second := "TSecondOtherAddress000000000000001"
		mustExec(t, f.db, `INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
			SELECT gen_random_uuid(), ?, meta_id, 77, 'm/0/77' FROM wallets WHERE id = ?`, second, f.oursWalletID)
		both, _ := f.record(t, treasuryTransaction{position: 21, pending: true, effects: []treasuryEffect{
			{address: f.network.ours, amount: "-0.5"}, {address: second, amount: "-3"},
			{address: f.network.treasury, amount: "3.5"},
		}})
		f.drain(t)
		if got, want := f.posted(t, both), []string{
			f.network.ours + " debit 0.5", f.network.treasury + " credit 3.5",
		}; !slices.Equal(got, want) {
			t.Fatalf("postings of two addresses' move = %q, want no debit at the one never tracked %q", got, want)
		}
	})
}

// The leftover the ledger counts moves out with a third party's payment it never credited: the ledger follows every
// move of that address from then on, so it stays below the chain by exactly the uncredited payment.
func TestATrackedLeftoverMixedWithUntrackedMoneyNeverReadsAboveTheChain(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, tronTreasury)
	f.completeHistory(t, 1, f.assetID)
	f.drain(t)
	f.track(t, 10, "0.1")
	f.record(t, treasuryTransaction{position: 15, pending: true, effects: []treasuryEffect{
		{address: f.network.foreign, amount: "-100"},
		{address: f.network.ours, amount: "100"},
	}})
	f.drain(t)
	for _, position := range []int64{18, 20} {
		f.record(t, treasuryTransaction{position: position, pending: true, effects: []treasuryEffect{
			{address: f.network.ours, amount: "-50"},
			{address: f.network.treasury, amount: "50"},
			{address: f.network.ours, amount: "-0.05", fee: true},
		}})
		f.drain(t)
		ledger, held := f.balance(t, f.assetID), f.custody(t, f.assetID)
		if ledger.GreaterThan(held) {
			t.Fatalf("after the move at %d the ledger reads %s against %s held", position, ledger, held)
		}
	}
	// 0.1 counted less two fees, against 100 in the treasury and nothing left at our address.
	if ledger, held := f.balance(t, f.assetID), f.custody(t, f.assetID); !ledger.IsZero() ||
		!held.Equal(decimal.RequireFromString("100")) {
		t.Fatalf("ledger %s against %s held, want 0 against 100: below by the uncredited payment", ledger, held)
	}
}

// "Already tracked" is read in chain order: a posting at or before the move's block, whenever it arrives.
func TestOurAddressIsTrackedFromItsFirstPostingInChainOrder(t *testing.T) {
	t.Parallel()
	recovery := func(f *treasuryFixture) uuid.UUID {
		move, _ := f.record(t, treasuryTransaction{position: 21, pending: true, effects: []treasuryEffect{
			{address: f.network.ours, amount: "-99"},
			{address: f.network.treasury, amount: "99"},
			{address: f.network.ours, amount: "-1", fee: true},
		}})
		f.drain(t)
		if got, want := f.posted(t, move), []string{f.network.treasury + " credit 99"}; !slices.Equal(got, want) {
			t.Fatalf("postings while our address is untracked = %q, want %q", got, want)
		}
		return move
	}

	t.Run("a posting after the move does not reach back", func(t *testing.T) {
		f := seedTreasuryNetwork(t, tronTreasury)
		f.completeHistory(t, 1, f.assetID)
		f.drain(t)
		f.record(t, treasuryTransaction{position: 20, pending: true, effects: []treasuryEffect{
			{address: f.network.foreign, amount: "-100"},
			{address: f.network.ours, amount: "100"},
		}})
		move := recovery(f)
		// A later top-up of the same address, as a sweep's gas top-up.
		f.track(t, 30, "2")
		f.drain(t)
		f.requireIdle(t)
		if got, want := f.posted(t, move), []string{f.network.treasury + " credit 99"}; !slices.Equal(got, want) {
			t.Fatalf("postings once a later posting tracks our address = %q, want still %q", got, want)
		}
		if got, held := f.balance(t, f.assetID), f.custody(t, f.assetID); !got.Equal(decimal.RequireFromString("101")) ||
			!got.Equal(held) {
			t.Fatalf("balance = %s against %s held, want 99 + 2, exactly what is held", got, held)
		}
	})

	t.Run("an earlier posting that arrives late still counts", func(t *testing.T) {
		f := seedTreasuryNetwork(t, tronTreasury)
		f.completeHistory(t, 1, f.assetID)
		f.drain(t)
		move := recovery(f)
		// The money it moved, posted only now, as a late sweep link posts it.
		f.track(t, 20, "100")
		f.drain(t)
		f.requireIdle(t)
		if got, want := f.posted(t, move), []string{
			f.network.ours + " debit 99", f.network.treasury + " credit 99", f.network.ours + " debit 1",
		}; !slices.Equal(got, want) {
			t.Fatalf("postings once the earlier posting arrived = %q, want both sides %q", got, want)
		}
		if got, held := f.balance(t, f.assetID), f.custody(t, f.assetID); !got.Equal(decimal.RequireFromString("99")) ||
			!got.Equal(held) {
			t.Fatalf("balance = %s against %s held, want 100 - 1, exactly what is held", got, held)
		}
	})
}

// Only a live posting tracks the address: one a reorg reversed does not, and re-applied it does again.
func TestOnlyALivePostingTracksOurAddress(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"reversed", "reversed and re-applied", "re-applied after the move"} {
		t.Run(name, func(t *testing.T) {
			f := seedTreasuryNetwork(t, tronTreasury)
			f.completeHistory(t, 1, f.assetID)
			f.drain(t)
			tracker := f.track(t, 10, "5")
			projectCanonicalOrphan(t, f.db, tracker, "treasury-reorg-test")
			move := uuid.Nil
			record := func() {
				move, _ = f.record(t, treasuryTransaction{position: 20, pending: true, effects: []treasuryEffect{
					{address: f.network.ours, amount: "-4.99"},
					{address: f.network.treasury, amount: "4.99"},
					{address: f.network.ours, amount: "-0.01", fee: true},
				}})
				f.drain(t)
			}
			if name == "re-applied after the move" {
				record()
			}
			want := []string{f.network.treasury + " credit 4.99"}
			if name != "reversed" {
				f.reinclude(t, tracker, 12)
				confirmStalled(t, f, tracker)
				f.postAsOurs(t, tracker)
				want = []string{
					f.network.ours + " debit 4.99", f.network.treasury + " credit 4.99", f.network.ours + " debit 0.01",
				}
			} else {
				// What it moves is then a third party's payment the ledger never credited.
				f.record(t, treasuryTransaction{position: 15, pending: true, effects: []treasuryEffect{
					{address: f.network.foreign, amount: "-5"},
					{address: f.network.ours, amount: "5"},
				}})
			}
			if move == uuid.Nil {
				record()
			}
			f.drain(t)
			if got := f.posted(t, move); !slices.Equal(got, want) {
				t.Fatalf("move postings = %q, want %q", got, want)
			}
			if got, held := f.balance(t, f.assetID), f.custody(t, f.assetID); !got.Equal(decimal.RequireFromString("4.99")) ||
				!got.Equal(held) {
				t.Fatalf("balance = %s against %s held, want exactly the 4.99 held", got, held)
			}
		})
	}
}

// Our address's postings are chain_effect postings: a reorg reverses them with the treasury's and re-inclusion
// re-applies them, whatever has happened to the posting that first tracked the address.
func TestOurAddressesSideIsReversedAndReappliedLikeTheTreasurys(t *testing.T) {
	t.Parallel()
	t.Run("with its transaction", func(t *testing.T) {
		f := seedTreasuryNetwork(t, tronTreasury)
		f.record(t, treasuryTransaction{position: 5, effects: []treasuryEffect{
			{address: f.network.treasury, amount: "50"},
		}})
		f.completeHistory(t, 1, f.assetID)
		f.drain(t)
		f.track(t, 6, "5")
		move, _ := f.record(t, treasuryTransaction{position: 20, pending: true, effects: []treasuryEffect{
			{address: f.network.ours, amount: "-4.99"},
			{address: f.network.treasury, amount: "4.99"},
			{address: f.network.ours, amount: "-0.01", fee: true},
		}})
		f.drain(t)
		if got := f.balance(t, f.assetID); !got.Equal(decimal.RequireFromString("54.99")) {
			t.Fatalf("balance after the move = %s, want 55 - 0.01", got)
		}

		projectCanonicalOrphan(t, f.db, move, "treasury-reorg-test")
		var reversed []string
		if err := f.db.Raw(`
			SELECT effect.address || ' ' || reversal.direction || ' ' || trim_scale(reversal.amount)::text
			  FROM ledger_postings reversal
			  JOIN ledger_postings original ON original.id = reversal.reverses_posting_id
			  JOIN chain_effects effect ON effect.id = original.chain_effect_id
			  JOIN chain_events event ON event.id = effect.event_id
			 WHERE event.chain_transaction_id = ? ORDER BY effect.effect_index`, move).Scan(&reversed).Error; err != nil {
			t.Fatal(err)
		}
		if want := []string{
			f.network.ours + " credit 4.99", f.network.treasury + " debit 4.99", f.network.ours + " credit 0.01",
		}; !slices.Equal(reversed, want) {
			t.Fatalf("reversals = %q, want every side of the move %q", reversed, want)
		}
		if got := f.balance(t, f.assetID); !got.Equal(decimal.RequireFromString("55")) {
			t.Fatalf("balance after the reorg = %s, want the move undone", got)
		}

		f.reinclude(t, move, 25)
		f.drain(t)
		f.requireIdle(t)
		if got, held := f.balance(t, f.assetID), f.custody(t, f.assetID); !got.Equal(decimal.RequireFromString("54.99")) ||
			!got.Equal(held) {
			t.Fatalf("balance after re-inclusion = %s against %s held, want the move's 54.99 again", got, held)
		}
	})

	t.Run("even when the posting that tracked the address was reorged away", func(t *testing.T) {
		f := seedTreasuryNetwork(t, tronTreasury)
		f.record(t, treasuryTransaction{position: 5, effects: []treasuryEffect{
			{address: f.network.treasury, amount: "50"},
		}})
		f.completeHistory(t, 1, f.assetID)
		f.drain(t)
		tracker := f.track(t, 6, "5")
		move, _ := f.record(t, treasuryTransaction{position: 20, pending: true, effects: []treasuryEffect{
			{address: f.network.ours, amount: "-4.99"},
			{address: f.network.treasury, amount: "4.99"},
			{address: f.network.ours, amount: "-0.01", fee: true},
		}})
		f.drain(t)
		if got := f.balance(t, f.assetID); !got.Equal(decimal.RequireFromString("54.99")) {
			t.Fatalf("balance after the move = %s, want 55 - 0.01", got)
		}
		projectCanonicalOrphan(t, f.db, tracker, "treasury-reorg-test")
		projectCanonicalOrphan(t, f.db, move, "treasury-reorg-test")
		f.reinclude(t, move, 25)
		f.drain(t)
		f.requireIdle(t)
		if got, want := f.posted(t, move), []string{
			f.network.ours + " debit 4.99", f.network.treasury + " credit 4.99", f.network.ours + " debit 0.01",
		}; !slices.Equal(got, want) {
			t.Fatalf("roots of the re-included move = %q, want %q", got, want)
		}
		if got, held := f.balance(t, f.assetID), f.custody(t, f.assetID); !got.Equal(decimal.RequireFromString("49.99")) ||
			!got.Equal(held) {
			t.Fatalf("balance = %s against %s held, want 50 - 0.01: our address's debit re-applied", got, held)
		}
	})
}

// The gate is the asset's coverage certificate: a re-walk for another token, or one that fails, cannot stop it.
func TestAnOpenAssetKeepsPostingWhileItsTreasuryIsRewalked(t *testing.T) {
	t.Parallel()
	for _, failed := range []bool{false, true} {
		t.Run(map[bool]string{false: "walk pending", true: "walk failed"}[failed], func(t *testing.T) {
			f := seedTreasuryNetwork(t, tronTreasury)
			f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
				{address: f.network.treasury, amount: "100"},
			}})
			f.completeHistory(t, 1, f.assetID)
			f.drain(t)
			f.rewalk(t)
			if failed {
				f.failWalk(t)
			}
			topUp, _ := f.record(t, treasuryTransaction{position: 30, pending: true, effects: []treasuryEffect{
				{address: f.network.foreign, amount: "-50"},
				{address: f.network.treasury, amount: "50"},
			}})
			spend, _ := f.record(t, treasuryTransaction{position: 31, pending: true, effects: []treasuryEffect{
				{address: f.network.treasury, amount: "-80"},
				{address: f.network.foreign, amount: "80"},
			}})
			f.drain(t)

			if got, want := f.posted(t, topUp), []string{f.network.treasury + " credit 50"}; !slices.Equal(got, want) {
				t.Fatalf("top-up postings during the walk = %q, want %q", got, want)
			}
			if got, want := f.posted(t, spend), []string{f.network.treasury + " debit 80"}; !slices.Equal(got, want) {
				t.Fatalf("outside spend postings during the walk = %q, want %q", got, want)
			}
			if got := f.balance(t, f.assetID); !got.Equal(decimal.RequireFromString("70")) {
				t.Fatalf("balance = %s, want 100 + 50 - 80, as on chain", got)
			}
			incidents := f.incidents(t)
			if len(incidents) != 1 || incidents[0].TransactionID != spend || incidents[0].Kind != "outside_outflow" {
				t.Fatalf("incidents = %+v, want one outside_outflow on the spend", incidents)
			}
			f.requireIncidentsMatchPostings(t)
			if err := f.reserve(t, "70"); err != nil {
				t.Fatalf("a payout could not reserve what the treasury holds: %v", err)
			}
			testutil.RequireRefusal(t, f.reserve(t, "1"), "23514",
				"insufficient confirmed ledger balance for reservation", "reserve money that left")
		})
	}
}

// An incident states a movement the ledger took: one raised for an unposted debit would tell the operator the
// ledger kept money it never took out.
func TestNoIncidentIsRaisedForADebitTheLedgerHasNotTaken(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, tronTreasury)
	f.completeHistory(t, 1, f.assetID)
	f.drain(t)
	// Confirmed after the gate opened, and not yet materialised.
	spend, _ := f.record(t, treasuryTransaction{position: 30, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "-5"},
		{address: f.network.foreign, amount: "5"},
	}})
	if err := f.db.Transaction(func(tx *gorm.DB) error { return raiseTreasuryIncidents(tx, spend) }); err != nil {
		t.Fatalf("raise before posting: %v", err)
	}
	if incidents := f.incidents(t); len(incidents) != 0 {
		t.Fatalf("incidents before the debit posted = %+v, want none", incidents)
	}
	f.drain(t)
	if incidents := f.incidents(t); len(incidents) != 1 || incidents[0].TransactionID != spend {
		t.Fatalf("incidents once the late claim posted it = %+v, want the spend's", incidents)
	}
	f.requireIncidentsMatchPostings(t)
}

// A reorged treasury posting that re-confirms while the treasury re-walks is re-applied at once, not stranded.
func TestAReorgedTreasuryPostingReconfirmedDuringARewalkIsReapplied(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, amount, want string
	}{
		{"credit", "12", "112"},
		{"debit", "-60", "40"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := seedTreasuryNetwork(t, tronTreasury)
			f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
				{address: f.network.treasury, amount: "100"},
			}})
			f.completeHistory(t, 1, f.assetID)
			f.drain(t)
			moved, _ := f.record(t, treasuryTransaction{position: 50, pending: true, effects: []treasuryEffect{
				{address: f.network.treasury, amount: test.amount},
			}})
			f.drain(t)
			projectCanonicalOrphan(t, f.db, moved, "treasury-reorg-test")
			if got := f.balance(t, f.assetID); !got.Equal(decimal.RequireFromString("100")) {
				t.Fatalf("balance after the reorg = %s, want the movement reversed", got)
			}

			f.rewalk(t)
			f.reinclude(t, moved, 60)
			f.drain(t)
			if got := f.balance(t, f.assetID); !got.Equal(decimal.RequireFromString(test.want)) {
				t.Fatalf("balance after re-inclusion during the walk = %s, want %s", got, test.want)
			}
			f.completeHistory(t, 1, f.assetID)
			f.drain(t)
			f.requireIdle(t)
			if got := f.balance(t, f.assetID); !got.Equal(decimal.RequireFromString(test.want)) {
				t.Fatalf("balance after the walk completed = %s, want %s once", got, test.want)
			}
		})
	}
}

// The candidates are read in one statement and each gate opens in another: the gate's own statement re-reads the
// walk status, so a re-walk that starts in between opens nothing, and the catch-up stays whole for later.
func TestTheGateStatementRechecksTheWalkStatus(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, tronTreasury)
	// Imported newest first, as Tronscan pages.
	f.record(t, treasuryTransaction{position: 20, history: true, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "-60"},
		{address: f.network.foreign, amount: "60"},
	}})
	f.record(t, treasuryTransaction{position: 10, history: true, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "100"},
	}})
	f.completeHistory(t, 1, f.assetID)
	f.rewalk(t)
	var positions []int64
	if err := f.db.Raw(openTreasuryGateSQL(), f.blockchainID, f.assetID, f.blockchainID, f.assetID).
		Scan(&positions).Error; err != nil {
		t.Fatalf("run the gate statement: %v", err)
	}
	if len(positions) != 0 {
		t.Fatalf("the gate statement opened at %v while the walk was pending", positions)
	}
	if _, opened := f.gate(t, f.assetID); opened {
		t.Fatal("a gate exists after the statement refused")
	}

	f.completeHistory(t, 1, f.assetID)
	f.drain(t)
	if position, opened := f.gate(t, f.assetID); !opened || position != 20 {
		t.Fatalf("gate = %d/%t, want opened at the backlog's top block 20", position, opened)
	}
	var writers int64
	if err := f.db.Raw(`SELECT count(DISTINCT xmin::text) FROM ledger_postings`).
		Scan(&writers).Error; err != nil {
		t.Fatal(err)
	}
	if got := f.balance(t, f.assetID); writers != 1 || !got.Equal(decimal.RequireFromString("40")) {
		t.Fatalf("balance %s written by %d transactions, want 40 by the one catch-up", got, writers)
	}
	if incidents := f.incidents(t); len(incidents) != 0 {
		t.Fatalf("incidents = %+v, want none: the debit was history", incidents)
	}
}

// Beside 5,000 customer deposits still confirming, on statistics from before them, on none and on fresh ones, the gate
// opens, and its check of what still confirms read the treasury's 100 movements by key, not the network's.
func TestTheGateReadsTheTreasurysMovementsAloneBesideWaitingDeposits(t *testing.T) {
	t.Parallel()
	const deposits = 5_000
	f := seedTreasuryNetwork(t, tronTreasury)
	for range 100 {
		f.record(t, treasuryTransaction{position: 90, effects: []treasuryEffect{{address: f.network.treasury, amount: "9"}}})
	}
	f.completeHistory(t, 1, f.assetID)
	mustExec(t, f.db, `ANALYZE`)
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
			effective_policy_id, effective_policy_version, required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmation_calculated_at, scanner_stale, scanner_lag,
			created_at, updated_at)
		SELECT gen_random_uuid(), ?, 'waiting' || n, ?, 80, ?, 'detected', true, ?, ?, ?, 0, ?, 0, now(), false, 0,
		       now(), now()
		  FROM generate_series(1, ?) AS n`, f.blockchainID, f.block(t, 80), f.blockHash(80), f.policyID, f.policyVersion,
		f.required, f.required, deposits)
	mustExec(t, f.db, `
		INSERT INTO chain_events (id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision, event_time)
		SELECT gen_random_uuid(), blockchain_id, inclusion_block_id, 80, inclusion_block_hash, id, 'waiting:' || tx_hash,
		       tx_hash, 'k', 'node', 'canonical', 'provisional', 1, now()
		  FROM chain_transactions WHERE blockchain_id = ? AND state = 'detected'`, f.blockchainID)
	mustExec(t, f.db, `
		INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount,
			raw_amount, kind)
		SELECT gen_random_uuid(), blockchain_id, id, 'to', 0, ?, ?, 1, '1', 'balance_delta'
		  FROM chain_events WHERE blockchain_id = ? AND event_key LIKE 'waiting:%'`, f.assetID, f.network.ours,
		f.blockchainID)

	type planNode struct {
		Rows  float64    `json:"Actual Rows"`
		Hit   int64      `json:"Shared Hit Blocks"`
		Read  int64      `json:"Shared Read Blocks"`
		Plans []planNode `json:"Plans"`
	}
	for _, statistics := range []struct{ label, sql string }{
		{"from before the deposits", ""},
		{"none", `SELECT count(pg_clear_relation_stats('public', relname::text)) FROM pg_class
		           WHERE relnamespace = 'public'::regnamespace AND relkind IN ('r', 'i')`},
		{"fresh", `ANALYZE`},
	} {
		if statistics.sql != "" {
			mustExec(t, f.db, statistics.sql)
		}
		var raw string
		var rows int64
		rolledBack := errors.New("rolled back")
		if err := f.db.Transaction(func(tx *gorm.DB) error {
			// What the opened gate queues is another statement's reading.
			mustExec(t, tx, `ALTER TABLE treasury_funding_gates DISABLE TRIGGER treasury_funding_gates_queue_late_work`)
			before := testutil.RowsRead(t, tx, "chain_events", "chain_transactions")
			defer func() { rows = testutil.RowsRead(t, tx, "chain_events", "chain_transactions") - before }()
			if err := tx.Raw("EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+openTreasuryGateSQL(), f.blockchainID, f.assetID,
				f.blockchainID, f.assetID).Scan(&raw).Error; err != nil {
				return err
			}
			return rolledBack
		}); !errors.Is(err, rolledBack) {
			t.Fatalf("statistics %s: %v", statistics.label, err)
		}
		var explained []struct {
			Plan planNode `json:"Plan"`
		}
		if err := json.Unmarshal([]byte(raw), &explained); err != nil || len(explained) != 1 {
			t.Fatalf("decode the plan: %v\n%s", err, raw)
		}
		insert := explained[0].Plan
		// The insert reads the decision last, and the check is that read's one subplan.
		decision := insert.Plans[len(insert.Plans)-1]
		if insert.Rows != 1 || len(decision.Plans) != 1 {
			t.Fatalf("statistics %s: %v gates opened by %d checks, want one by one\n%s", statistics.label, insert.Rows,
				len(decision.Plans), raw)
		}
		check := decision.Plans[0].Hit + decision.Plans[0].Read
		t.Logf("statistics %s: %d buffers, %d rows", statistics.label, check, rows)
		if rows > deposits/2 {
			t.Errorf("statistics %s: the gate read %d events and transactions, want the treasury's 100 movements' alone",
				statistics.label, rows)
		}
		if check < 100 || check > deposits/2 {
			t.Errorf("statistics %s: the check read %d buffers, want the treasury's 100 movements beside %d deposits",
				statistics.label, check, deposits)
		}
	}
}

func TestAReorgOfAPostedOutsideCreditReversesIt(t *testing.T) {
	t.Parallel()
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
		SELECT count(*) FROM ledger_postings reversal
		  JOIN ledger_postings original ON original.id = reversal.reverses_posting_id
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

// Imported newest first, as Tronscan pages; posted in one transaction, oldest block first. The third moves 4 to our
// other address: only the treasury's -4 posts (15 - 6 - 4 = 5, below the chain by the 4), and so it does with the
// address tracked since block 25 (1 + 5 = 6): a credit at our address never posts.
func TestTheCatchUpPostsTheWholeBacklogInOneTransactionInChainOrder(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		tracked bool
		want    string
	}{
		{"our address untracked", false, "5"},
		{"our address tracked", true, "6"},
	} {
		t.Run(test.name, func(t *testing.T) {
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
			want := []uuid.UUID{first, second, third}
			var tracker uuid.UUID
			if test.tracked {
				tracker = f.track(t, 25, "1")
			}
			f.completeHistory(t, 1, f.assetID)

			if err := f.processor.ProcessNext(t.Context(), f.blockchainID, f.stream); err != nil {
				t.Fatalf("the pass that opens the gate: %v", err)
			}
			var order []uuid.UUID
			if err := f.db.Raw(`
				SELECT event.chain_transaction_id
				  FROM ledger_postings posting
				  JOIN chain_effects effect ON effect.id = posting.chain_effect_id
				  JOIN chain_events event ON event.id = effect.event_id
				 WHERE event.chain_transaction_id <> ?
				 ORDER BY posting.ctid`, tracker).Scan(&order).Error; err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(order, want) {
				t.Fatalf("posting order = %v, want %v", order, want)
			}
			var writers int64
			if err := f.db.Raw(`
				SELECT count(DISTINCT posting.xmin::text)
				  FROM ledger_postings posting
				  JOIN chain_effects effect ON effect.id = posting.chain_effect_id
				  JOIN chain_events event ON event.id = effect.event_id
				 WHERE event.chain_transaction_id <> ?`, tracker).Scan(&writers).Error; err != nil {
				t.Fatal(err)
			}
			if writers != 1 {
				t.Fatalf("the backlog was written by %d transactions, want one: a reservation between them "+
					"would see a partial ledger", writers)
			}
			if position, opened := f.gate(t, f.assetID); !opened || position != 30 {
				t.Fatalf("gate = %d/%t, want opened at the backlog's top block 30", position, opened)
			}
			if got := f.balance(t, f.assetID); !got.Equal(decimal.RequireFromString(test.want)) {
				t.Fatalf("balance = %s, want %s", got, test.want)
			}
			if got, held := f.balance(t, f.assetID), f.custody(t, f.assetID); got.GreaterThan(held) {
				t.Fatalf("balance = %s above the %s held", got, held)
			}
		})
	}
}

// A walk that stores an old outflow after the gate opened books it and names no incident: no reorg brought it.
func TestAnOldOutflowAWalkStoresLateIsNoIncident(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, tronTreasury)
	f.record(t, treasuryTransaction{position: 30, history: true, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "100"},
	}})
	f.completeHistory(t, 1, f.assetID)
	f.drain(t)
	late, _ := f.record(t, treasuryTransaction{position: 20, pending: true, history: true, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "-3"},
	}})
	f.drain(t)
	if posted, incidents := f.posted(t, late), f.incidents(t); len(posted) != 1 || len(incidents) != 0 {
		t.Fatalf("posted %q, incidents %+v; want the outflow booked and none raised", posted, incidents)
	}
}

// A backlog over the bound stays closed and says so; its refusal is not recounted on every idle pass.
func TestACatchUpOverTheBoundIsRefusedOnceAndSaysSo(t *testing.T) {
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
	f.requireReason(t, f.assetID, "over_the_cap")

	// Counted again, this pass would open the gate: it is not, until the refusal is an hour old.
	treasuryCatchUpLimit = 3
	f.requireIdle(t)
	if _, opened := f.gate(t, f.assetID); opened {
		t.Fatal("the refused backlog was recounted on the next idle pass")
	}
	mustExec(t, f.db, `
		UPDATE treasury_funding_refusals SET refused_at = refused_at - interval '61 minutes'
		 WHERE blockchain_id = ? AND chain_asset_id = ?`, f.blockchainID, f.assetID)
	f.drain(t)
	if got := f.balance(t, f.assetID); !got.Equal(decimal.RequireFromString("3")) {
		t.Fatalf("balance = %s, want the whole backlog of 3", got)
	}
	var openedAt time.Time
	if err := f.db.Raw(`SELECT opened_at FROM treasury_funding_gates WHERE blockchain_id = ? AND chain_asset_id = ?`,
		f.blockchainID, f.assetID).Row().Scan(&openedAt); err != nil {
		t.Fatal(err)
	}
	if status := f.status(t, f.assetID); !status.Counted || status.Reason != nil ||
		status.CountedSince == nil || !status.CountedSince.Equal(openedAt) {
		t.Fatalf("status = %+v, want counted since the gate opened at %s", status, openedAt)
	}
}

func TestTheGateStaysClosedUntilTheTreasuryHistoryCoversTheAsset(t *testing.T) {
	t.Parallel()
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

	t.Run("an asset with no gate waits for a re-walk to complete", func(t *testing.T) {
		f := seedTreasuryNetwork(t, tronTreasury)
		token := f.token(t, "tron:trc20:TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t", 1)
		f.completeHistory(t, 1, f.assetID)
		f.drain(t)
		credit, _ := f.record(t, treasuryTransaction{position: 10, history: true, effects: []treasuryEffect{
			{address: f.network.treasury, amount: "7", asset: token},
		}})
		// A walk that was to cover the token never ended.
		f.completeHistory(t, 1, f.assetID, token)
		testutil.WithTriggersDisabled(t, f.db, "history_backfill_jobs", func(tx *gorm.DB) {
			mustExec(t, tx, `UPDATE history_backfill_jobs SET status = 'cancelled' WHERE generation = (
				SELECT max(generation) FROM history_backfill_jobs)`)
		})
		f.drain(t)
		if _, opened := f.gate(t, token); opened {
			t.Fatal("a walk that was cancelled opened the gate of the token it was to cover")
		}
		// A walk covering the token completed, but a newer one is running: the walk status still opens gates.
		f.completeHistory(t, 1, f.assetID, token)
		f.rewalk(t)
		f.drain(t)
		if _, opened := f.gate(t, token); opened {
			t.Fatal("the token's gate opened while the treasury was re-walked")
		}
		if got := f.posted(t, credit); len(got) != 0 {
			t.Fatalf("token postings during the re-walk = %q, want none", got)
		}
		f.completeHistory(t, 1, f.assetID, token)
		f.drain(t)
		if got := f.posted(t, credit); len(got) != 1 {
			t.Fatalf("token postings after the re-walk = %q, want its credit", got)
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

	for _, asset := range []string{"the asset", "another asset", "an asset no walk covers"} {
		t.Run("an unconfirmed live transaction of "+asset+" below the backlog's top holds the gate", func(t *testing.T) {
			f := seedTreasuryNetwork(t, tronTreasury)
			token := f.token(t, "tron:trc20:TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t", 1)
			unwalked := f.token(t, "tron:trc20:TEkxiTehnzSmSe2XqrBj4w32RUN966rdz8", 2)
			moved := map[string]uuid.UUID{"the asset": f.assetID, "another asset": token,
				"an asset no walk covers": unwalked}[asset]
			f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
				{address: f.network.treasury, amount: "9"},
			}})
			pending, _ := f.record(t, treasuryTransaction{position: 8, stalled: true, effects: []treasuryEffect{
				{address: f.network.treasury, amount: "-2", asset: moved},
			}})
			// Neither holds it: one unconfirmed above its backlog's top, another asset's credit above that.
			f.record(t, treasuryTransaction{position: 11, stalled: true, effects: []treasuryEffect{
				{address: f.network.treasury, amount: "1"},
			}})
			f.record(t, treasuryTransaction{position: 12, effects: []treasuryEffect{
				{address: f.network.treasury, amount: "7", asset: token},
			}})
			f.completeHistory(t, 1, f.assetID, token)
			f.requireIdle(t)
			if _, opened := f.gate(t, f.assetID); opened {
				t.Fatal("the gate opened while a transaction below its block was unconfirmed")
			}
			confirmStalled(t, f, pending)
			f.drain(t)
			if position, opened := f.gate(t, f.assetID); !opened || position != 10 {
				t.Fatalf("once the transaction confirmed the gate is open: %t at %d, want it open at its backlog's top 10",
					opened, position)
			}
			if _, opened := f.gate(t, token); opened {
				t.Fatal("the asset's gate opened the token's too, below whose top a transaction is unconfirmed")
			}
			if incidents := f.incidents(t); len(incidents) != 0 {
				t.Fatalf("incidents = %+v, want none: the debit was below the gate's block", incidents)
			}
		})
	}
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
	t.Parallel()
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
				f.bound(t, "bip44", test.binding)
			}
			credit, _ := f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
				{address: f.network.treasury, amount: "1"},
			}})
			if test.network.namespace == "xrpl" {
				// The node's reading adds up to the walked history, so the walk reached the account's creation.
				f.readXRPLTreasury(t, 1_000_000, 15)
			}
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
// discarded at 5,000 effects, 0.5 s per idle pass). An untracked address of ours on the other side leaves every one
// of its effects unposted, and its tracking is looked up once, not once per effect (at 300 moves the planner
// otherwise repeats it per effect). Each idle claim must discard at most a few rows per effect, and run no plan node
// more than a few times per effect.
func TestAnIdleClaimOverAPostedTreasuryHistoryStaysLinear(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		counterparty string
		rows         int
	}{
		{"a foreign address", 1500},
		{"our untracked address", 1500},
		{"our untracked address", 300},
	} {
		rows := test.rows
		t.Run(fmt.Sprintf("%s, %d moves", test.counterparty, rows), func(t *testing.T) {
			f := seedTreasuryNetwork(t, tronTreasury)
			other := f.network.foreign
			if test.counterparty == "our untracked address" {
				other = f.network.ours
			}
			blockID := f.block(t, 100)
			mustExec(t, f.db, `
				INSERT INTO chain_transactions (
					id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash,
					state, succeeded, effective_policy_id, effective_policy_version,
					required_confirmation_count, current_confirmation_count, remaining_confirmation_count,
					progress_percent, confirmed_at, confirmation_calculated_at, scanner_stale, processed_position,
					scanner_lag, created_at, updated_at
				) SELECT gen_random_uuid(), ?, 'bulk' || n, ?, 100, ?, 'confirmed', true, ?, ?, ?, ?, 0, 100,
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
			for index, address := range []string{f.network.treasury, other} {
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
			if got := f.balance(t, f.assetID); !got.Equal(decimal.NewFromInt(int64(rows))) {
				t.Fatalf("balance = %s, want the %d credits the catch-up posted", got, rows)
			}
			mustExec(t, f.db, `ANALYZE`)
			f.requireIdle(t)

			// Every move queued again, as a burst of changes would: one chunk reads them all.
			mustExec(t, f.db, `
				INSERT INTO late_work_transactions (chain_transaction_id, blockchain_id)
				SELECT id, blockchain_id FROM chain_transactions WHERE blockchain_id = ?`, f.blockchainID)
			{
				name := "late work"
				var plan string
				if err := f.db.Transaction(func(tx *gorm.DB) error {
					return tx.Raw("EXPLAIN (ANALYZE, FORMAT JSON) "+lateWorkSQL, f.blockchainID,
						lockedLateWork(t, tx, f.blockchainID, rows), f.blockchainID).Scan(&plan).Error
				}); err != nil {
					t.Fatal(err)
				}
				var explained []struct {
					Plan map[string]any `json:"Plan"`
				}
				if err := json.Unmarshal([]byte(plan), &explained); err != nil || len(explained) != 1 {
					t.Fatalf("decode EXPLAIN output: %v\n%s", err, plan)
				}
				discarded, runs := 0.0, 0.0
				var walk func(node map[string]any)
				walk = func(node map[string]any) {
					removed, _ := node["Rows Removed by Join Filter"].(float64)
					loops, _ := node["Actual Loops"].(float64)
					discarded = max(discarded, removed*max(loops, 1))
					runs = max(runs, loops)
					children, _ := node["Plans"].([]any)
					for _, child := range children {
						if childNode, ok := child.(map[string]any); ok {
							walk(childNode)
						}
					}
				}
				walk(explained[0].Plan)
				if discarded > float64(4*rows) || runs > float64(4*rows) {
					t.Fatalf("the %s claim's join discarded %.0f rows and ran a node %.0f times over %d posted effects, "+
						"want at most %d each: it went quadratic\n%s", name, discarded, runs, rows, 4*rows, plan)
				}
			}
		})
	}
}

// Every EVM network, and every other one before its catch-up, has no open gate: its late work never runs the
// treasury branch (the only reader of wallet_meta there), whichever plan the statistics of the day produce.
func TestTheTreasuryClaimReadsNothingOnANetworkWithNoOpenGate(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, tronTreasury)
	for position := int64(1); position <= 3; position++ {
		f.record(t, treasuryTransaction{position: position, effects: []treasuryEffect{
			{address: f.network.treasury, amount: "1"},
		}})
	}
	f.completeHistory(t, 1, f.assetID)
	// Hash joins build the treasury's side before asking about gates; the planner's default here does not.
	for _, planner := range []string{"SET LOCAL enable_nestloop = on", "SET LOCAL enable_nestloop = off"} {
		var plan string
		if err := f.db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec(planner).Error; err != nil {
				return err
			}
			return tx.Raw("EXPLAIN (ANALYZE, FORMAT JSON) "+lateWorkSQL, f.blockchainID,
				lockedLateWork(t, tx, f.blockchainID, 64), f.blockchainID).Scan(&plan).Error
		}); err != nil {
			t.Fatal(err)
		}
		var explained []struct {
			Plan map[string]any `json:"Plan"`
		}
		if err := json.Unmarshal([]byte(plan), &explained); err != nil || len(explained) != 1 {
			t.Fatalf("decode EXPLAIN output: %v\n%s", err, plan)
		}
		read, branch := 0.0, false
		var walk func(node map[string]any)
		walk = func(node map[string]any) {
			if node["Relation Name"] == "wallet_meta" {
				branch = true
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
		if !branch {
			t.Fatalf("%s: the plan reads no wallet_meta, so the treasury branch is not in it\n%s", planner, plan)
		}
		if read != 0 {
			t.Fatalf("%s: the treasury branch ran %.0f times with no gate open, want never\n%s", planner, read, plan)
		}
	}
}

// Tests run as the schema owner; the worker runs as fiatless_runtime, so prove its grants.
func TestTheTreasuryBranchRunsAsTheRuntimeRole(t *testing.T) {
	t.Parallel()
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
		for pass := range 10 {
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
