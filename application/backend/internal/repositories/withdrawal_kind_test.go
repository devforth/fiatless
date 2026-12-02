package repositories_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"fiatless/internal/models"
	"fiatless/internal/testutil"
)

// An EVM network with a bound treasury, both assets sweepable, and an active deposit wallet.
type kindFixture struct {
	db       *gorm.DB
	network  outboundAssetFixture
	treasury string
	wallet   uuid.UUID
	address  string
}

func seedKindFixture(t *testing.T) kindFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	network := seedOutboundAssetFixture(t, db)
	testutil.MustExec(t, db, `
		INSERT INTO chain_sweep_policies (chain_asset_id, blockchain_id, minimum_sweep_amount, created_by, change_reason)
		SELECT chain_asset_id, blockchain_id, 1, 'kind-test', 'test' FROM chain_asset_states WHERE blockchain_id = ?`,
		network.BlockchainID)
	treasury := "0x" + strings.Repeat("7a", 20)
	testutil.MustExec(t, db, `
		INSERT INTO chain_signer_bindings (blockchain_id, signer_profile, derivation_scheme, coin_type, main_address,
		       main_derivation_path, activated_at, created_by, change_reason)
		VALUES (?, 'evm-local', 'bip44', 60, ?, 'm/44''/60''/0''/0/0', now(), 'kind-test', 'test')`,
		network.BlockchainID, treasury)
	f := kindFixture{db: db, network: network, treasury: treasury}
	f.wallet, f.address = f.newWallet(t, "kind-customer")
	return f
}

func (f kindFixture) newWallet(t *testing.T, externalID string) (uuid.UUID, string) {
	t.Helper()
	wallet := testutil.SeedDepositWallet(t, f.db, f.network.BlockchainID, externalID, f.network.TokenAssetID)
	var address string
	if err := f.db.Raw(`SELECT address FROM deposit_wallets WHERE id = ?`, wallet).Scan(&address).Error; err != nil ||
		address == "" {
		t.Fatalf("read the deposit address: %q %v", address, err)
	}
	return wallet, address
}

// One withdrawals row; a nil column stays NULL.
type internalMove struct {
	kind        string
	asset       uuid.UUID
	destination string
	wallet      *uuid.UUID
	source      *string
	maxFee      *string
	after       *uuid.UUID
	externalID  *string
}

func (f kindFixture) sweepFrom(wallet uuid.UUID, address string) internalMove {
	maxFee := "21000000000000"
	return internalMove{kind: "sweep", asset: f.network.TokenAssetID, destination: f.treasury,
		wallet: &wallet, source: &address, maxFee: &maxFee}
}

func (f kindFixture) sweep() internalMove { return f.sweepFrom(f.wallet, f.address) }

func (f kindFixture) topUpTo(address string) internalMove {
	return internalMove{kind: "gas_top_up", asset: f.network.NativeAssetID, destination: address}
}

func (f kindFixture) payout() internalMove {
	reference := "order-" + uuid.NewString()
	return internalMove{kind: "payout", asset: f.network.TokenAssetID,
		destination: "0x" + strings.Repeat("11", 20), externalID: &reference}
}

func (f kindFixture) insert(db *gorm.DB, move internalMove) (uuid.UUID, error) {
	id := uuid.New()
	return id, db.Exec(`
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, allowlist_revision, kind, source_wallet_id, source_address,
			max_fee_atomic, after_withdrawal_id, external_id, amount, raw_amount, destination_type,
			destination_address, fee_policy, status, next_attempt_at, requested_by)
		VALUES (?, ?, ?, 1, ?, ?, ?, ?::numeric, ?, ?, 1, '1', 'address', ?, 'normal', 'queued', now(), 'kind-test')`,
		id, f.network.BlockchainID, move.asset, move.kind, move.wallet, move.source, move.maxFee, move.after,
		move.externalID, move.destination).Error
}

func (f kindFixture) mustInsert(t *testing.T, move internalMove) uuid.UUID {
	t.Helper()
	id, err := f.insert(f.db, move)
	if err != nil {
		t.Fatalf("insert a %s: %v", move.kind, err)
	}
	return id
}

