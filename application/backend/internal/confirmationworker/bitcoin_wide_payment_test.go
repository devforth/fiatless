package confirmationworker

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	chainbitcoin "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// A block's 4M weight units over a P2WPKH output's 124, less one input and the transaction's own bytes.
const bitcoinWidestPayment = 32_000

// Deposit wallets of the network the payment does not pay: what a read keyed by the network alone would scan.
const bitcoinUnpaidWallets = 60_000

// The lanes as the Bitcoin runtime makes them: a 120 s live run on a 300 s lease, 120 s confirmation runs of 200.
const (
	bitcoinLiveRun          = 120 * time.Second
	bitcoinLease            = 300 * time.Second
	bitcoinConfirmationRun  = 120 * time.Second
	bitcoinConfirmationRuns = 200
)

// One transaction paying a customer address in each of the most outputs a block allows: the writer stores one
// transaction of 32,000 effects in one commit, and the confirmation lane confirms it in one decision. Statistics
// are absent and every statement runs its generic plan, as a cached statement may after five runs; the network
// holds 60,000 more wallets, so a read keyed by the network shows. FIATLESS_BITCOIN_PROTOCOL_MAX=1 pays every
// output; by default an eighth.
func TestABitcoinTransactionPayingTheMostCustomerOutputsCommitsAndConfirmsInsideItsLanes(t *testing.T) {
	testutil.Budget(t)
	outputs := dustCount(bitcoinWidestPayment / 8)
	if os.Getenv("FIATLESS_BITCOIN_PROTOCOL_MAX") == "1" {
		outputs = bitcoinWidestPayment
	}
	db := testutil.NewPostgresDB(t)
	blockchainID, chainID, coinID, metaID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	native := provisioning.DeriveCanonicalAssetID(blockchainID, "native")
	mustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Bitcoin', 'BTC')`,
		coinID, "btc-"+suffix)
	mustExec(t, db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Bitcoin', 'BTC', ?, true)`, chainID, "btc-"+suffix, coinID)
	mustExec(t, db, `INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'Wide payment test', 'BTC', 'testnet')`, blockchainID, chainID)
	if err := provisioning.Seed(t.Context(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "bip122", Reference: "00000008819873e925422c1ff0f99f7c",
		NativeDecimals: 8, RequiredConfirmations: 1, ProvisioningReason: "wide payment test", VerificationSource: "test",
	}}, "wide-payment-test"); err != nil {
		t.Fatalf("provision the network: %v", err)
	}
	const treasury = "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx"
	customer := func(index int) string { return fmt.Sprintf("tb1qcustomer%030d", index) }
	testutil.SeedCustodyRoot(t, db, metaID, blockchainID, treasury)
	mustExec(t, db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		SELECT gen_random_uuid(), CASE WHEN n = 0 THEN ? ELSE 'tb1qcustomer' || lpad(n::text, 30, '0') END, ?, n,
		       'm/84h/1h/0h/0/' || n, now(), now()
		  FROM generate_series(0, ?) AS n`, treasury, metaID, outputs+bitcoinUnpaidWallets)
	mustExec(t, db, `
		INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id,
		                             actual_address_type, address, status, requested_by)
		SELECT gen_random_uuid(), ?, id, 'customer-' || derivation_index, 'p2wpkh', address, 'active',
		       'wide-payment-test'
		  FROM wallets WHERE meta_id = ? AND derivation_index > 0`, blockchainID, metaID)
	mustExec(t, db, `
		INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id)
		SELECT id, ?, ? FROM deposit_wallets WHERE blockchain_id = ?`, blockchainID, native, blockchainID)

	const paid = 330
	payment := chainbitcoin.Observation{TxID: strings.Repeat("ab", 32), Inputs: []chainbitcoin.Input{{
		PrevTxID: strings.Repeat("cd", 32), Address: "mipcBbFg9gMiCh81Kj8tqqdgoZub1ZJRfn",
		ValueSat: int64(outputs)*paid + 10_000,
	}}}
	for index := range outputs {
		payment.Outputs = append(payment.Outputs, chainbitcoin.Output{
			Index: uint32(index), Address: customer(index + 1), ValueSat: paid})
	}
	node := &forkingNode[chainbitcoin.Observation]{tip: 10, fork: "a", at: map[string]uint64{"a": 12},
		payload: []chainbitcoin.Observation{payment},
		stamp: func(observation chainbitcoin.Observation, hash string, position uint64) chainbitcoin.Observation {
			observation.BlockHash, observation.BlockNumber = hash, position
			return observation
		},
		started: time.Now().UTC().Add(-time.Hour).Truncate(time.Second)}
	runtime, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, db, testutil.PostgresRuntimeRole)+
		" plan_cache_mode=force_generic_plan"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if sqlDB, err := runtime.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	decoder, err := chainbitcoin.NewDecoder(chainbitcoin.Asset{ChainAssetID: native})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := canonical.NewWriter(runtime, canonical.WithAddressMode(blockchainID, canonical.AddressExact))
	if err != nil {
		t.Fatal(err)
	}
	processor, err := NewProcessor(runtime, "bitcoin-live")
	if err != nil {
		t.Fatal(err)
	}
	scanner, err := scan.NewScanner[chainbitcoin.Observation](runtime,
		scan.Envelopes[chainbitcoin.Observation](node), decoder, writer, scan.Config{
			Stream: chainbitcoin.Stream, BlockchainID: blockchainID, AllowlistRevision: 1, Owner: "bitcoin-live",
			Provider: "bitcoin-rpc", LeaseDuration: bitcoinLease, MaxReorgDepth: 5, ReorgProjector: processor,
			AddressMode: canonical.AddressExact, ReadWithinLease: true,
		})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Provision(context.Background()); err != nil {
		t.Fatalf("provision: %v", err)
	}
	node.move("a", 15)
	written := time.Now()
	runPast(t, db, blockchainID, chainbitcoin.Stream, 12, 1, func() (scan.DrainResult, error) {
		ctx, cancel := context.WithTimeout(context.Background(), bitcoinLiveRun)
		defer cancel()
		return scan.Drain(ctx, scanner, 10)
	}, 0)
	writeTook := time.Since(written)

	started := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), bitcoinConfirmationRun)
	result, err := Drain(ctx, processor, blockchainID, chainbitcoin.Stream, bitcoinConfirmationRuns)
	cancel()
	confirmTook := time.Since(started)
	if err != nil || result.Processed != 1 {
		t.Fatalf("the confirmation run processed %d in %s: %v", result.Processed, confirmTook, err)
	}
	var credited struct {
		Postings int64
		Exact    bool
	}
	total := int64(outputs) * paid
	if err := db.Raw(`
		SELECT count(*) AS postings, COALESCE(sum(posting.amount) = ?::numeric, false) AS exact
		  FROM ledger_postings AS posting
		  JOIN chain_effects AS effect ON effect.id = posting.chain_effect_id
		 WHERE effect.blockchain_id = ? AND effect.wallet_id IS NOT NULL`,
		fmt.Sprintf("%d.%08d", total/100_000_000, total%100_000_000), blockchainID).Scan(&credited).Error; err != nil {
		t.Fatal(err)
	}
	t.Logf("one transaction of %d customer outputs, %d more wallets on the network: committed in %s (%s run, "+
		"%s lease), confirmed in %s of its %s run", outputs, bitcoinUnpaidWallets, writeTook.Round(time.Millisecond),
		bitcoinLiveRun, bitcoinLease, confirmTook.Round(time.Millisecond), bitcoinConfirmationRun)
	if credited.Postings != int64(outputs) || !credited.Exact {
		t.Fatalf("confirmed postings %+v, want %d customers of %d sat each", credited, outputs, paid)
	}
	// What the transaction pays, not the network's wallets, bounds each: an eighth of the run at full size.
	if limit := bitcoinLiveRun * time.Duration(outputs) / bitcoinWidestPayment / 8; writeTook > max(limit, 5*time.Second) {
		t.Errorf("the block's commit took %s, past %s for %d outputs", writeTook, max(limit, 5*time.Second), outputs)
	}
	if limit := bitcoinConfirmationRun * time.Duration(outputs) / bitcoinWidestPayment / 8; confirmTook > max(limit, 5*time.Second) {
		t.Errorf("the confirmation took %s, past %s for %d outputs", confirmTook, max(limit, 5*time.Second), outputs)
	}
}
