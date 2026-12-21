package evmoutbound

import (
	"errors"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A queued payout or gas top-up of asset, holding nothing and due now. Written with the guards off.
func queuedMove(t *testing.T, db *gorm.DB, asset uuid.UUID, kind, amount string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	var external *string
	if kind == "payout" {
		external = new(id.String())
	}
	testutil.WithTriggersDisabled(t, db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, kind, amount, destination_type,
				destination_address, fee_policy, status, next_attempt_at, requested_by, external_id, created_at,
				updated_at)
			SELECT ?, asset.blockchain_id, asset.id, ?, ?::numeric, 'address', ?, 'normal', 'queued',
			       clock_timestamp(), 'evm-headroom-test', ?, clock_timestamp(), clock_timestamp()
			  FROM chain_assets AS asset WHERE asset.id = ?`, id, kind, amount, storeDestination, external, asset)
	})
	return id
}

// Brings the asset's posted ledger balance to exactly amount, as an operator adjustment would.
func setLedger(t *testing.T, db *gorm.DB, asset uuid.UUID, amount string) {
	t.Helper()
	audit := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at,
			created_at)
		SELECT ?, 'system', 'evm-headroom-test', 'evm.balance.adjust', 'ledger_account', id::text, '{}'::jsonb, now(),
		       now()
		  FROM ledger_accounts WHERE chain_asset_id = ?`, audit, asset)
	testutil.MustExec(t, db, `
		INSERT INTO ledger_postings (id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount, role,
			source_type, audit_event_id, created_by, effective_at, created_at)
		SELECT gen_random_uuid(), account.id, account.blockchain_id, account.chain_asset_id, 'debit',
		       posted.total - ?::numeric, 'adjustment', 'operator_adjustment', ?, 'evm-headroom-test', now(), now()
		  FROM ledger_accounts AS account
		 CROSS JOIN LATERAL (
		       SELECT sum(CASE WHEN direction = 'credit' THEN amount ELSE -amount END) AS total
		         FROM ledger_postings WHERE ledger_account_id = account.id) AS posted
		 WHERE account.chain_asset_id = ?`, amount, audit, asset)
}

// The queued moves of the assets the gate holds back with this reading, and those their headroom names.
func heldBackAndNamed(t *testing.T, db *gorm.DB, reading treasuryReading) (gate, named []string) {
	t.Helper()
	_, assets := reading.ids()
	if err := db.Raw(`
		SELECT candidate.id::text FROM withdrawals AS candidate
		 WHERE candidate.status = 'queued' AND candidate.kind <> 'sweep' AND candidate.chain_asset_id IN ?
		   AND `+treasuryHeldBack(reading)+` ORDER BY 1`, assets).Scan(&gate).Error; err != nil {
		t.Fatalf("read what the gate holds back: %v", err)
	}
	return gate, namedOf(t, db, assets)
}

func namedOf(t *testing.T, db *gorm.DB, assets []uuid.UUID) []string {
	t.Helper()
	var named []string
	if err := db.Raw(`SELECT w.id::text FROM withdrawals AS w
		 WHERE w.status = 'queued' AND w.chain_asset_id IN ? AND `+sqlfrag.TreasuryShort("w")+` ORDER BY 1`,
		assets).Scan(&named).Error; err != nil {
		t.Fatalf("read what the headroom names: %v", err)
	}
	return named
}

func wei(t *testing.T, value string) *big.Int {
	t.Helper()
	parsed, ok := new(big.Int).SetString(value, 10)
	if !ok {
		t.Fatalf("not wei: %s", value)
	}
	return parsed
}

