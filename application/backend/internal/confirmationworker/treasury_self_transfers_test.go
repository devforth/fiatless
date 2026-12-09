package confirmationworker

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// R19B-M1: 1 unit to the counted treasury beside 5,000 self-transfers, with 5,000 customer addresses on the network:
// it and the deposit behind it confirm in the first EVM run, and only the treasury's unit posts.
func TestTreasuryDustBesideSelfTransfersConfirmsInTheFirstEVMRun(t *testing.T) {
	testutil.Budget(t)
	f := seedEVMCustomersOn(t, "97")
	n := dustCount(5000)
	seedCustomers(t, f, "c3", n, f.native, f.token)
	mustExec(t, f.db, `INSERT INTO treasury_funding_gates (blockchain_id, chain_asset_id, opened_position)
		VALUES (?, ?, 5)`, f.blockchainID, f.token)
	// Production's autovacuum keeps statistics on the customers; the payment itself is fresh.
	mustExec(t, f.db, `ANALYZE`)
	other := "0x" + strings.Repeat("6f", 20)
	logs := []chainevm.LogObservation{erc20TransferLog(0, f.contract, f.stranger, f.treasury, 1)}
	for index := 1; index <= n; index++ {
		logs = append(logs, erc20TransferLog(uint64(index), f.contract, f.stranger, other, 1))
	}
	dust := chainevm.Observation{From: f.stranger, To: new(f.caller), ValueAtomic: "0", Logs: logs,
		TxHash: fmt.Sprintf("0x%064x", 0xd057), FeeAtomic: "21000000000000", Input: "0x", Succeeded: true}
	deposit := chainevm.Observation{From: f.stranger, To: new(f.contract), ValueAtomic: "0",
		Logs:   []chainevm.LogObservation{erc20TransferLog(0, f.contract, f.stranger, f.customerB, 5_000_000)},
		TxHash: fmt.Sprintf("0x%064x", 0x9090), FeeAtomic: "21000000000000", Input: "0x", Succeeded: true}
	node := &forkingNode[chainevm.Observation]{tip: 10, fork: "a", at: map[string]uint64{"a": 12},
		payload: []chainevm.Observation{dust}, stamp: stampEVM, prefix: "0x",
		started: time.Now().UTC().Add(-time.Hour).Truncate(time.Second)}
	_, run := bscScanner(t, f, node)
	node.move("a", 12)
	runPast(t, f.db, f.blockchainID, chainevm.Stream, 12, 6, run, bscLeaseWait)
	node.carry(13, 15, deposit)
	runPast(t, f.db, f.blockchainID, chainevm.Stream, 14, 6, run, bscLeaseWait)
	// Production's autovacuum keeps statistics.
	mustExec(t, f.db, `ANALYZE`)
	processor, err := NewProcessor(runtimeConnection(t, f.db), "treasury-self-transfers")
	if err != nil {
		t.Fatal(err)
	}
	confirmWithin(t, evmConfirmation(processor, f.blockchainID), 1, func() bool {
		return postedFor(t, f.db, f.blockchainID, dust.TxHash).State == "confirmed" &&
			postedFor(t, f.db, f.blockchainID, deposit.TxHash).State == "confirmed"
	})
	if got := postedFor(t, f.db, f.blockchainID, dust.TxHash); got.Roots != 1 || got.Effects != 1 {
		t.Fatalf("the outsider's payment posted %+v, want the treasury's unit alone", got)
	}
	if got := postedFor(t, f.db, f.blockchainID, deposit.TxHash); got.Roots != 1 || got.Effects != 1 {
		t.Fatalf("the deposit behind it posted %+v, want its one effect once", got)
	}
}

// EVM stores effect addresses lowercase and our wallets in EIP-55: the branch finds our other address by its folded
// spelling, so a tracked address of ours posts its debit in a move to the treasury.
func TestTheBranchFindsAnEIP55AddressOfOursByItsLowercaseEffects(t *testing.T) {
	t.Parallel()
	network := evmTreasury
	network.ours = "0x52908400098527886E0F7030069857D2E4169EE7"
	f := seedTreasuryNetwork(t, network)
	f.network.ours = strings.ToLower(network.ours)
	f.track(t, 10, "2")
	move, _ := f.record(t, treasuryTransaction{position: 30, effects: []treasuryEffect{
		{address: f.network.ours, amount: "-2"}, {address: f.network.treasury, amount: "2"},
	}})
	f.drain(t)
	f.readTreasury(t, f.assetID, 50, "2")
	if _, err := f.countTreasury(t, f.assetID, 50, "2"); err != nil {
		t.Fatalf("count: %v", err)
	}
	f.drain(t)
	if got, want := f.posted(t, move), []string{f.network.ours + " debit 2"}; !slices.Equal(got, want) {
		t.Fatalf("postings of the move = %q, want our address's debit %q", got, want)
	}
}

// The same on Tron, whose base58 addresses compare exactly: with 20,000 customer addresses the payment confirms
// within a quarter of one Tron run, which ends caught up instead of spent on it.
func TestTreasuryDustBesideSelfTransfersConfirmsEarlyInATronRun(t *testing.T) {
	testutil.Budget(t)
	f := seedTronUnrequested(t)
	seedTronCustomers(t, f, dustCount(20000))
	mustExec(t, f.db, `INSERT INTO treasury_funding_gates (blockchain_id, chain_asset_id, opened_position)
		VALUES (?, ?, 5)`, f.blockchainID, f.token)
	_, other := tronAddress(t, 0x6f)
	hash := writeTronMultiSend(t, f,
		append([]string{f.topics["treasury"]}, slices.Repeat([]string{other}, dustCount(10000))...))
	mustExec(t, f.db, `ANALYZE`)
	processor, err := NewProcessor(runtimeConnection(t, f.db), "tron-treasury-self-transfers")
	if err != nil {
		t.Fatal(err)
	}
	const tronRun = 60 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), tronRun)
	defer cancel()
	started := time.Now()
	result, err := Drain(ctx, processor, f.blockchainID, chaintron.Stream, 200)
	if took := time.Since(started); err != nil || result.Disposition != DrainCaughtUp || took > tronRun/4 {
		t.Fatalf("one Tron run: %+v in %s, err %v; want it caught up within a quarter of the run", result,
			took.Round(time.Millisecond), err)
	}
	if got := postedFor(t, f.db, f.blockchainID, hash); got.State != "confirmed" || got.Roots != 1 || got.Effects != 1 {
		t.Fatalf("the outsider's payment is %+v, want it confirmed with the treasury's unit alone posted", got)
	}
}
