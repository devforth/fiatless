package schemarules

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Every kind names each of its columns IS NULL or IS NOT NULL: a CHECK passes on NULL.
func TestAWithdrawalsKindDecidesItsColumns(t *testing.T) {
	t.Parallel()
	f := testutil.SeedKindFixture(t)
	payout := f.MustInsert(t, f.Payout())
	reference, address, maxFee := "order-1", f.Address, "1"
	for name, move := range map[string]func() testutil.InternalMove{
		"a sweep without its wallet": func() testutil.InternalMove { move := f.Sweep(); move.Wallet = nil; return move },
		"a sweep without its address": func() testutil.InternalMove {
			move := f.Sweep()
			move.Source = nil
			return move
		},
		"a sweep without its fee cap": func() testutil.InternalMove { move := f.Sweep(); move.MaxFee = nil; return move },
		"a sweep with a merchant's reference": func() testutil.InternalMove {
			move := f.Sweep()
			move.ExternalID = &reference
			return move
		},
		"a payout from a deposit address": func() testutil.InternalMove {
			move := f.Payout()
			move.Source = &address
			return move
		},
		"a payout with a fee cap":     func() testutil.InternalMove { move := f.Payout(); move.MaxFee = &maxFee; return move },
		"a payout waiting on another": func() testutil.InternalMove { move := f.Payout(); move.After = &payout; return move },
		"a gas top-up with a merchant's reference": func() testutil.InternalMove {
			move := f.TopUpTo(f.Address)
			move.ExternalID = &reference
			return move
		},
		"a gas top-up waiting on another": func() testutil.InternalMove {
			move := f.TopUpTo(f.Address)
			move.After = &payout
			return move
		},
		"a gas top-up from a deposit wallet": func() testutil.InternalMove {
			move := f.TopUpTo(f.Address)
			move.Wallet = &f.Wallet
			return move
		},
	} {
		t.Run(name, func(t *testing.T) {
			testutil.RequireRefusal(t, f.InsertUnguarded(t, move()), "23514", "ck_withdrawals_kind_shape", name)
		})
	}
	if err := f.InsertUnguarded(t, f.Sweep()); err != nil {
		t.Fatalf("control: a whole sweep was refused: %v", err)
	}
}

// A sweep leaves an active deposit wallet for the bound treasury; a gas top-up sends native to a deposit wallet.
func TestAnInternalMoveRunsOnlyBetweenTheTreasuryAndADepositWallet(t *testing.T) {
	t.Parallel()
	f := testutil.SeedKindFixture(t)
	payout := f.MustInsert(t, f.Payout())
	otherWallet, otherAddress := f.NewWallet(t, "kind-other-customer")
	otherTopUp, _, err := f.InsertPair(otherWallet, otherAddress)
	if err != nil {
		t.Fatalf("control: the other customer's pair: %v", err)
	}
	_, idleAddress := f.NewWallet(t, "kind-idle-customer")
	nobody, unknownWallet := "0x"+strings.Repeat("22", 20), uuid.New()
	for _, test := range []struct {
		name, refusal string
		move          func() testutil.InternalMove
	}{
		{"a sweep naming another wallet's address", "sweep_leaves_an_active_deposit_wallet", func() testutil.InternalMove {
			move := f.Sweep()
			move.Source = &idleAddress
			return move
		}},
		{"a sweep from no wallet of ours", "sweep_leaves_an_active_deposit_wallet", func() testutil.InternalMove {
			move := f.Sweep()
			move.Wallet = &unknownWallet
			return move
		}},
		{"a sweep to anyone but the treasury", "sweep_pays_the_treasury", func() testutil.InternalMove {
			move := f.Sweep()
			move.Destination = nobody
			return move
		}},
		{"a sweep waiting on a payout", "sweep_waits_on_its_own_gas_top_up", func() testutil.InternalMove {
			move := f.Sweep()
			move.After = &payout
			return move
		}},
		{"a sweep waiting on another address's top-up", "sweep_waits_on_its_own_gas_top_up", func() testutil.InternalMove {
			move := f.Sweep()
			move.After = &otherTopUp
			return move
		}},
		{"a gas top-up of a token", "gas_top_up_is_native", func() testutil.InternalMove {
			move := f.TopUpTo(f.Address)
			move.Asset = f.Network.TokenAssetID
			return move
		}},
		{"a gas top-up to no deposit wallet", "gas_top_up_reaches_a_deposit_wallet", func() testutil.InternalMove {
			return f.TopUpTo(nobody)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			testutil.RequireRefusal(t, f.InsertAlone(t, test.move()), "23514", test.refusal, test.name)
		})
	}
	if _, _, err := f.InsertPair(f.Wallet, f.Address); err != nil {
		t.Fatalf("control: a top-up and the sweep behind it: %v", err)
	}
}

