package confirmationworker

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	chaintron "fiatless/internal/chainsync/tron"
	"fiatless/internal/testutil"
	tronaddress "fiatless/pkg/blockchains/tron/address"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// n more Tron customer addresses, each asking for TRX only; their TVM topics.
func seedTronCustomers(t *testing.T, f tronUnrequested, n int) []string {
	t.Helper()
	topics := seedTronCustomersUnanalyzed(t, f, n)
	// Production's autovacuum keeps statistics on the customers; what is written next is fresh.
	mustExec(t, f.db, `ANALYZE`)
	return topics
}

// The same before any ANALYZE has seen them, as right after a bulk provisioning.
func seedTronCustomersUnanalyzed(t *testing.T, f tronUnrequested, n int) []string {
	t.Helper()
	addresses, topics := make([]string, n), make([]string, n)
	for index := range addresses {
		raw := make([]byte, 20)
		raw[0] = 0xc7
		copy(raw[16:], []byte{byte(index >> 24), byte(index >> 16), byte(index >> 8), byte(index)})
		parsed, err := tronaddress.NewTronAddressFromBytes(append([]byte{0x41}, raw...))
		if err != nil {
			t.Fatal(err)
		}
		addresses[index], topics[index] = parsed.String(), "0x"+strings.Repeat("0", 24)+fmt.Sprintf("%x", raw)
	}
	var meta uuid.UUID
	if err := f.db.Raw(`SELECT id FROM wallet_meta WHERE blockchain_id = ?`, f.blockchainID).Row().Scan(&meta); err != nil {
		t.Fatal(err)
	}
	mustExec(t, f.db, `
		WITH made AS (
		    INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		    SELECT gen_random_uuid(), address, ?, 1000 + ordinality::int, 'm/44''/195''/0''/0/' || (1000 + ordinality),
		           now(), now()
		      FROM unnest(?::text[]) WITH ORDINALITY AS address
		    RETURNING id, address)
		INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id, requested_address_type,
		    actual_address_type, address, status, next_attempt_at, completed_at, requested_by)
		SELECT made.id, ?, made.id, 'many-' || made.address, 'tron_base58check', 'tron_base58check', made.address,
		       'active', NULL, now(), 'many-test'
		  FROM made`, meta, "{"+strings.Join(addresses, ",")+"}", f.blockchainID)
	mustExec(t, f.db, `
		INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision)
		SELECT id, blockchain_id, ?, 1 FROM deposit_wallets WHERE external_id LIKE 'many-%'`, f.native)
	return topics
}

// A TRC-20 multi-send of a token nobody asked for to 10,000 Tron customers confirms inside one of Tron's runs, and
// raises each customer its own incident of the 1 unit it received.
func TestATRC20MultiSendToManyCustomersRaisesEachIncidentInsideATronRun(t *testing.T) {
	testutil.Budget(t)
	f := seedTronUnrequested(t)
	n := dustCount(10000)
	hash := writeTronMultiSend(t, f, seedTronCustomers(t, f, n))
	processor, err := NewProcessor(runtimeConnection(t, f.db), "tron-confirmation")
	if err != nil {
		t.Fatal(err)
	}
	// As Tron's runtime runs it: 60 s, at most 200 transactions.
	confirmWithin(t, func() (DrainResult, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		return Drain(ctx, processor, f.blockchainID, chaintron.Stream, 200)
	}, 1, func() bool { return postedFor(t, f.db, f.blockchainID, hash).State == "confirmed" })
	if raised := unitIncidents(t, f.db, f.blockchainID, f.token); raised.Open != int64(n) ||
		raised.Unit != int64(n) || raised.Closed != 0 {
		t.Fatalf("incidents %+v, want %d open, each holding its 1 unit", raised, n)
	}
	if got := postedFor(t, f.db, f.blockchainID, hash); got.Roots != 0 {
		t.Fatalf("the multi-send posted %+v, want nothing: no customer asked for the token", got)
	}
}

// A write paying 1500 addresses reaches its inserts while an accept requests the token at one of them (the scanner
// read no requested token there before it): the write waits for the accept, then names that address's credit, and only
// it, once; the confirmation posts it once and raises every other address its incident.
func TestAWriteToManyAddressesWaitsForAnAcceptAtOneOfThemAndNamesOnlyIt(t *testing.T) {
	t.Parallel()
	f := seedTronUnrequested(t)
	topics := slices.Insert(seedTronCustomers(t, f, 1500), 700, f.topics["t2"])
	logs := make([]chaintron.LogObservation, len(topics))
	for index, topic := range topics {
		logs[index] = chaintron.LogObservation{ContractAddress: f.contract, LogIndex: uint64(index),
			Data: fmt.Sprintf("0x%064x", 1), Topics: []string{chaintron.TRC20TransferTopic, f.strangerTopic, topic}}
	}
	contract := f.contract
	transaction := f.observe(t, 101, f.stranger, chaintron.Observation{ContractType: chaintron.ContractTypeTriggerSmart,
		To: &contract, ValueSun: "0", Logs: logs})

	// What an accept does first: the token's naming lock at T2, then its request, both uncommitted.
	held := runtimeConnection(t, f.db).Begin()
	t.Cleanup(func() { held.Rollback() })
	mustExec(t, held, `SELECT pg_advisory_xact_lock(unrequested_arrival_naming_key(?, ?))`, f.customers["t2"], f.token)
	mustExec(t, held, `
		INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision)
		VALUES (?, ?, ?, 1)`, f.customers["t2"], f.blockchainID, f.token)

	writer, written := runtimeConnection(t, f.db), make(chan error, 1)
	go func() {
		written <- writer.Transaction(func(tx *gorm.DB) error { return f.writeIn(tx, transaction) })
	}()
	waitForBlockedSession(t, f.db)
	if err := held.Commit().Error; err != nil {
		t.Fatalf("commit the request: %v", err)
	}
	waitFor(t, "the write", written)
	var named struct{ T2, Any, Roles int64 }
	if err := f.db.Raw(`
		SELECT count(*) FILTER (WHERE effect.wallet_id = ?) AS t2, count(*) FILTER (WHERE effect.wallet_id IS NOT NULL) AS any,
		       (SELECT count(*) FROM project_chain_transaction_roles AS role
		         WHERE role.chain_transaction_id = payment.id AND role.role = 'deposit') AS roles
		  FROM chain_transactions AS payment
		  JOIN chain_events AS event ON event.chain_transaction_id = payment.id
		  JOIN chain_effects AS effect ON effect.event_id = event.id
		 WHERE payment.tx_hash = ?
		 GROUP BY payment.id`, f.wallets["t2"], transaction.TxHash).Scan(&named).Error; err != nil {
		t.Fatal(err)
	}
	if named.T2 != 1 || named.Any != 1 || named.Roles != 1 {
		t.Fatalf("the write named %+v, want T2's credit alone and the payment visible once", named)
	}
	f.drain(t, 101)
	if got := postedFor(t, f.db, f.blockchainID, transaction.TxHash); got.Roots != 1 || got.Effects != 1 {
		t.Fatalf("the payment posted %+v, want T2's credit once", got)
	}
	if raised := unitIncidents(t, f.db, f.blockchainID, f.token); raised.Open != 1500 || raised.Unit != 1500 {
		t.Fatalf("incidents %+v, want each of the other 1500 addresses its own", raised)
	}
}
