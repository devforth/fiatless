package confirmationworker

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func enableRequest(network, asset uuid.UUID) ops.EnableAssetRequest {
	return ops.EnableAssetRequest{ChainAssetID: asset, BlockchainID: network, Deposit: true, Withdraw: true,
		Operator: "operator:alice", Reason: "listing", VerificationSource: "explorer", SameCoinConfirmed: true}
}

// What the ledger holds of the asset: its postings in order, "amount direction".
func assetPostings(t *testing.T, db *gorm.DB, asset uuid.UUID) string {
	t.Helper()
	var posted string
	if err := db.Raw(`SELECT COALESCE(string_agg(trim_scale(amount)::text || ' ' || direction, ', ' ORDER BY direction, amount), '')
		FROM ledger_postings WHERE chain_asset_id = ?`, asset).Row().Scan(&posted); err != nil {
		t.Fatal(err)
	}
	return posted
}

// The transaction's one transaction.confirmed names want, and nothing else was announced about it.
func requireAnnouncedOnce(t *testing.T, db *gorm.DB, transactionID uuid.UUID, want ...namedCredit) {
	t.Helper()
	events := transactionEvents(t, lateLinkFixture{db: db, transactionID: transactionID}, "")
	if len(events) != 1 || events[0].Type != "transaction.confirmed" || !reflect.DeepEqual(events[0].Credits, want) {
		t.Fatalf("the merchant was told %+v, want one transaction.confirmed naming %+v", events, want)
	}
}

// A token paid between its listing and its enable: nothing is credited or announced before the enable, and each
// payment once after it, however often the worker runs again.
func TestATokenPaidBeforeItsEnableIsCreditedAndAnnouncedOnce(t *testing.T) {
	t.Parallel()
	for name, reference := range map[string]string{"ethereum": "11155111", "bsc": "97"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := seedEVMArrivalsOn(t, reference)
			f.admit(t, f.second)
			payment := f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
				erc20TransferLog(5, f.secondContract, f.stranger, f.customerA, 6_000_000)}, nil)
			paid := f.confirmPayment(t, payment)
			if posted, told := assetPostings(t, f.db, f.second), transactionEvents(t,
				lateLinkFixture{db: f.db, transactionID: paid}, ""); posted != "" || len(told) != 0 {
				t.Fatalf("a token not enabled yet posted %q and told %+v, want nothing", posted, told)
			}
			f.enable(t, f.second)
			for range 2 {
				f.drain(t, payment.Block)
			}
			if posted := assetPostings(t, f.db, f.second); posted != "6 credit" {
				t.Fatalf("after the enable the ledger holds %q, want the 6 once", posted)
			}
			requireAnnouncedOnce(t, f.db, paid, namedCredit{WalletID: f.depositA.String(), ExternalID: "customer-a1",
				AssetID: f.second.String(), Amount: "6"})
		})
	}
	t.Run("tron", func(t *testing.T) {
		t.Parallel()
		f := seedTronArrivals(t)
		network := evmArrivals{db: f.db, blockchainID: f.blockchainID}
		network.admit(t, f.token)
		paid := f.confirm(t, 100, f.stranger, f.tokenTransfer(f.strangerTopic, f.topics["t2"], 7_500_000))
		if posted := assetPostings(t, f.db, f.token); posted != "" {
			t.Fatalf("a token not enabled yet posted %q, want nothing", posted)
		}
		network.enable(t, f.token)
		for range 2 {
			f.drain(t, 100)
		}
		if posted := assetPostings(t, f.db, f.token); posted != "7.5 credit" {
			t.Fatalf("after the enable the ledger holds %q, want the 7.5 once", posted)
		}
		requireAnnouncedOnce(t, f.db, paid, namedCredit{WalletID: f.customers["t2"].String(), ExternalID: "customer-t2",
			AssetID: f.token.String(), Amount: "7.5"})
	})
}

