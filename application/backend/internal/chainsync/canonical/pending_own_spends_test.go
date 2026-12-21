package canonical_test

import (
	"context"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical/canonicaltest"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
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
		EventKey: key, TxID: transaction.TxHash, EventKind: "evm_native_transfer", ObservationKey: n.BlockHash + ":" + key,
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

// The transaction's kept verdict on the native asset: "" when none is kept.
func (n keptNetwork) kept(t *testing.T, transaction uuid.UUID) string {
	t.Helper()
	var kept []string
	if err := n.DB.Raw(`SELECT verdicts ->> ? FROM pending_own_spend_verdicts WHERE chain_transaction_id = ?`,
		n.AssetID.String(), transaction).Scan(&kept).Error; err != nil {
		t.Fatal(err)
	}
	if len(kept) == 0 {
		return ""
	}
	return kept[0]
}

// What the transaction has read of chain_effects so far.
func effectsRead(t *testing.T, tx *gorm.DB) int64 {
	t.Helper()
	var reads int64
	if err := tx.Raw(`SELECT COALESCE(sum(seq_tup_read + COALESCE(idx_tup_fetch, 0)), 0) FROM pg_stat_xact_user_tables
	                   WHERE relname = 'chain_effects'`).Row().Scan(&reads); err != nil {
		t.Fatal(err)
	}
	return reads
}

// A batch keeps each pending transaction's verdicts as the rule gives them, which customer_payments then reads by key;
// a confirmed one in the batch gets none, a later batch that adds an effect judges again, and one that only observes
// the transaction again reads none of its effects to keep it.
func TestTheWriterKeepsAPendingPaymentsVerdicts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := seedKeptNetwork(t)
	paid := n.TransferBatch(t, "a1", 1, n.stranger, n.customer, "1000")
	if _, err := n.writer.Write(ctx, paid); err != nil {
		t.Fatal(err)
	}
	payment := n.transactionID(t, paid)
	if got := n.kept(t, payment); got != "false" {
		t.Fatalf("a stranger's pending payment keeps %q, want false", got)
	}
	if err := n.DB.Transaction(func(tx *gorm.DB) error {
		before := effectsRead(t, tx)
		var listed int64
		if err := tx.Raw(`SELECT count(*) FROM customer_payments WHERE chain_transaction_id = ?`, payment).
			Row().Scan(&listed); err != nil {
			return err
		}
		if read := effectsRead(t, tx) - before; listed != 1 || read != 0 {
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
	if err := n.DB.Exec(sqlfrag.JudgeOwnSpends("payment.id = ?"), confirmed).Error; err != nil {
		t.Fatal(err)
	}
	beside := n.TransferBatch(t, "c3", 3, n.stranger, n.customer, "3000")
	both := beside
	both.Transactions = append(append([]canonical.Transaction(nil), beside.Transactions...), settled.Transactions...)
	if _, err := n.writer.Write(ctx, both); err != nil {
		t.Fatal(err)
	}
	if got := n.kept(t, confirmed); got != "" {
		t.Errorf("a confirmed transaction written again keeps %q, want nothing", got)
	}
	if got := n.kept(t, n.transactionID(t, beside)); got != "false" {
		t.Errorf("the pending one beside it keeps %q, want false", got)
	}

	// The treasury now pays into the payment too: the rule calls it ours.
	if _, err := n.writer.Write(ctx, withEvent(t, n, paid, "treasury", n.treasury, n.customer, "7")); err != nil {
		t.Fatal(err)
	}
	if got := n.kept(t, payment); got != "true" {
		t.Errorf("after the treasury's leg, the payment keeps %q, want true", got)
	}

	if err := n.DB.Transaction(func(tx *gorm.DB) error {
		before := effectsRead(t, tx)
		if err := tx.Exec(sqlfrag.KeepPendingOwnSpends, "{"+payment.String()+"}").Error; err != nil {
			return err
		}
		if read := effectsRead(t, tx) - before; read != 0 {
			t.Errorf("keeping a payment kept already read %d effects, want none", read)
		}
		if err := tx.Exec(`DELETE FROM pending_own_spend_verdicts WHERE chain_transaction_id = ?`, payment).Error; err != nil {
			return err
		}
		before = effectsRead(t, tx)
		if err := tx.Exec(sqlfrag.KeepPendingOwnSpends, "{"+payment.String()+"}").Error; err != nil {
			return err
		}
		if read := effectsRead(t, tx) - before; read == 0 {
			t.Error("keeping a payment with no verdict kept read no effects: the bound above proves nothing")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A keep that fails is undone alone: the batch commits, the payment is listed as before kept verdicts, and the next
// batch keeps it.
func TestAKeepThatFailsCostsOnlyItsRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := seedKeptNetwork(t)
	if err := n.DB.Exec(`
		CREATE FUNCTION keep_refused() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'the keep is refused here'; END $$;
		CREATE TRIGGER pending_own_spend_verdicts_refused BEFORE INSERT ON pending_own_spend_verdicts
		    FOR EACH ROW EXECUTE FUNCTION keep_refused()`).Error; err != nil {
		t.Fatal(err)
	}
	paid := n.TransferBatch(t, "d4", 4, n.stranger, n.customer, "4000")
	result, err := n.writer.Write(ctx, paid)
	if err != nil {
		t.Fatalf("a batch whose keep failed: %v", err)
	}
	if result.TransactionsCreated != 1 || result.EffectsCreated != 2 {
		t.Fatalf("a batch whose keep failed wrote %#v", result)
	}
	payment := n.transactionID(t, paid)
	if got := n.kept(t, payment); got != "" {
		t.Fatalf("a refused keep left %q", got)
	}
	var listed int64
	if err := n.DB.Raw(`SELECT count(*) FROM customer_payments WHERE chain_transaction_id = ?`, payment).
		Row().Scan(&listed); err != nil || listed != 1 {
		t.Fatalf("customer_payments listed the unkept payment %d times (%v), want once", listed, err)
	}
	if err := n.DB.Exec(`DROP TRIGGER pending_own_spend_verdicts_refused ON pending_own_spend_verdicts`).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := n.writer.Write(ctx, withEvent(t, n, paid, "again", n.stranger, n.customer, "1")); err != nil {
		t.Fatal(err)
	}
	if got := n.kept(t, payment); got != "false" {
		t.Errorf("the next batch keeps %q, want false", got)
	}
}

// A change to a payment's inputs and a batch keeping its verdicts, each held uncommitted while the other starts: the
// second waits for the payment's row, and the verdict left is the rule's over both, or none.
func TestAVerdictKeptBesideAConcurrentChangeIsDroppedOrJudgedWithIt(t *testing.T) {
	t.Parallel()
	for _, race := range []struct {
		name string
		// The change, and what the second of the two waits in.
		change  func(t *testing.T, n keptNetwork, tx *gorm.DB, payment uuid.UUID) error
		waiting string
	}{
		{"an event orphaned", func(t *testing.T, n keptNetwork, tx *gorm.DB, payment uuid.UUID) error {
			return tx.Exec(`UPDATE chain_events SET status = 'orphaned' WHERE chain_transaction_id = ?
			                 AND event_key LIKE '%:root'`, payment).Error
		}, "UPDATE chain_events"},
		{"a wallet at the sender's address", func(t *testing.T, n keptNetwork, tx *gorm.DB, payment uuid.UUID) error {
			return tx.Exec(`
				INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
				SELECT gen_random_uuid(), ?, meta_id, 90, 'm/44h/60h/0h/0/90' FROM wallet_meta AS meta
				  JOIN wallets AS ours ON ours.meta_id = meta.id WHERE meta.blockchain_id = ? LIMIT 1`,
				"0x"+strings.ToUpper(n.stranger[2:]), n.BlockchainID).Error
		}, "INSERT INTO wallets"},
	} {
		for _, writerFirst := range []bool{true, false} {
			name := race.name + map[bool]string{true: ", the batch first", false: ", the change first"}[writerFirst]
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				n := seedKeptNetwork(t)
				// The treasury's leg makes the payment ours until its event is orphaned.
				first := n.TransferBatch(t, "e5", 5, n.stranger, n.customer, "5000")
				if race.name == "an event orphaned" {
					first = n.TransferBatch(t, "e5", 5, n.treasury, n.customer, "5000")
					first.Transactions[0].SenderAddress = &n.stranger
				}
				if _, err := n.writer.Write(ctx, first); err != nil {
					t.Fatal(err)
				}
				payment := n.transactionID(t, first)
				// Nothing kept: the race is for the row a batch keeps now, not one kept before.
				if err := n.DB.Exec(`DELETE FROM pending_own_spend_verdicts`).Error; err != nil {
					t.Fatal(err)
				}
				// The new event alone: the batch locks none of the events the change writes.
				second := withEvent(t, n, first, "more", n.customer, n.customer, "1")
				second.Transactions[0].Events = second.Transactions[0].Events[1:]
				held := n.DB.Begin()
				defer held.Rollback()
				done := make(chan error, 1)
				if writerFirst {
					if _, err := n.writer.WriteTx(ctx, held, second); err != nil {
						t.Fatal(err)
					}
					if n.kept(t, payment) != "" {
						t.Fatal("the uncommitted batch's kept row is visible outside it")
					}
					go func() { done <- race.change(t, n, n.DB, payment) }()
					testutil.WaitForLockWait(t, n.DB, race.waiting)
				} else {
					if err := race.change(t, n, held, payment); err != nil {
						t.Fatal(err)
					}
					go func() {
						_, err := n.writer.Write(ctx, second)
						done <- err
					}()
					testutil.WaitForLockWait(t, n.DB, "FOR UPDATE")
				}
				if err := held.Commit().Error; err != nil {
					t.Fatal(err)
				}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				var rule []bool
				if err := n.DB.Raw(`SELECT `+sqlfrag.SentByOwnWallet("payment", "?::uuid")+
					` FROM chain_transactions AS payment WHERE payment.id = ?`, n.AssetID, payment).
					Scan(&rule).Error; err != nil || len(rule) != 1 {
					t.Fatalf("judge the payment: %v", err)
				}
				switch got := n.kept(t, payment); {
				case writerFirst && got != "":
					t.Errorf("the change after the batch left the batch's verdict %q kept", got)
				case !writerFirst && got != map[bool]string{true: "true", false: "false"}[rule[0]]:
					t.Errorf("the batch after the change kept %q, but the rule now says %t", got, rule[0])
				}
			})
		}
	}
}