// One live sweep per deposit address (two would spend one balance) and one live gas top-up (two would pay one gap).
func TestADepositAddressHasOneLiveSweepAndOneLiveGasTopUp(t *testing.T) {
	t.Parallel()
	f := testutil.SeedKindFixture(t)
	topUp, sweep, err := f.InsertPair(f.Wallet, f.Address)
	if err != nil {
		t.Fatalf("the first pair: %v", err)
	}
	_, err = f.Insert(f.DB, f.Sweep())
	testutil.RequireRefusal(t, err, "23505", "uq_withdrawals_live_sweep_source", "a second live sweep")
	testutil.RequireRefusal(t, f.InsertAlone(t, f.TopUpTo(f.Address)), "23505", "uq_withdrawals_live_gas_top_up",
		"a second live gas top-up")

	f.Fail(t, topUp, sweep)
	if _, _, err := f.InsertPair(f.Wallet, f.Address); err != nil {
		t.Fatalf("a new pair once the first ended: %v", err)
	}
}

// Alone a gas top-up sends gas that nothing spends: it commits only with the sweep that waits on it.
func TestAGasTopUpCommitsOnlyWithTheSweepThatWaitsOnIt(t *testing.T) {
	t.Parallel()
	f := testutil.SeedKindFixture(t)
	// Another address's sweep is no sweep of this top-up's.
	other, address := f.NewWallet(t, "kind-other-sweep")
	f.MustInsert(t, f.SweepFrom(other, address))
	err := f.DB.Transaction(func(tx *gorm.DB) error {
		_, err := f.Insert(tx, f.TopUpTo(f.Address))
		return err
	})
	testutil.RequireRefusal(t, err, "23514", "gas_top_up_commits_with_its_sweep", "a lone gas top-up")
	var topUps int64
	if err := f.DB.Raw(`SELECT count(*) FROM withdrawals WHERE kind = 'gas_top_up'`).Scan(&topUps).Error; err != nil ||
		topUps != 0 {
		t.Fatalf("%d gas top-ups committed (%v), want none", topUps, err)
	}
	if _, _, err := f.InsertPair(f.Wallet, f.Address); err != nil {
		t.Fatalf("control: the pair: %v", err)
	}
}

// What an internal move is and where it leaves from never change.
func TestAnInternalMovesKindAndSourceNeverChange(t *testing.T) {
	t.Parallel()
	f := testutil.SeedKindFixture(t)
	topUp, sweep, err := f.InsertPair(f.Wallet, f.Address)
	if err != nil {
		t.Fatal(err)
	}
	for column, statement := range map[string]string{
		"kind":                `UPDATE withdrawals SET kind = 'payout' WHERE id = ?`,
		"source_wallet_id":    `UPDATE withdrawals SET source_wallet_id = gen_random_uuid() WHERE id = ?`,
		"source_address":      `UPDATE withdrawals SET source_address = 'elsewhere' WHERE id = ?`,
		"max_fee_atomic":      `UPDATE withdrawals SET max_fee_atomic = 1 WHERE id = ?`,
		"after_withdrawal_id": `UPDATE withdrawals SET after_withdrawal_id = NULL WHERE id = ?`,
	} {
		testutil.RequireRefusal(t, f.DB.Exec(statement, sweep).Error, "55000",
			"withdrawal command identity is immutable", "a changed "+column)
	}
	testutil.RequireRefusal(t, f.DB.Exec(`UPDATE withdrawals SET kind = 'payout' WHERE id = ?`, topUp).Error,
		"55000", "withdrawal command identity is immutable", "a top-up turned payout")
}

// A sweep's amount leaves a deposit address, not a ledger account: it never holds a principal.
func TestASweepHoldsNoPrincipal(t *testing.T) {
	t.Parallel()
	f := testutil.SeedKindFixture(t)
	account := testutil.CreateOutboundAccount(t, f.DB, f.Network, f.Network.TokenAssetID)
	testutil.CreditOutboundAccount(t, f.DB, account, testutil.MustParseExactAmount("5"))
	const owner = "kind-test-worker"
	sweep := f.MustInsert(t, f.Sweep())
	fence := testutil.ClaimOutboundWithdrawal(t, f.DB, sweep, owner)
	hold := testutil.NewOutboundReservation(account, models.Withdrawal{ID: sweep}, models.WithdrawalReservationPurposePrincipal,
		"1", fence, owner)
	testutil.RequireRefusal(t, f.DB.Omit(clause.Associations).Create(&hold).Error, "23514",
		"sweep_holds_no_principal", "a sweep's principal hold")

	payout := testutil.CreateOutboundWithdrawal(t, f.DB, f.Network, f.Network.TokenAssetID, "1")
	payoutHold := testutil.NewOutboundReservation(account, payout, models.WithdrawalReservationPurposePrincipal, "1",
		testutil.ClaimOutboundWithdrawal(t, f.DB, payout.ID, owner), owner)
	if err := f.DB.Omit(clause.Associations).Create(&payoutHold).Error; err != nil {
		t.Fatalf("control: a payout's principal hold of the same account: %v", err)
	}
}

