package bitcoinutxo

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	chainbitcoin "fiatless/internal/chainsync/bitcoin"
	"fiatless/internal/testutil"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The scanner's next position: a coin's depth is counted to the block before it.
func (f *ingestFixture) scannerAt(t *testing.T, next int64) {
	t.Helper()
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_sync_checkpoints (id, blockchain_id, stream, next_position, allowlist_revision)
		VALUES (?, ?, ?, ?, 1)
		ON CONFLICT (blockchain_id, stream) DO UPDATE SET next_position = EXCLUDED.next_position`,
		uuid.New(), f.blockchainID, chainbitcoin.Stream, next)
}

// w13 C2: Bitcoin Core refuses any spend of a coinbase output until it is 100 blocks deep, so a deposit a coinbase
// paid, credited at the policy count, held every consolidation it joined. The ingester marks the coin from its
// creator, which the decoder records with no fee, and no reservation takes it before it is 100 blocks deep.
func TestACoinbaseCoinIsReservedOnlyOnceItIsAHundredBlocksDeep(t *testing.T) {
	f := newIngestFixture(t)
	_, minted := f.transaction(t, "cb", "coinbase", map[string]string{"out:0": ownedAddress + "|0.006"})
	f.transaction(t, "aa", "confirmed", map[string]string{"out:0": ownedAddress + "|0.004"})
	// The coinbase coin is 99 blocks deep: one short.
	f.scannerAt(t, minted+99)

	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		ingester, err := NewIngester(runtime, f.blockchainID, &chaincfg.TestNet3Params, IngestConfig{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ingester.RunOnce(context.Background()); err != nil {
			t.Fatalf("ingest as the runtime role: %v", err)
		}
		marked := map[string]bool{}
		for _, txByte := range []string{"cb", "aa"} {
			var coinbase bool
			if err := runtime.Raw(`SELECT coinbase FROM bitcoin_utxos WHERE blockchain_id = ? AND txid = ?`,
				f.blockchainID, hashOf(txByte)).Row().Scan(&coinbase); err != nil {
				t.Fatalf("read coin %s: %v", txByte, err)
			}
			marked[txByte] = coinbase
		}
		if !marked["cb"] || marked["aa"] {
			t.Fatalf("coinbase marks = %v, want only the coin the coinbase created", marked)
		}

		store, err := NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		// Both coins would cover it, but the coinbase coin cannot be spent yet.
		if _, err := store.Reserve(context.Background(), f.consolidationRequest(900_000, "worker-1")); !errors.Is(
			err, ErrInsufficientFunds) {
			t.Fatalf("reserving past the mature coins answered %v, want %v", err, ErrInsufficientFunds)
		}
		held, err := store.Reserve(context.Background(), f.consolidationRequest(300_000, "worker-1"))
		if err != nil || len(held.Coins) != 1 || held.Coins[0].TxID != hashOf("aa") {
			t.Fatalf("reserved %+v (%v), want the ordinary coin alone", held, err)
		}

		f.scannerAt(t, minted+100)
		matured, err := store.Reserve(context.Background(), f.consolidationRequest(500_000, "worker-2"))
		if err != nil || len(matured.Coins) != 1 || matured.Coins[0].TxID != hashOf("cb") {
			t.Fatalf("reserved %+v (%v) a hundred blocks on, want the coinbase coin", matured, err)
		}
	})
}

// Coins ingested before migration 115 are marked by its backfill from their creator, as the ingester marks new ones.
func TestTheMigrationMarksTheCoinsAlreadyHeldFromTheirCreator(t *testing.T) {
	body, err := os.ReadFile(filepath.Join(testutil.MigrationsDir(t), "115_a_coinbase_coin_waits_until_it_matures.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	backfill := regexp.MustCompile(`(?s)UPDATE public\.bitcoin_utxos AS coin.*?;`).Find(body)
	if backfill == nil {
		t.Fatal("migration 115 carries no backfill of bitcoin_utxos.coinbase")
	}
	f := newIngestFixture(t)
	f.transaction(t, "cb", "coinbase", map[string]string{"out:0": ownedAddress + "|0.006"})
	f.transaction(t, "aa", "confirmed", map[string]string{"out:0": ownedAddress + "|0.004"})
	if _, err := f.ingester(t).RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	// As the coins stood before the column.
	testutil.MustExec(t, f.db, `UPDATE bitcoin_utxos SET coinbase = false WHERE blockchain_id = ?`, f.blockchainID)
	testutil.MustExec(t, f.db, string(backfill))
	var marked []string
	if err := f.db.Raw(`SELECT txid FROM bitcoin_utxos WHERE blockchain_id = ? AND coinbase`,
		f.blockchainID).Scan(&marked).Error; err != nil {
		t.Fatal(err)
	}
	if len(marked) != 1 || marked[0] != hashOf("cb") {
		t.Fatalf("the backfill marked %v, want the coinbase coin alone", marked)
	}
}