// A payment to 1,501 customers written while EnableAsset holds its transaction open, and an EnableAsset that starts
// while the payment's write is open: whichever commits first, every customer is credited once.
func TestAPaymentWrittenBesideItsTokensEnableIsCreditedOnce(t *testing.T) {
	t.Parallel()
	for _, first := range []string{"the enable", "the payment"} {
		t.Run(first+" commits first", func(t *testing.T) {
			t.Parallel()
			f := seedTronArrivals(t)
			evmArrivals{db: f.db, blockchainID: f.blockchainID}.admit(t, f.token)
			f.confirm(t, 100, f.stranger, trxTransfer(f.addresses["t1"], "1"))
			topics := append(seedTronCustomers(t, f, 1500), f.topics["t2"])
			payment := f.observe(t, 101, f.stranger, f.multiSend(topics))
			steps := map[string]func(tx *gorm.DB) error{
				"the payment": func(tx *gorm.DB) error { return f.writeIn(tx, payment) },
				"the enable": func(tx *gorm.DB) error {
					_, err := ops.EnableAsset(context.Background(), tx, enableRequest(f.blockchainID, f.token))
					return err
				},
			}
			held := runtimeConnection(t, f.db).Begin()
			t.Cleanup(func() { held.Rollback() })
			if err := steps[first](held); err != nil {
				t.Fatalf("%s: %v", first, err)
			}
			delete(steps, first)
			second, done := runtimeConnection(t, f.db), make(chan error, 1)
			for _, step := range steps {
				go func() { done <- second.Transaction(step) }()
			}
			returned, err := untilBlockedOrDone(t, f.db, 1, done)
			if err != nil {
				t.Fatalf("beside %s: %v", first, err)
			}
			if err := held.Commit().Error; err != nil {
				t.Fatalf("commit %s: %v", first, err)
			}
			if !returned {
				waitFor(t, "beside "+first, done)
			}
			testutil.MoveCheckpoint(t, f.db, f.blockchainID, lateLinkStream, 101)
			processor, err := NewProcessor(runtimeConnection(t, f.db), "beside-the-enable")
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if _, err := Drain(t.Context(), processor, f.blockchainID, lateLinkStream, 50); err != nil {
					t.Fatalf("drain the confirmation worker: %v", err)
				}
			}
			if got := postedFor(t, f.db, f.blockchainID, payment.TxHash); got.Roots != 1501 || got.Effects != 1501 {
				t.Fatalf("the payment posted %+v, want each of its 1501 credits once", got)
			}
		})
	}
}

// Our own transfers of a token at a customer's address (one sent there by mistake, and the coin's gas top-up) are
// never credited or announced to the customer, before or after the token's enable; the stranger's payment is.
func TestAnEnableLeavesOurOwnTransfersOutOfTheCustomersPayments(t *testing.T) {
	t.Parallel()
	f := seedTronArrivals(t)
	network := evmArrivals{db: f.db, blockchainID: f.blockchainID}
	network.admit(t, f.token)
	paid := f.confirm(t, 100, f.stranger, f.tokenTransfer(f.strangerTopic, f.topics["t1"], 10_000_000))
	ours := f.confirm(t, 101, f.treasury, f.tokenTransfer(f.topics["treasury"], f.topics["t1"], 3_000_000))
	topUp := f.confirm(t, 102, f.treasury, trxTransfer(f.addresses["t1"], "1100000"))
	network.enable(t, f.token)
	f.drain(t, 102)
	credit := namedCredit{WalletID: f.customers["t1"].String(), ExternalID: "customer-t1", AssetID: f.token.String(), Amount: "10"}
	requireAnnouncedOnce(t, f.db, paid, credit)
	if named := consolePayments(t, lateLinkFixture{db: f.db, transactionID: paid}); !reflect.DeepEqual(named, []namedCredit{credit}) {
		t.Fatalf("the payment names %+v, want %+v", named, credit)
	}
	for what, own := range map[string]uuid.UUID{"our token transfer": ours, "our gas top-up": topUp} {
		transfer := lateLinkFixture{db: f.db, transactionID: own}
		for _, event := range transactionEvents(t, transfer, "") {
			if len(event.Credits) != 0 {
				t.Errorf("%s was announced as %+v", what, event)
			}
		}
		if named := consolePayments(t, transfer); len(named) != 0 {
			t.Errorf("%s is the customer's payment %+v", what, named)
		}
	}
}

