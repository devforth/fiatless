package canonical_test

import (
	"context"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical/canonicaltest"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// An EVM network with our treasury, a customer asking for the native asset, and a stranger who pays.
type keptNetwork struct {
	canonicaltest.Network
	writer                       *canonical.Writer
	treasury, customer, stranger string
}

func seedKeptNetwork(t *testing.T) keptNetwork {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	network := canonicaltest.NewNetwork(t, db, "kept")
	testutil.SeedRuntimeIdentity(t, db, network.BlockchainID, "eip155", "31337")
	n := keptNetwork{Network: network, treasury: "0x" + strings.Repeat("Ab", 20),
		customer: "0x" + strings.Repeat("Cd", 20), stranger: "0x" + strings.Repeat("e5", 20)}
	network.SeedWallet(t, n.treasury, false)
	network.SeedWallet(t, n.customer, true)
	writer, err := canonical.NewWriter(db, canonical.WithAddressMode(network.BlockchainID, canonical.AddressCaseInsensitive))
	if err != nil {
		t.Fatal(err)
	}
	n.writer = writer
	return n
}

// The batch with one more event on its transaction: from pays to atomic units of the native asset.
func withEvent(t *testing.T, n keptNetwork, batch canonical.Batch, name, from, to, atomic string) canonical.Batch {
	t.Helper()
	units, _ := new(big.Int).SetString(atomic, 10)
	amount, err := ledger.ExactAmountFromAtomic(units, 18)
	if err != nil {
		t.Fatal(err)
	}
	transaction := batch.Transactions[0]
	key := "evm:" + transaction.TxHash + ":native:" + name
	at := time.Now().UTC().Truncate(time.Microsecond)
	transaction.Events = append(append([]canonical.Event(nil), transaction.Events...), canonical.Event{
		EventKey: key, TxID: transaction.TxHash, EventKind: "evm_native_transfer",
		EventTime: &at, Metadata: []byte(`{"path":"` + name + `"}`),
		Effects: []canonical.Effect{
			{EffectKey: "from:" + strings.ToLower(from), EffectIndex: 0, ChainAssetID: n.AssetID, Address: from,
				Amount: amount.Neg(), RawAmount: "-" + atomic, Kind: models.ChainEffectKindBalanceDelta,
				Metadata: []byte(`{"side":"debit"}`)},
			{EffectKey: "to:" + strings.ToLower(to), EffectIndex: 1, ChainAssetID: n.AssetID, Address: to,
				Amount: amount, RawAmount: atomic, Kind: models.ChainEffectKindBalanceDelta,
				Metadata: []byte(`{"side":"credit"}`)},
		},
	})
	batch.Transactions = []canonical.Transaction{transaction}
	return batch
}

func (n keptNetwork) transactionID(t *testing.T, batch canonical.Batch) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := n.DB.Raw(`SELECT id FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`, n.BlockchainID,
		batch.Transactions[0].TxHash).Row().Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// The verdicts stored of the transaction, by asset; every asset here is the native one.
func (n keptNetwork) stored(t *testing.T, transaction uuid.UUID) []bool {
	t.Helper()
	var stored []bool
	if err := n.DB.Raw(`SELECT sent_by_own_wallet FROM own_spend_verdicts WHERE chain_transaction_id = ?`, transaction).
		Scan(&stored).Error; err != nil {
		t.Fatal(err)
	}
	return stored
}

// A batch stores each pending payment's verdict as the rule gives it, which customer_payments then reads by key; a
// later batch that adds an effect judges again. A confirmed one in the batch is its confirmation's to judge, and a
// payout and a sweep, which credit no customer, leave no row.
func TestTheWriterStoresAPendingPaymentsVerdict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := seedKeptNetwork(t)
	paid := n.TransferBatch(t, "a1", 1, n.stranger, n.customer, "1000")
	if _, err := n.writer.Write(ctx, paid); err != nil {
		t.Fatal(err)
	}
	payment := n.transactionID(t, paid)
	if got := n.stored(t, payment); !slices.Equal(got, []bool{false}) {
		t.Fatalf("a stranger's pending payment stores %v, want [false]", got)
	}
	if err := n.DB.Transaction(func(tx *gorm.DB) error {
		before := testutil.RowsRead(t, tx, "chain_effects")
		var listed int64
		if err := tx.Raw(`SELECT count(*) FROM customer_payments WHERE chain_transaction_id = ?`, payment).
			Row().Scan(&listed); err != nil {
			return err
		}
		if read := testutil.RowsRead(t, tx, "chain_effects") - before; listed != 1 || read != 0 {
			t.Errorf("customer_payments listed the pending payment %d times reading %d effects, want once reading none",
				listed, read)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	settled := n.TransferBatch(t, "b2", 2, n.stranger, n.customer, "2000")
	if _, err := n.writer.Write(ctx, settled); err != nil {
		t.Fatal(err)
	}
	confirmed := n.transactionID(t, settled)
	if err := n.DB.Exec(`
		UPDATE chain_transactions
		   SET state = 'confirmed', current_confirmation_count = required_confirmation_count,
		       remaining_confirmation_count = 0, progress_percent = 100, confirmed_at = now()
		 WHERE id = ?`, confirmed).Error; err != nil {
		t.Fatal(err)
	}
	if err := n.DB.Exec(`DELETE FROM own_spend_verdicts WHERE chain_transaction_id = ?`, confirmed).Error; err != nil {
		t.Fatal(err)
	}
	beside := n.TransferBatch(t, "c3", 3, n.stranger, n.customer, "3000")
	payout := n.TransferBatch(t, "d4", 4, n.treasury, n.stranger, "10")
	sweep := n.TransferBatch(t, "e5", 5, n.customer, n.treasury, "20")
	for _, batch := range []canonical.Batch{beside, payout, sweep, settled} {
		if _, err := n.writer.Write(ctx, batch); err != nil {
			t.Fatal(err)
		}
	}
	for name, want := range map[string]struct {
		batch  canonical.Batch
		stored []bool
	}{"a payment": {beside, []bool{false}}, "a payout": {payout, nil}, "a sweep": {sweep, nil},
		"a confirmed payment written again": {settled, nil}} {
		if got := n.stored(t, n.transactionID(t, want.batch)); !slices.Equal(got, want.stored) {
			t.Errorf("%s stores %v, want %v", name, got, want.stored)
		}
	}

	// The treasury now pays into the payment too: the rule calls it ours.
	if _, err := n.writer.Write(ctx, withEvent(t, n, paid, "treasury", n.treasury, n.customer, "7")); err != nil {
		t.Fatal(err)
	}
	if got := n.stored(t, payment); !slices.Equal(got, []bool{true}) {
		t.Errorf("after the treasury's leg, the payment stores %v, want [true]", got)
	}
}

// A judgement that fails is undone alone: the batch commits, the payment is listed as its effects say, and the next
// batch judges it.
func TestAJudgementThatFailsCostsOnlyItsRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := seedKeptNetwork(t)
	if err := n.DB.Exec(`
		CREATE FUNCTION verdict_refused() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'the verdict is refused here'; END $$;
		CREATE TRIGGER own_spend_verdicts_refused BEFORE INSERT ON own_spend_verdicts
		    FOR EACH ROW EXECUTE FUNCTION verdict_refused()`).Error; err != nil {
		t.Fatal(err)
	}
	paid := n.TransferBatch(t, "d4", 4, n.stranger, n.customer, "4000")
	result, err := n.writer.Write(ctx, paid)
	if err != nil {
		t.Fatalf("a batch whose judgement failed: %v", err)
	}
	if result.TransactionsCreated != 1 || result.EffectsCreated != 2 {
		t.Fatalf("a batch whose judgement failed wrote %#v", result)
	}
	payment := n.transactionID(t, paid)
	if got := n.stored(t, payment); got != nil {
		t.Fatalf("a refused judgement left %v", got)
	}
	var listed int64
	if err := n.DB.Raw(`SELECT count(*) FROM customer_payments WHERE chain_transaction_id = ?`, payment).
		Row().Scan(&listed); err != nil || listed != 1 {
		t.Fatalf("customer_payments listed the unjudged payment %d times (%v), want once", listed, err)
	}
	if err := n.DB.Exec(`DROP TRIGGER own_spend_verdicts_refused ON own_spend_verdicts`).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := n.writer.Write(ctx, withEvent(t, n, paid, "again", n.stranger, n.customer, "1")); err != nil {
		t.Fatal(err)
	}
	if got := n.stored(t, payment); !slices.Equal(got, []bool{false}) {
		t.Errorf("the next batch stores %v, want [false]", got)
	}
}