// A gas top-up and the token sweep that waits on it, in one transaction, as the planner writes them.
func (f kindFixture) insertPair(wallet uuid.UUID, address string) (topUp, sweep uuid.UUID, err error) {
	err = f.db.Transaction(func(tx *gorm.DB) error {
		var inserted error
		if topUp, inserted = f.insert(tx, f.topUpTo(address)); inserted != nil {
			return inserted
		}
		move := f.sweepFrom(wallet, address)
		move.after = &topUp
		sweep, inserted = f.insert(tx, move)
		return inserted
	})
	return topUp, sweep, err
}

func (f kindFixture) fail(t *testing.T, ids ...uuid.UUID) {
	t.Helper()
	testutil.MustExec(t, f.db, `
		UPDATE withdrawals SET status = 'failed', failure_code = 'sweep_stale', failure_message = 'kind test',
		       failure_retryable = false, next_attempt_at = NULL, completed_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id IN ?`, ids)
}

var errRolledBack = errors.New("rolled back")

// The row alone, without the commit-time check that a gas top-up's sweep follows it, then rolled back.
func (f kindFixture) insertAlone(t *testing.T, move internalMove) error {
	t.Helper()
	var inserted error
	err := f.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`ALTER TABLE withdrawals DISABLE TRIGGER withdrawals_gas_top_up_sweep_guard`).Error; err != nil {
			return err
		}
		_, inserted = f.insert(tx, move)
		return errRolledBack
	})
	if !errors.Is(err, errRolledBack) {
		t.Fatalf("insert alone: %v", err)
	}
	return inserted
}

// The row with every user trigger off, so only the table's own constraints answer.
func (f kindFixture) insertUnguarded(t *testing.T, move internalMove) error {
	t.Helper()
	var inserted error
	err := f.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`ALTER TABLE withdrawals DISABLE TRIGGER USER`).Error; err != nil {
			return err
		}
		_, inserted = f.insert(tx, move)
		return errRolledBack
	})
	if !errors.Is(err, errRolledBack) {
		t.Fatalf("insert without the guards: %v", err)
	}
	return inserted
}

// Every kind names each of its columns IS NULL or IS NOT NULL: a CHECK passes on NULL.
func TestAWithdrawalsKindDecidesItsColumns(t *testing.T) {
	t.Parallel()
	f := seedKindFixture(t)
	payout := f.mustInsert(t, f.payout())
	reference, address, maxFee := "order-1", f.address, "1"
	for name, move := range map[string]func() internalMove{
		"a sweep without its wallet": func() internalMove { move := f.sweep(); move.wallet = nil; return move },
		"a sweep without its address": func() internalMove {
			move := f.sweep()
			move.source = nil
			return move
		},
		"a sweep without its fee cap": func() internalMove { move := f.sweep(); move.maxFee = nil; return move },
		"a sweep with a merchant's reference": func() internalMove {
			move := f.sweep()
			move.externalID = &reference
			return move
		},
		"a payout from a deposit address": func() internalMove {
			move := f.payout()
			move.source = &address
			return move
		},
		"a payout with a fee cap":     func() internalMove { move := f.payout(); move.maxFee = &maxFee; return move },
		"a payout waiting on another": func() internalMove { move := f.payout(); move.after = &payout; return move },
		"a gas top-up with a merchant's reference": func() internalMove {
			move := f.topUpTo(f.address)
			move.externalID = &reference
			return move
		},
		"a gas top-up waiting on another": func() internalMove {
			move := f.topUpTo(f.address)
			move.after = &payout
			return move
		},
		"a gas top-up from a deposit wallet": func() internalMove {
			move := f.topUpTo(f.address)
			move.wallet = &f.wallet
			return move
		},
	} {
		t.Run(name, func(t *testing.T) {
			testutil.RequireRefusal(t, f.insertUnguarded(t, move()), "23514", "ck_withdrawals_kind_shape", name)
		})
	}
	if err := f.insertUnguarded(t, f.sweep()); err != nil {
		t.Fatalf("control: a whole sweep was refused: %v", err)
	}
}