// Someone holding the address's key spends 4 of its 10 tokens before the enable: the enable names the spend beside the
// payment, so the ledger nets the 6 the address holds, and the merchant is told of the 10.
func TestATokenSpentBeforeItsEnableIsNoLongerInTheLedger(t *testing.T) {
	t.Parallel()
	f := seedTronArrivals(t)
	network := evmArrivals{db: f.db, blockchainID: f.blockchainID}
	network.admit(t, f.token)
	paid := f.confirm(t, 100, f.stranger, f.tokenTransfer(f.strangerTopic, f.topics["t1"], 10_000_000))
	f.confirm(t, 101, f.addresses["t1"], f.tokenTransfer(f.topics["t1"], f.strangerTopic, 4_000_000))
	network.enable(t, f.token)
	f.drain(t, 101)
	if posted := assetPostings(t, f.db, f.token); posted != "10 credit, 4 debit" {
		t.Fatalf("the ledger holds %q, want the 10 in and the 4 out", posted)
	}
	requireAnnouncedOnce(t, f.db, paid, namedCredit{WalletID: f.customers["t1"].String(), ExternalID: "customer-t1",
		AssetID: f.token.String(), Amount: "10"})
}

// The enable finds what each address received by index: 2,000 customers paid a token no ANALYZE has seen cost a few
// rows each, not the token's every movement once per address.
func TestAnEnableReadsAFewRowsPerCustomer(t *testing.T) {
	t.Parallel()
	f := seedTronArrivals(t)
	evmArrivals{db: f.db, blockchainID: f.blockchainID}.admit(t, f.token)
	const n = 2000
	f.confirm(t, 100, f.stranger, trxTransfer(f.addresses["t1"], "1"))
	payment := f.observe(t, 101, f.stranger, f.multiSend(seedTronCustomersUnanalyzed(t, f, n)))
	runtime := runtimeConnection(t, f.db)
	if err := runtime.Transaction(func(tx *gorm.DB) error { return f.writeIn(tx, payment) }); err != nil {
		t.Fatal(err)
	}
	var read int64
	if err := runtime.Transaction(func(tx *gorm.DB) error {
		before := testutil.RowsRead(t, tx, "deposit_wallets", "chain_effects")
		_, err := ops.EnableAsset(t.Context(), tx, enableRequest(f.blockchainID, f.token))
		read = testutil.RowsRead(t, tx, "deposit_wallets", "chain_effects") - before
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if named := f.scalarText(t, `SELECT count(*)::text FROM chain_effects WHERE chain_asset_id = ? AND wallet_id IS NOT NULL`,
		f.token); named != fmt.Sprint(n) || read > 50*n {
		t.Fatalf("the enable named %s of %d payments and read %d rows, want at most %d", named, n, read, 50*n)
	}
}

// An enable that a write of the token's payment deadlocked changes nothing and says it can be run again.
func TestAnEnableADeadlockEndsCanBeRunAgain(t *testing.T) {
	t.Parallel()
	f := seedTronArrivals(t)
	evmArrivals{db: f.db, blockchainID: f.blockchainID}.admit(t, f.token)
	f.confirm(t, 100, f.stranger, f.tokenTransfer(f.strangerTopic, f.topics["t1"], 10_000_000))
	mustExec(t, f.db, `CREATE FUNCTION deadlocked() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'deadlock detected' USING ERRCODE = '40P01'; END $$`)
	mustExec(t, f.db, `CREATE TRIGGER deadlocked BEFORE UPDATE ON chain_effects EXECUTE FUNCTION deadlocked()`)
	_, err := ops.EnableAsset(t.Context(), runtimeConnection(t, f.db), enableRequest(f.blockchainID, f.token))
	if !errors.Is(err, ops.ErrArrivalsBusy) {
		t.Fatalf("the enable a deadlock ended returned %v, want ErrArrivalsBusy", err)
	}
	if state := f.scalarText(t, `SELECT state FROM chain_assets WHERE id = ?`, f.token); state != "pending_validation" {
		t.Fatalf("the refused enable left the token %s", state)
	}
}