// No payout.* event names an internal move, whatever its status; a payout still announces each.
func TestAnInternalMoveAnnouncesNothing(t *testing.T) {
	t.Parallel()
	f := testutil.SeedKindFixture(t)
	topUp, sweep, err := f.InsertPair(f.Wallet, f.Address)
	if err != nil {
		t.Fatal(err)
	}
	payout := f.MustInsert(t, f.Payout())
	f.Fail(t, topUp, sweep, payout)
	events := func(id uuid.UUID) int64 {
		var count int64
		if err := f.DB.Raw(`SELECT count(*) FROM outbox_events WHERE aggregate_id = ?`, id.String()).
			Scan(&count).Error; err != nil {
			t.Fatal(err)
		}
		return count
	}
	if topUps, sweeps := events(topUp), events(sweep); topUps != 0 || sweeps != 0 {
		t.Fatalf("the top-up wrote %d events and the sweep %d, want none", topUps, sweeps)
	}
	if got := events(payout); got != 2 {
		t.Fatalf("control: the payout wrote %d events, want queued and failed", got)
	}
}

// A sweep needs its asset's policy row enabled and a payout its asset paid out; neither needs the other's.
func TestASweepAsksTheSweepSwitchAndAPayoutTheWithdrawSwitch(t *testing.T) {
	t.Parallel()
	f := testutil.SeedKindFixture(t)
	setState := func(withdraw, sweep bool) {
		testutil.MustExec(t, f.DB, `UPDATE chain_assets SET withdraw_enabled = ?,
			updated_at = clock_timestamp() WHERE id = ?`, withdraw, f.Network.TokenAssetID)
		testutil.MustExec(t, f.DB, `UPDATE chain_sweep_policies SET enabled = ? WHERE chain_asset_id = ?`,
			sweep, f.Network.TokenAssetID)
	}
	setState(false, true)
	f.MustInsert(t, f.Sweep())
	_, err := f.Insert(f.DB, f.Payout())
	testutil.RequireRefusal(t, err, "23514", "withdrawal asset is not active for withdrawals", "a payout of an asset "+
		"not paid out")

	setState(true, false)
	other, address := f.NewWallet(t, "kind-unswept-customer")
	_, err = f.Insert(f.DB, f.SweepFrom(other, address))
	testutil.RequireRefusal(t, err, "23514", "withdrawal asset is not active for withdrawals", "a sweep of an asset "+
		"not swept")
	f.MustInsert(t, f.Payout())

	// A quarantine keeps the person's row and admits no sweep.
	setState(false, true)
	testutil.MustExec(t, f.DB, `UPDATE chain_assets SET state = 'quarantined', reason_code = 'test_quarantine',
		deposit_enabled = false, updated_at = clock_timestamp() WHERE id = ?`, f.Network.TokenAssetID)
	_, err = f.Insert(f.DB, f.SweepFrom(other, address))
	testutil.RequireRefusal(t, err, "23514", "withdrawal asset is not active for withdrawals", "a sweep of a "+
		"quarantined asset")
	var kept int64
	if err := f.DB.Raw(`SELECT count(*) FROM chain_sweep_policies WHERE chain_asset_id = ? AND enabled`,
		f.Network.TokenAssetID).Scan(&kept).Error; err != nil || kept != 1 {
		t.Fatalf("a quarantine left %d enabled rows (%v), want the person's row kept", kept, err)
	}
}

