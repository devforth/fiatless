package confirmationworker

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

// Every statement db sends waits delay first, as a database across a network adds a round trip to each: a spin, as
// sleeps this short round up.
func slowStatements(t *testing.T, db *gorm.DB, delay time.Duration) {
	t.Helper()
	wait := func(*gorm.DB) {
		for until := time.Now().Add(delay); time.Now().Before(until); {
		}
	}
	callbacks := db.Callback()
	for _, err := range []error{
		callbacks.Create().Before("gorm:create").Register("test:round_trip", wait),
		callbacks.Query().Before("gorm:query").Register("test:round_trip", wait),
		callbacks.Update().Before("gorm:update").Register("test:round_trip", wait),
		callbacks.Delete().Before("gorm:delete").Register("test:round_trip", wait),
		callbacks.Row().Before("gorm:row").Register("test:round_trip", wait),
		callbacks.Raw().Before("gorm:raw").Register("test:round_trip", wait),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
}

// R29-SCALE-REWIND-LEASE with the real writer and projector, on a database a quarter of a millisecond a statement away:
// the projector takes back 600 deposits to a customer in 12 statements each, 2 to 5 s. Leased by the 1,200 events
// alone, 1.5 s here, the rewind was cut on every run and the network never passed the reorg (2,000 at 0.5 ms with the
// live 15 s lease: 18-20 s).
func TestARewindOfDepositsOnADatabaseAcrossANetworkFinishesInItsFirstRun(t *testing.T) {
	testutil.Budget(t)
	f := seedEVMCustomersOn(t, "97")
	var payload []chainevm.Observation
	for index := range 600 {
		payload = append(payload, chainevm.Observation{From: f.stranger, To: new(f.customerA), ValueAtomic: "1",
			TxHash: fmt.Sprintf("0x%064x", 0x5104000+index), TransactionIndex: uint64(index),
			FeeAtomic: "21000000000000", Input: "0x", Succeeded: true})
	}
	node := &forkingNode[chainevm.Observation]{tip: 10, fork: "a", at: map[string]uint64{"a": 12, "b": 13},
		payload: payload, stamp: stampEVM, prefix: "0x", started: time.Now().UTC().Add(-time.Hour).Truncate(time.Second)}
	runtime := runtimeConnection(t, f.db)
	decoder, err := chainevm.NewDecoder(chainevm.Asset{ChainAssetID: f.native, Decimals: 18},
		map[string]chainevm.Asset{f.contract: {ChainAssetID: f.token, Decimals: 6}})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := canonical.NewWriter(runtime, f.addressMode())
	if err != nil {
		t.Fatal(err)
	}
	processor, err := NewProcessor(runtime, "slow-rewind")
	if err != nil {
		t.Fatal(err)
	}
	scanner, err := scan.NewScanner[chainevm.Observation](runtime, scan.Envelopes[chainevm.Observation](node), decoder,
		writer, scan.Config{
			Stream: chainevm.Stream, BlockchainID: f.blockchainID, AllowlistRevision: 1, Owner: "slow-rewind",
			Provider: "bsc-node", LeaseDuration: 2 * time.Second, CleanupTimeout: 500 * time.Millisecond,
			MaxReorgDepth: 64, ReorgProjector: processor, AddressMode: canonical.AddressCaseInsensitive,
		})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Provision(context.Background()); err != nil {
		t.Fatalf("provision: %v", err)
	}
	node.move("a", 12)
	step := func() (scan.Result, error) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		return scanner.RunOnce(ctx)
	}
	for written := false; !written; {
		result, err := step()
		if err != nil || result.Outcome != scan.OutcomeBlock {
			t.Fatalf("the blocks up to the deposits': %+v, %v", result, err)
		}
		written = result.NextPosition > 12
	}
	slowStatements(t, runtime, 250*time.Microsecond)
	node.move("b", 13)
	started := time.Now()
	result, err := step()
	if err != nil || result.Outcome != scan.OutcomeRewound {
		t.Fatalf("the rewind of 600 deposits on a database 0.25 ms away, after %s: %+v, %v; want it rewound in its "+
			"first run", time.Since(started).Round(time.Millisecond), result, err)
	}
	var reverted int64
	if err := f.db.Raw(`SELECT count(*) FROM chain_transactions WHERE blockchain_id = ? AND state = 'reverted'`,
		f.blockchainID).Row().Scan(&reverted); err != nil {
		t.Fatal(err)
	}
	if reverted != 600 {
		t.Fatalf("%d transactions reverted, want the 600 deposits", reverted)
	}
	t.Logf("rewound 600 deposits in %s", time.Since(started).Round(time.Millisecond))
}