// For every queued payout or gas top-up that holds nothing, of an asset the reading saw, on either network: the gate
// holds it back exactly when its asset's headroom names it, one wei either side of every bound of 19 significant
// digits, with the ledger's holds in flight. Readings follow one another on the same rows, as a lane's cycles do.
func TestTheEVMHeadroomNamesExactlyThePayoutsTheGateHoldsBack(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	other := seedPreparationNetwork(t, fixture.db, "11155111")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	fundPreparationAccount(t, fixture, fixture.tokenAssetID, "1000")
	fundPreparationAccount(t, other, other.nativeAssetID, "2")
	// The ledger's holds: 6 wei on the coin, 0.000002 of the token.
	copiesOf(t, fixture.db, createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1"), 1,
		"0.000000000000000003")
	copiesOf(t, fixture.db, createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1"), 1, "0.000001")
	for _, amount := range []string{"0.000000000000000001", "3.023456789012345677", "3.023456789012345678",
		"3.023456789012345679", "4.999999999999999992", "4.999999999999999993", "4.999999999999999994"} {
		queuedMove(t, fixture.db, fixture.nativeAssetID, "payout", amount)
	}
	for _, amount := range []string{"0.000001", "99.999999", "100", "100.000001", "999.999997", "999.999998",
		"999.999999"} {
		queuedMove(t, fixture.db, fixture.tokenAssetID, "payout", amount)
	}
	for _, amount := range []string{"0.399999999999999999", "0.4", "0.400000000000000001", "1.999999999999999998",
		"1.999999999999999999", "2"} {
		queuedMove(t, fixture.db, other.nativeAssetID, "payout", amount)
	}
	topUp := queuedMove(t, fixture.db, fixture.nativeAssetID, "gas_top_up", "3.023456789012345679")

	read := func(native, tokens, otherNative string, tokenRead bool) treasuryReading {
		fee := big.NewInt(feeCeilingWei)
		reading := treasuryReading{
			fixture.nativeAssetID: {blockchainID: fixture.blockchainID, atomic: wei(t, native), maximumFee: fee},
			other.nativeAssetID:   {blockchainID: other.blockchainID, atomic: wei(t, otherNative), maximumFee: fee},
		}
		if tokenRead {
			reading[fixture.tokenAssetID] = treasuryBalance{blockchainID: fixture.blockchainID,
				atomic: wei(t, tokens), maximumFee: fee}
		}
		return reading
	}
	compare := func(name string, reading treasuryReading, wantHeld bool) []string {
		t.Helper()
		if err := fixture.store.recordTreasuryHeadroom(t.Context(), reading); err != nil {
			t.Fatalf("%s: record: %v", name, err)
		}
		gate, named := heldBackAndNamed(t, fixture.db, reading)
		if !slices.Equal(gate, named) {
			t.Fatalf("%s: the gate holds back %v, the headroom names %v", name, gate, named)
		}
		if wantHeld != (len(gate) > 0) {
			t.Fatalf("%s: the gate holds back %d, want some: %v", name, len(gate), wantHeld)
		}
		return named
	}
	both := read("3123456789012345678", "100000000", "500000000000000000", true)
	if named := compare("both funded", both, true); !slices.Contains(named, topUp.String()) {
		t.Fatalf("a gas top-up above what the treasury funds is not named: %v", named)
	}
	compare("token empty", read("3123456789012345678", "0", "500000000000000000", true), true)
	tokenEmpty := namedOf(t, fixture.db, []uuid.UUID{fixture.tokenAssetID})
	compare("token unread", read("3123456789012345678", "0", "500000000000000000", false), true)
	if got := namedOf(t, fixture.db, []uuid.UUID{fixture.tokenAssetID}); len(got) == 0 ||
		!slices.Equal(got, tokenEmpty) {
		t.Fatalf("the unread token names %v, want its last reading's %v", got, tokenEmpty)
	}
	compare("gas short", read("50000000000000000", "100000000", "50000000000000000", true), true)
	compare("gas exactly one fee", read("100000000000000000", "100000000", "100000000000000000", true), true)
	compare("gas one wei short", read("99999999999999999", "100000000", "99999999999999999", true), true)
	compare("plenty", read("1000000000000000000000", "1000000000000", "1000000000000000000000", true), false)
	// The ledger covers its one wei past the holds, then one wei less: a token is covered only beside its fee.
	setLedger(t, fixture.db, fixture.nativeAssetID, "0.000000000000000007")
	compare("coin ledger exactly one wei past its holds", both, true)
	setLedger(t, fixture.db, fixture.nativeAssetID, "0.000000000000000006")
	compare("coin ledger one wei short", both, true)
}

// A cycle behind payouts the treasury cannot fund writes one row per read asset and no payout; its rows name them all.
func TestTheEVMHeadroomRecordWritesNoPayoutWhateverTheQueue(t *testing.T) {
	t.Parallel()
	const small, large = 20, 220
	fixture := seedPreparationFixture(t)
	template := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "1000")
	copiesOf(t, fixture.db, template, small-1, "")
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000), native: big.NewInt(oneEther / 2)}
	cycle := func(queued int) {
		_ = fixture.db.Transaction(func(tx *gorm.DB) error {
			store, err := NewStore(tx)
			if err != nil {
				t.Fatal(err)
			}
			var before, updated int64
			counts := `SELECT COALESCE(sum(n_tup_upd), 0) FROM pg_stat_xact_user_tables WHERE relname = 'withdrawals'`
			if err := tx.Raw(counts).Row().Scan(&before); err != nil {
				t.Fatal(err)
			}
			worker, err := newWorker(store, "evm-headroom-test", 2*time.Minute, time.Second, map[uuid.UUID]Network{
				fixture.blockchainID: {Provider: preparationProviderID, Node: node,
					Signer: testWallet(t, strings.Repeat("1", 64)), Policy: testOutboundPolicy()}})
			if err != nil {
				t.Fatal(err)
			}
			if err := worker.ProcessNext(t.Context()); err != nil {
				t.Fatalf("a cycle behind %d payouts: %v", queued, err)
			}
			if err := tx.Raw(counts).Row().Scan(&updated); err != nil {
				t.Fatal(err)
			}
			var rows, named int
			if err := tx.Raw(`SELECT count(*) FROM treasury_payout_headroom`).Scan(&rows).Error; err != nil {
				t.Fatal(err)
			}
			if err := tx.Raw(`SELECT count(*) FROM withdrawals AS w WHERE w.status = 'queued' AND ` +
				sqlfrag.TreasuryShort("w")).Scan(&named).Error; err != nil {
				t.Fatal(err)
			}
			if updated != before || rows != 1 || named != queued {
				t.Fatalf("behind %d payouts the cycle updated %d payouts and wrote %d rows naming %d, want 0, 1 and "+
					"all", queued, updated-before, rows, named)
			}
			return errors.New("rolled back")
		})
	}
	cycle(small)
	copiesOf(t, fixture.db, template, large-small, "")
	cycle(large)
}