// A sweep leaves an active deposit wallet for the bound treasury; a gas top-up sends native to a deposit wallet.
func TestAnInternalMoveRunsOnlyBetweenTheTreasuryAndADepositWallet(t *testing.T) {
	t.Parallel()
	f := seedKindFixture(t)
	payout := f.mustInsert(t, f.payout())
	otherWallet, otherAddress := f.newWallet(t, "kind-other-customer")
	otherTopUp, _, err := f.insertPair(otherWallet, otherAddress)
	if err != nil {
		t.Fatalf("control: the other customer's pair: %v", err)
	}
	_, idleAddress := f.newWallet(t, "kind-idle-customer")
	nobody, unknownWallet := "0x"+strings.Repeat("22", 20), uuid.New()
	for _, test := range []struct {
		name, refusal string
		move          func() internalMove
	}{
		{"a sweep naming another wallet's address", "sweep_leaves_an_active_deposit_wallet", func() internalMove {
			move := f.sweep()
			move.source = &idleAddress
			return move
		}},
		{"a sweep from no wallet of ours", "sweep_leaves_an_active_deposit_wallet", func() internalMove {
			move := f.sweep()
			move.wallet = &unknownWallet
			return move
		}},
		{"a sweep to anyone but the treasury", "sweep_pays_the_treasury", func() internalMove {
			move := f.sweep()
			move.destination = nobody
			return move
		}},
		{"a sweep waiting on a payout", "sweep_waits_on_its_own_gas_top_up", func() internalMove {
			move := f.sweep()
			move.after = &payout
			return move
		}},
		{"a sweep waiting on another address's top-up", "sweep_waits_on_its_own_gas_top_up", func() internalMove {
			move := f.sweep()
			move.after = &otherTopUp
			return move
		}},
		{"a gas top-up of a token", "gas_top_up_is_native", func() internalMove {
			move := f.topUpTo(f.address)
			move.asset = f.network.TokenAssetID
			return move
		}},
		{"a gas top-up to no deposit wallet", "gas_top_up_reaches_a_deposit_wallet", func() internalMove {
			return f.topUpTo(nobody)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			testutil.RequireRefusal(t, f.insertAlone(t, test.move()), "23514", test.refusal, test.name)
		})
	}
	if _, _, err := f.insertPair(f.wallet, f.address); err != nil {
		t.Fatalf("control: a top-up and the sweep behind it: %v", err)
	}
}

// One live sweep per deposit address (two would spend one balance) and one live gas top-up (two would pay one gap).
func TestADepositAddressHasOneLiveSweepAndOneLiveGasTopUp(t *testing.T) {
	t.Parallel()
	f := seedKindFixture(t)
	topUp, sweep, err := f.insertPair(f.wallet, f.address)
	if err != nil {
		t.Fatalf("the first pair: %v", err)
	}
	_, err = f.insert(f.db, f.sweep())
	testutil.RequireRefusal(t, err, "23505", "uq_withdrawals_live_sweep_source", "a second live sweep")
	testutil.RequireRefusal(t, f.insertAlone(t, f.topUpTo(f.address)), "23505", "uq_withdrawals_live_gas_top_up",
		"a second live gas top-up")

	f.fail(t, topUp, sweep)
	if _, _, err := f.insertPair(f.wallet, f.address); err != nil {
		t.Fatalf("a new pair once the first ended: %v", err)
	}
}

// Alone a gas top-up sends gas that nothing spends: it commits only with the sweep that waits on it.
func TestAGasTopUpCommitsOnlyWithTheSweepThatWaitsOnIt(t *testing.T) {
	t.Parallel()
	f := seedKindFixture(t)
	// Another address's sweep is no sweep of this top-up's.
	other, address := f.newWallet(t, "kind-other-sweep")
	f.mustInsert(t, f.sweepFrom(other, address))
	err := f.db.Transaction(func(tx *gorm.DB) error {
		_, err := f.insert(tx, f.topUpTo(f.address))
		return err
	})
	testutil.RequireRefusal(t, err, "23514", "gas_top_up_commits_with_its_sweep", "a lone gas top-up")
	var topUps int64
	if err := f.db.Raw(`SELECT count(*) FROM withdrawals WHERE kind = 'gas_top_up'`).Scan(&topUps).Error; err != nil ||
		topUps != 0 {
		t.Fatalf("%d gas top-ups committed (%v), want none", topUps, err)
	}
	if _, _, err := f.insertPair(f.wallet, f.address); err != nil {
		t.Fatalf("control: the pair: %v", err)
	}
}

