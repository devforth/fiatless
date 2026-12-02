package schemaupgrade

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

const nativeSpellingSlug = "_bitcoin_and_solana_hashes_take_their_native_spelling"

// The five CHECKs as the catalog held them before Bitcoin took Core's spelling.
var bitcoinZeroXChecks = map[string]string{
	"bitcoin_transaction_intents_txid_check":        `CHECK ((txid ~ '^0x[0-9a-f]{64}$'::text))`,
	"bitcoin_sweep_intents_txid_check":              `CHECK ((txid ~ '^0x[0-9a-f]{64}$'::text))`,
	"bitcoin_sweep_transaction_links_tx_hash_check": `CHECK ((tx_hash ~ '^0x[0-9a-f]{64}$'::text))`,
	"ck_bitcoin_utxos_txid": `CHECK (((txid ~ '^0x[0-9a-f]{64}$'::text) AND (txid <> ` +
		`'0x0000000000000000000000000000000000000000000000000000000000000000'::text)))`,
	"ck_bitcoin_utxos_spent_txid": `CHECK (((spent_by_txid IS NULL) OR (spent_by_txid ~ '^0x[0-9a-f]{64}$'::text)))`,
}

func readBitcoinHashChecks(t *testing.T, tx *gorm.DB) map[string]string {
	t.Helper()
	var rows []struct{ Name, Definition string }
	if err := tx.Raw(`SELECT conname AS name, pg_get_constraintdef(oid) AS definition FROM pg_constraint
		WHERE conname IN ?`, []string{"bitcoin_transaction_intents_txid_check", "bitcoin_sweep_intents_txid_check",
		"bitcoin_sweep_transaction_links_tx_hash_check", "ck_bitcoin_utxos_txid", "ck_bitcoin_utxos_spent_txid"}).
		Scan(&rows).Error; err != nil {
		t.Fatalf("read the catalog: %v", err)
	}
	read := map[string]string{}
	for _, row := range rows {
		read[row.Name] = row.Definition
	}
	return read
}

// prove-reversible cannot see this: its up-one re-applies the version before the dump.
func TestTheNativeSpellingRollbackRestoresBitcoinsZeroXChecks(t *testing.T) {
	up := migrationBySlug(t, nativeSpellingSlug, "up")
	version, err := strconv.ParseUint(up[:strings.Index(up, "_")], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	db := testutil.NewPostgresDB(t)
	rolledBack := errors.New("rolled back")
	err = db.Transaction(func(tx *gorm.DB) error {
		// A later version may rewrite these too: start from the catalog this one left.
		if laterVersionExists(t, version) {
			if err := tx.Exec(testutil.ConcatenatedDownMigrationsFrom(t, version+1)).Error; err != nil {
				return err
			}
		}
		if err := tx.Exec(migrationBody(t, migrationBySlug(t, nativeSpellingSlug, "down"))).Error; err != nil {
			return err
		}
		got := readBitcoinHashChecks(t, tx)
		for name, want := range bitcoinZeroXChecks {
			if got[name] != want {
				t.Errorf("the rollback leaves %s as\n%s\nwant\n%s", name, got[name], want)
			}
		}
		return rolledBack
	})
	if !errors.Is(err, rolledBack) {
		t.Fatalf("roll back to version %d: %v", version-1, err)
	}
}

func laterVersionExists(t *testing.T, version uint64) bool {
	t.Helper()
	entries, err := os.ReadDir(testutil.MigrationsDir(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		number, _, found := strings.Cut(entry.Name(), "_")
		if later, err := strconv.ParseUint(number, 10, 64); found && err == nil && later > version {
			return true
		}
	}
	return false
}

// No stored row is respelled: a 0x-spelled Bitcoin or Solana hash is refused by name, while each family's own spelling,
// and EVM's 0x, pass.
func TestTheNativeSpellingRefusesAnOldSpelledRowByName(t *testing.T) {
	text := migrationText(t, migrationBySlug(t, nativeSpellingSlug, "up"))
	start, end := strings.Index(text, "DO $spelling$"), strings.Index(text, "$spelling$;")
	if start < 0 || end < start {
		t.Fatal("the migration holds no spelling guard")
	}
	guard := text[start : end+len("$spelling$;")]
	db := testutil.NewPostgresDB(t)
	network := func(namespace, reference string) uuid.UUID {
		coinID, chainID, id := uuid.New(), uuid.New(), uuid.New()
		suffix := id.String()[:8]
		testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Coin', 'C')`,
			coinID, "coin-"+suffix)
		testutil.MustExec(t, db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
			VALUES (?, ?, 'Family', 'F', ?, true)`, chainID, "family-"+suffix, coinID)
		testutil.MustExec(t, db, `INSERT INTO blockchains (id, chain_id, name, symbol, network)
			VALUES (?, ?, 'spelling test', 'C', 'testnet')`, id, chainID)
		if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
			BlockchainID: id, Namespace: namespace, Reference: reference, NativeDecimals: 8, RequiredConfirmations: 1,
			ProvisioningReason: "native spelling test", VerificationSource: "test",
		}}, "native-spelling-test"); err != nil {
			t.Fatalf("provision the %s network: %v", namespace, err)
		}
		return id
	}
	bitcoin := network("bip122", "00000008819873e925422c1ff0f99f7c")
	solana := network("solana", "EtWTRABZaYq6iMfeYKouRu166VU2xqa1")
	evm := network("eip155", "11155111")
	position := 0
	block := func(network uuid.UUID, hash string) {
		position++
		testutil.MustExec(t, db, `INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality) VALUES (?, ?, ?, ?, NULL, now(), 'canonical', 'finalized')`, uuid.New(), network, position, hash)
	}
	block(bitcoin, strings.Repeat("ab", 32))
	block(solana, "EtWTRABZaYq6iMfeYKouRu166VU2xqa1wcaWoxPkrZBG")
	block(evm, "0x"+strings.Repeat("ef", 32))
	if err := db.Exec(guard).Error; err != nil {
		t.Fatalf("each family's own spelling refused: %v", err)
	}
	for _, old := range []struct {
		network   uuid.UUID
		namespace string
	}{{bitcoin, "bip122"}, {solana, "solana"}} {
		err := db.Transaction(func(tx *gorm.DB) error {
			testutil.MustExec(t, tx, `INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash,
				block_time, status, finality) VALUES (?, ?, 1000, ?, NULL, now(), 'canonical', 'finalized')`,
				uuid.New(), old.network, "0x"+strings.Repeat("cd", 32))
			return tx.Exec(guard).Error
		})
		var refused *pgconn.PgError
		if !errors.As(err, &refused) || refused.Code != "55000" || !strings.Contains(refused.Message,
			old.namespace+" hashes move to their own spelling, but public.chain_blocks.block_hash still holds one") {
			t.Fatalf("an old-spelled %s block = %v, want 55000 naming public.chain_blocks.block_hash", old.namespace, err)
		}
	}
}