// A record the database refuses is the cycle's error, never its claim's: a payout the treasury can fund still goes out.
func TestAnEVMPayoutGoesOutWhenItsTreasuryReadingCannotBeRecorded(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	payout := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "0.5")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	testutil.MustExec(t, fixture.db, `REVOKE INSERT, UPDATE ON treasury_payout_headroom FROM fiatless_runtime`)
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000), native: big.NewInt(oneEther)}
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
		testutil.RequireRefusal(t, worker.ProcessNext(t.Context()), "42501", "treasury_payout_headroom",
			"a cycle whose record the database refused")
	})
	if state := payoutState(t, fixture, payout); !strings.HasPrefix(state, "broadcast/1/") {
		t.Fatalf("the payout the treasury can fund is %s, want broadcast", state)
	}
}

// The headroom only names waits: a row saying the treasury funds everything, which the lane cannot restate, releases
// nothing the node's reading holds back.
func TestAnEVMHeadroomRowNeverReleasesAPayout(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	payout := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "2.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	testutil.MustExec(t, fixture.db, `INSERT INTO treasury_payout_headroom (blockchain_id, chain_asset_id, fundable, covered)
		VALUES (?, ?, 1000000, 1000000)`, fixture.blockchainID, fixture.nativeAssetID)
	testutil.MustExec(t, fixture.db, `REVOKE INSERT, UPDATE ON treasury_payout_headroom FROM fiatless_runtime`)
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000), native: big.NewInt(oneEther)}
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
		testutil.RequireRefusal(t, worker.ProcessNext(t.Context()), "42501", "treasury_payout_headroom",
			"a cycle whose record the database refused")
	})
	if state := payoutState(t, fixture, payout); state != "queued/0/-/0/0" {
		t.Fatalf("beside a headroom row funding everything the payout is %s, want queued/0/-/0/0", state)
	}
}

// A payout the treasury cannot fund is named in the cycle that sends a smaller one, and the cycle after a refill ends
// the name before its own claim.
func TestAnEVMShortageIsNamedWhileSmallerPayoutsGoOutAndARefillEndsItTheNextCycle(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	small := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "0.5")
	large := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "2.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000), native: big.NewInt(oneEther)}
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
		cycle(t, worker, 1)
		if !strings.HasPrefix(payoutState(t, fixture, small), "broadcast/1/") {
			t.Fatalf("the payout the treasury can fund is %s, want broadcast", payoutState(t, fixture, small))
		}
		if reason := apiWaitingReason(t, fixture.db, fixture.blockchainID, large); reason != "treasury_underfunded" {
			t.Fatalf("beside a payout going out, the 2 ether one waits for %q, want treasury_underfunded", reason)
		}
		// The treasury sends one transaction at a time: the next cycle records and waits for the first.
		node.native = big.NewInt(9 * oneEther)
		cycle(t, worker, 1)
		if waitState(t, fixture, large) != "queued/0/-/0/0" {
			t.Fatalf("after a refill the 2 ether payout is %s, want unnamed", waitState(t, fixture, large))
		}
	})
}