// What an internal move is and where it leaves from never change.
func TestAnInternalMovesKindAndSourceNeverChange(t *testing.T) {
	t.Parallel()
	f := seedKindFixture(t)
	topUp, sweep, err := f.insertPair(f.wallet, f.address)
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
		testutil.RequireRefusal(t, f.db.Exec(statement, sweep).Error, "55000",
			"withdrawal command identity is immutable", "a changed "+column)
	}
	testutil.RequireRefusal(t, f.db.Exec(`UPDATE withdrawals SET kind = 'payout' WHERE id = ?`, topUp).Error,
		"55000", "withdrawal command identity is immutable", "a top-up turned payout")
}

// A sweep's amount leaves a deposit address, not a ledger account: it never holds a principal.
func TestASweepHoldsNoPrincipal(t *testing.T) {
	t.Parallel()
	f := seedKindFixture(t)
	account := createOutboundAccount(t, f.db, f.network, f.network.TokenAssetID)
	creditOutboundAccount(t, f.db, account, testutil.MustParseExactAmount("5"))
	const owner = "kind-test-worker"
	sweep := f.mustInsert(t, f.sweep())
	fence := claimOutboundWithdrawal(t, f.db, sweep, owner)
	hold := newOutboundReservation(account, models.Withdrawal{ID: sweep}, models.WithdrawalReservationPurposePrincipal,
		"1", fence, owner)
	testutil.RequireRefusal(t, f.db.Omit(clause.Associations).Create(&hold).Error, "23514",
		"sweep_holds_no_principal", "a sweep's principal hold")

	payout := createOutboundWithdrawal(t, f.db, f.network, f.network.TokenAssetID, "1")
	payoutHold := newOutboundReservation(account, payout, models.WithdrawalReservationPurposePrincipal, "1",
		claimOutboundWithdrawal(t, f.db, payout.ID, owner), owner)
	if err := f.db.Omit(clause.Associations).Create(&payoutHold).Error; err != nil {
		t.Fatalf("control: a payout's principal hold of the same account: %v", err)
	}
}