// A signing sweep holds its deposit address's lane, a signing payout the treasury's.
func TestASigningSweepHoldsItsOwnAddressLane(t *testing.T) {
	t.Parallel()
	f := testutil.SeedKindFixture(t)
	sweep := f.MustInsert(t, f.Sweep())
	payout := testutil.CreateOutboundWithdrawal(t, f.DB, f.Network, f.Network.TokenAssetID, "1")
	testutil.ClaimOutboundWithdrawal(t, f.DB, sweep, "lane-test")
	testutil.ClaimOutboundWithdrawal(t, f.DB, payout.ID, "lane-test")
	lane := func(id uuid.UUID) string {
		var addresses string
		if err := f.DB.Raw(`SELECT COALESCE(string_agg(address, ','), '') FROM active_address_lanes
			WHERE owner_kind = 'withdrawal' AND owner_id = ?`, id).Scan(&addresses).Error; err != nil {
			t.Fatal(err)
		}
		return addresses
	}
	if got := lane(sweep); got != strings.ToLower(f.Address) {
		t.Fatalf("the signing sweep holds lane %q, want its deposit address %q", got, strings.ToLower(f.Address))
	}
	if got := lane(payout.ID); got != f.Treasury {
		t.Fatalf("control: the signing payout holds lane %q, want the treasury %q", got, f.Treasury)
	}
}

// The planner's verdicts are the runtime's to write, replace and erase, and name only known answers.
func TestTheRuntimeKeepsASweepVerdict(t *testing.T) {
	t.Parallel()
	f := testutil.SeedKindFixture(t)
	testutil.WithPostgresRole(t, f.DB, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		for _, verdict := range []string{"below_threshold", "zero_balance"} {
			if err := runtime.Exec(`
				INSERT INTO sweep_verdicts (deposit_wallet_id, chain_asset_id, verdict) VALUES (?, ?, ?)
				ON CONFLICT (deposit_wallet_id, chain_asset_id)
				DO UPDATE SET verdict = excluded.verdict, decided_at = clock_timestamp()`,
				f.Wallet, f.Network.TokenAssetID, verdict).Error; err != nil {
				t.Fatalf("record %s as the runtime: %v", verdict, err)
			}
		}
		var verdict string
		if err := runtime.Raw(`SELECT verdict FROM sweep_verdicts WHERE deposit_wallet_id = ?`, f.Wallet).
			Scan(&verdict).Error; err != nil || verdict != "zero_balance" {
			t.Fatalf("the verdict reads %q (%v), want the replaced zero_balance", verdict, err)
		}
		testutil.RequireRefusal(t, runtime.Exec(`UPDATE sweep_verdicts SET verdict = 'swept' WHERE deposit_wallet_id = ?`,
			f.Wallet).Error, "23514", "ck_sweep_verdicts_verdict", "an unknown verdict")
		if erased := runtime.Exec(`DELETE FROM sweep_verdicts WHERE deposit_wallet_id = ?`, f.Wallet); erased.Error != nil ||
			erased.RowsAffected != 1 {
			t.Fatalf("erase the verdict as the runtime: %d rows, %v", erased.RowsAffected, erased.Error)
		}
	})
}

// The payout allocator's lookup and the nonce state's foreign key each hold the allocation's address, so the
// cross-family guard the sweep rebuild dropped took no identity check with it.
func TestAPayoutAllocatesOnlyFromItsOwnAddresssNonceState(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	const owner = "nonce-identity-test"
	withdrawal := testutil.CreateOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "1")
	fence := testutil.ClaimOutboundWithdrawal(t, db, withdrawal.ID, owner)
	state := testutil.EVMAccountNonceState{
		ID: uuid.New(), BlockchainID: fixture.BlockchainID, Address: "0x" + strings.Repeat("aa", 20),
		NextNonce: testutil.MustParseExactAmount("7"),
	}
	if err := db.Omit(clause.Associations).Create(&state).Error; err != nil {
		t.Fatal(err)
	}
	allocation := func(address string) *testutil.EVMNonceAllocation {
		return &testutil.EVMNonceAllocation{
			ID: uuid.New(), NonceStateID: state.ID, BlockchainID: fixture.BlockchainID, Address: address,
			WithdrawalID: withdrawal.ID, Generation: 1, Nonce: testutil.MustParseExactAmount("0"),
			AllocationFencingToken: 1, WithdrawalFencingToken: fence, AllocatedBy: owner,
			Status: testutil.EVMNonceAllocationStatusAllocated,
		}
	}
	// The code alone: the allocator's lookup and the state's foreign key each hold the identity.
	refusal := testutil.RequireRefusal(t, db.Omit(clause.Associations).Create(allocation("0x"+strings.Repeat("bb", 20))).Error,
		"23503", "", "another address's nonce state")
	if refusal.ConstraintName != "fk_evm_nonce_allocations_state" &&
		!strings.Contains(refusal.Message, "EVM nonce state identity does not match allocation") {
		t.Fatalf("another address's nonce state was refused for another reason: %+v", refusal)
	}
	if err := db.Omit(clause.Associations).Create(allocation(state.Address)).Error; err != nil {
		t.Fatalf("control: the state's own address: %v", err)
	}
}