// No payout.* event names an internal move, whatever its status; a payout still announces each.
func TestAnInternalMoveAnnouncesNothing(t *testing.T) {
	t.Parallel()
	f := seedKindFixture(t)
	topUp, sweep, err := f.insertPair(f.wallet, f.address)
	if err != nil {
		t.Fatal(err)
	}
	payout := f.mustInsert(t, f.payout())
	f.fail(t, topUp, sweep, payout)
	events := func(id uuid.UUID) int64 {
		var count int64
		if err := f.db.Raw(`SELECT count(*) FROM outbox_events WHERE aggregate_id = ?`, id.String()).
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

// A sweep needs its asset's policy row enabled (MONEY-1) and a payout its asset paid out; neither needs the other's.
func TestASweepAsksTheSweepSwitchAndAPayoutTheWithdrawSwitch(t *testing.T) {
	t.Parallel()
	f := seedKindFixture(t)
	setState := func(withdraw, sweep bool) {
		testutil.MustExec(t, f.db, `UPDATE chain_asset_states SET withdraw_enabled = ?,
			updated_at = clock_timestamp() WHERE chain_asset_id = ?`, withdraw, f.network.TokenAssetID)
		testutil.MustExec(t, f.db, `UPDATE chain_sweep_policies SET enabled = ? WHERE chain_asset_id = ?`,
			sweep, f.network.TokenAssetID)
	}
	setState(false, true)
	f.mustInsert(t, f.sweep())
	_, err := f.insert(f.db, f.payout())
	testutil.RequireRefusal(t, err, "23514", "withdrawal asset is not active for withdrawals", "a payout of an asset "+
		"not paid out")

	setState(true, false)
	other, address := f.newWallet(t, "kind-unswept-customer")
	_, err = f.insert(f.db, f.sweepFrom(other, address))
	testutil.RequireRefusal(t, err, "23514", "withdrawal asset is not active for withdrawals", "a sweep of an asset "+
		"not swept")
	f.mustInsert(t, f.payout())

	// A quarantine keeps the person's row and admits no sweep.
	setState(false, true)
	testutil.MustExec(t, f.db, `UPDATE chain_asset_states SET state = 'quarantined', reason_code = 'test_quarantine',
		deposit_enabled = false, updated_at = clock_timestamp() WHERE chain_asset_id = ?`, f.network.TokenAssetID)
	_, err = f.insert(f.db, f.sweepFrom(other, address))
	testutil.RequireRefusal(t, err, "23514", "withdrawal asset is not active for withdrawals", "a sweep of a "+
		"quarantined asset")
	var kept int64
	if err := f.db.Raw(`SELECT count(*) FROM chain_sweep_policies WHERE chain_asset_id = ? AND enabled`,
		f.network.TokenAssetID).Scan(&kept).Error; err != nil || kept != 1 {
		t.Fatalf("a quarantine left %d enabled rows (%v), want the person's row kept", kept, err)
	}
}

// A signing sweep holds its deposit address's lane, a signing payout the treasury's.
func TestASigningSweepHoldsItsOwnAddressLane(t *testing.T) {
	t.Parallel()
	f := seedKindFixture(t)
	sweep := f.mustInsert(t, f.sweep())
	payout := createOutboundWithdrawal(t, f.db, f.network, f.network.TokenAssetID, "1")
	claimOutboundWithdrawal(t, f.db, sweep, "lane-test")
	claimOutboundWithdrawal(t, f.db, payout.ID, "lane-test")
	lane := func(id uuid.UUID) string {
		var addresses string
		if err := f.db.Raw(`SELECT COALESCE(string_agg(address, ','), '') FROM active_evm_address_lanes
			WHERE owner_kind = 'withdrawal' AND owner_id = ?`, id).Scan(&addresses).Error; err != nil {
			t.Fatal(err)
		}
		return addresses
	}
	if got := lane(sweep); got != strings.ToLower(f.address) {
		t.Fatalf("the signing sweep holds lane %q, want its deposit address %q", got, strings.ToLower(f.address))
	}
	if got := lane(payout.ID); got != f.treasury {
		t.Fatalf("control: the signing payout holds lane %q, want the treasury %q", got, f.treasury)
	}
}

// The planner's verdicts are the runtime's to write, replace and erase, and name only known answers.
func TestTheRuntimeKeepsASweepVerdict(t *testing.T) {
	t.Parallel()
	f := seedKindFixture(t)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		for _, verdict := range []string{"below_threshold", "zero_balance"} {
			if err := runtime.Exec(`
				INSERT INTO sweep_verdicts (deposit_wallet_id, chain_asset_id, verdict) VALUES (?, ?, ?)
				ON CONFLICT (deposit_wallet_id, chain_asset_id)
				DO UPDATE SET verdict = excluded.verdict, decided_at = clock_timestamp()`,
				f.wallet, f.network.TokenAssetID, verdict).Error; err != nil {
				t.Fatalf("record %s as the runtime: %v", verdict, err)
			}
		}
		var verdict string
		if err := runtime.Raw(`SELECT verdict FROM sweep_verdicts WHERE deposit_wallet_id = ?`, f.wallet).
			Scan(&verdict).Error; err != nil || verdict != "zero_balance" {
			t.Fatalf("the verdict reads %q (%v), want the replaced zero_balance", verdict, err)
		}
		testutil.RequireRefusal(t, runtime.Exec(`UPDATE sweep_verdicts SET verdict = 'swept' WHERE deposit_wallet_id = ?`,
			f.wallet).Error, "23514", "sweep_verdicts_verdict_check", "an unknown verdict")
		if erased := runtime.Exec(`DELETE FROM sweep_verdicts WHERE deposit_wallet_id = ?`, f.wallet); erased.Error != nil ||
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
	fixture := seedOutboundAssetFixture(t, db)
	const owner = "nonce-identity-test"
	withdrawal := createOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "1")
	fence := claimOutboundWithdrawal(t, db, withdrawal.ID, owner)
	state := EVMAccountNonceState{
		ID: uuid.New(), BlockchainID: fixture.BlockchainID, Address: "0x" + strings.Repeat("aa", 20),
		NextNonce: testutil.MustParseExactAmount("7"),
	}
	if err := db.Omit(clause.Associations).Create(&state).Error; err != nil {
		t.Fatal(err)
	}
	allocation := func(address string) *EVMNonceAllocation {
		return &EVMNonceAllocation{
			ID: uuid.New(), NonceStateID: state.ID, BlockchainID: fixture.BlockchainID, Address: address,
			WithdrawalID: withdrawal.ID, Generation: 1, Nonce: testutil.MustParseExactAmount("0"),
			AllocationFencingToken: 1, WithdrawalFencingToken: fence, AllocatedBy: owner,
			Status: EVMNonceAllocationStatusAllocated,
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
