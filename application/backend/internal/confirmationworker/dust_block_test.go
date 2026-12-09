package confirmationworker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeconfig"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/pkg/chainhash"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Blocks from 12 on belong to fork a or, once switched, to fork b; each fork carries the payload in one block.
type forkingNode[O any] struct {
	mu      sync.Mutex
	tip     uint64
	fork    string
	at      map[string]uint64
	payload []O
	stamp   func(O, string, uint64) O
	prefix  string
	// When set, block hashes take this family's spelling (pkg/chainhash), as its source writes them, not prefix + hex.
	protocol chainhash.Protocol
	started  time.Time
}

func (n *forkingNode[O]) hash(position uint64) string {
	value := position + 0xa0a0000
	if n.fork == "b" && position >= 12 {
		value = position + 0xb0b0000
	}
	if n.protocol != "" {
		hash, _ := chainhash.Block(n.protocol, fmt.Sprintf("%064x", value))
		return hash
	}
	return fmt.Sprintf("%s%064x", n.prefix, value)
}

func (n *forkingNode[O]) envelope(position uint64) scan.BlockEnvelope[O] {
	envelope := scan.BlockEnvelope[O]{Position: position, Hash: n.hash(position), ParentHash: n.hash(position - 1),
		BlockTime: n.started.Add(time.Duration(position) * 3 * time.Second)}
	if position == n.at[n.fork] {
		for _, observation := range n.payload {
			envelope.Observations = append(envelope.Observations, n.stamp(observation, envelope.Hash, position))
		}
	}
	return envelope
}

func (n *forkingNode[O]) Heads(context.Context) (scan.Heads, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return scan.Heads{Observed: scan.Head{Position: n.tip, Hash: n.hash(n.tip)}, ObservedAt: time.Now().UTC()}, nil
}

func (n *forkingNode[O]) Header(_ context.Context, position uint64) (scan.BlockHeader, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if position > n.tip {
		return scan.BlockHeader{}, fmt.Errorf("no block %d yet", position)
	}
	return n.envelope(position).Header(), nil
}

func (n *forkingNode[O]) Block(_ context.Context, position uint64) (scan.BlockEnvelope[O], error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if position > n.tip {
		return scan.BlockEnvelope[O]{}, fmt.Errorf("no block %d yet", position)
	}
	return n.envelope(position), nil
}

func (n *forkingNode[O]) move(fork string, tip uint64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.fork, n.tip = fork, tip
}

// Live runs, as the task makes them, until next_position passes position; fails naming every run when they run out.
func runPast(
	t *testing.T, db *gorm.DB, blockchainID uuid.UUID, stream string, position uint64, runs int,
	run func() (scan.DrainResult, error), leaseWait time.Duration,
) {
	t.Helper()
	next := func() int64 {
		var value int64
		if err := db.Raw(`SELECT next_position FROM chain_sync_checkpoints WHERE blockchain_id = ? AND stream = ?`,
			blockchainID, stream).Row().Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	var report []string
	for attempt := 1; attempt <= runs; attempt++ {
		started := time.Now()
		result, err := run()
		report = append(report, fmt.Sprintf("run %d: %s, %d steps, next_position %d, err %.300v", attempt,
			time.Since(started).Round(time.Millisecond), result.Steps, next(), err))
		if next() > int64(position) {
			t.Logf("block %d committed: %s", position, strings.Join(report, "; "))
			return
		}
		if errors.Is(err, scan.ErrStepInterrupted) {
			time.Sleep(leaseWait)
		}
	}
	t.Fatalf("block %d never committed: %s", position, strings.Join(report, "; "))
}

// The live scanner on an eip155 network as the BSC live task runs it: an 8 s run that starts no step after 3 s.
func bscScanner(t *testing.T, f evmCustomers, node scan.EnvelopeSource[chainevm.Observation]) (*scan.Scanner[chainevm.Observation], func() (scan.DrainResult, error)) {
	t.Helper()
	return bscScannerOn(t, runtimeConnection(t, f.db), f, node)
}

// The same on a connection of the caller's, which also projects its reorgs.
func bscScannerOn(t *testing.T, runtime *gorm.DB, f evmCustomers, node scan.EnvelopeSource[chainevm.Observation]) (*scan.Scanner[chainevm.Observation], func() (scan.DrainResult, error)) {
	t.Helper()
	decoder, err := chainevm.NewDecoder(chainevm.Asset{ChainAssetID: f.native, Decimals: 18},
		map[string]chainevm.Asset{f.contract: {ChainAssetID: f.token, Decimals: 6}})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := canonical.NewWriter(runtime, f.addressMode())
	if err != nil {
		t.Fatal(err)
	}
	processor, err := NewProcessor(runtime, "bsc-live")
	if err != nil {
		t.Fatal(err)
	}
	scanner, err := scan.NewScanner[chainevm.Observation](runtime, scan.Envelopes[chainevm.Observation](node), decoder, writer, scan.Config{
		Stream: chainevm.Stream, BlockchainID: f.blockchainID, AllowlistRevision: 1, Owner: "bsc-live",
		Provider: "bsc-node", LeaseDuration: runtimeconfig.DefaultScannerLeaseDuration,
		CleanupTimeout: runtimeconfig.DefaultScannerCleanupTimeout, MaxReorgDepth: 64, ReorgProjector: processor,
		AddressMode: canonical.AddressCaseInsensitive,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Provision(context.Background()); err != nil {
		t.Fatalf("provision: %v", err)
	}
	return scanner, func() (scan.DrainResult, error) {
		ctx, cancel := context.WithTimeout(context.Background(), runtimeconfig.DefaultScannerDrainTimeout)
		defer cancel()
		return scan.DrainWithin(ctx, scanner, runtimeconfig.DefaultLiveDrainMaxSteps, runtimeconfig.BSCScannerPollInterval)
	}
}

const bscLeaseWait = runtimeconfig.DefaultScannerLeaseDuration - runtimeconfig.DefaultScannerDrainTimeout + time.Second

func stampEVM(observation chainevm.Observation, hash string, position uint64) chainevm.Observation {
	observation.BlockHash, observation.BlockNumber = hash, position
	return observation
}

// Set by race_detector_test.go.
var raceDetector bool

// The race detector slows the write's Go side several times over: its runs check races on a sixth of the dust.
// n in the budget run (a sixth under the race detector); 20 in the ordinary suite, which runs only the copies.
func dustCount(n int) int {
	switch {
	case os.Getenv(testutil.BudgetTestsEnv) != "1":
		return min(n, 20)
	case raceDetector:
		return n / 6
	}
	return n
}

// One outside multi-send paying the treasury, an address every payout publishes, 9000 times 1 unit of a listed token.
func evmDust(f evmCustomers) chainevm.Observation {
	logs := make([]chainevm.LogObservation, 0, dustCount(9000))
	for index := 0; index < dustCount(9000); index++ {
		logs = append(logs, erc20TransferLog(uint64(index), f.contract, f.caller, f.treasury, 1))
	}
	return chainevm.Observation{From: f.stranger, To: new(f.caller), ValueAtomic: "0", Logs: logs,
		TxHash: fmt.Sprintf("0x%064x", 0xd057), FeeAtomic: "21000000000000", Input: "0x", Succeeded: true}
}

func TestADustBlockToTheTreasuryCommitsInsideTheBSCRun(t *testing.T) {
	testutil.Budget(t)
	f := seedEVMCustomersOn(t, "97")
	node := &forkingNode[chainevm.Observation]{tip: 10, fork: "a", at: map[string]uint64{"a": 12},
		payload: []chainevm.Observation{evmDust(f)}, stamp: stampEVM, prefix: "0x",
		started: time.Now().UTC().Add(-time.Hour).Truncate(time.Second)}
	_, run := bscScanner(t, f, node)
	node.move("a", 15)
	runPast(t, f.db, f.blockchainID, chainevm.Stream, 12, 6, run, bscLeaseWait)
}

// A reorg reverts the dust transaction and the next fork includes it again: every stored event is reconciled.
func TestADustTransactionReincludedAfterAReorgCommitsInsideTheBSCRun(t *testing.T) {
	testutil.Budget(t)
	f := seedEVMCustomersOn(t, "97")
	node := &forkingNode[chainevm.Observation]{tip: 10, fork: "a", at: map[string]uint64{"a": 12, "b": 13},
		payload: []chainevm.Observation{evmDust(f)}, stamp: stampEVM, prefix: "0x",
		started: time.Now().UTC().Add(-time.Hour).Truncate(time.Second)}
	_, run := bscScanner(t, f, node)
	node.move("a", 15)
	runPast(t, f.db, f.blockchainID, chainevm.Stream, 12, 6, run, bscLeaseWait)
	node.move("b", 16)
	runPast(t, f.db, f.blockchainID, chainevm.Stream, 13, 6, run, bscLeaseWait)

	var state struct {
		State     string
		Position  int64
		Canonical int64
		Elsewhere int64
	}
	if err := f.db.Raw(`
		SELECT payment.state, payment.inclusion_position AS position,
		       count(*) FILTER (WHERE event.status = 'canonical' AND event.block_hash = payment.inclusion_block_hash)
		           AS canonical,
		       count(*) FILTER (WHERE event.status <> 'canonical' OR event.block_hash <> payment.inclusion_block_hash)
		           AS elsewhere
		  FROM chain_transactions AS payment JOIN chain_events AS event ON event.chain_transaction_id = payment.id
		 WHERE payment.blockchain_id = ? AND payment.tx_hash = ?
		 GROUP BY payment.state, payment.inclusion_position`, f.blockchainID, fmt.Sprintf("0x%064x", 0xd057)).
		Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	if events := int64(dustCount(9000)) + 1; state.State == "reverted" || state.Position != 13 ||
		state.Canonical != events || state.Elsewhere != 0 {
		t.Fatalf("the re-included dust transaction: %+v, want included at 13 with its %d events canonical there",
			state, events)
	}
}

// A full BSC block of ordinary traffic: 2000 transfers between outsiders and 600 deposits to our customers.
func TestAnHonestFullBlockCommitsWellInsideTheBSCRun(t *testing.T) {
	testutil.Budget(t)
	f, traffic := honestFullBlock(t)
	node := &forkingNode[chainevm.Observation]{tip: 10, fork: "a", at: map[string]uint64{"a": 12}, payload: traffic,
		stamp: stampEVM, prefix: "0x", started: time.Now().UTC().Add(-time.Hour).Truncate(time.Second)}
	scanner, _ := bscScanner(t, f, node)
	node.move("a", 11)
	if _, err := scan.Drain(context.Background(), scanner, 32); err != nil {
		t.Fatal(err)
	}
	node.move("a", 12)
	ctx, cancel := context.WithTimeout(context.Background(), runtimeconfig.DefaultScannerDrainTimeout)
	defer cancel()
	started := time.Now()
	result, err := scanner.RunOnce(ctx)
	elapsed := time.Since(started)
	if err != nil || result.Outcome != scan.OutcomeBlock || result.NextPosition != 13 {
		t.Fatalf("the full block: %+v, err %v", result, err)
	}
	if elapsed > runtimeconfig.DefaultScannerDrainTimeout/2 {
		t.Errorf("the full block took %s of the run's %s", elapsed, runtimeconfig.DefaultScannerDrainTimeout)
	}
	var stored struct{ Payments, Visible, Named int64 }
	if err := f.db.Raw(`
		SELECT count(*) AS payments,
		       count(*) FILTER (WHERE EXISTS (SELECT 1 FROM ledger_chain_transaction_roles AS role
		                                       WHERE role.chain_transaction_id = payment.id AND role.role = 'deposit'))
		           AS visible,
		       (SELECT count(*) FROM chain_effects WHERE blockchain_id = ? AND wallet_id IS NOT NULL) AS named
		  FROM chain_transactions AS payment WHERE payment.blockchain_id = ?`, f.blockchainID, f.blockchainID).
		Scan(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if stored.Payments != 600 || stored.Visible != 600 || stored.Named != 600 {
		t.Fatalf("the full block stored %+v, want the 600 deposits, each visible with its credit named", stored)
	}
}

// n customer addresses, 0x<prefix>..01 on, each asking for the assets; another prefix seeds another set.
func seedCustomers(t *testing.T, f evmCustomers, prefix string, n int, assets ...uuid.UUID) []string {
	t.Helper()
	var meta uuid.UUID
	if err := f.db.Raw(`SELECT id FROM wallet_meta WHERE blockchain_id = ?`, f.blockchainID).Row().Scan(&meta); err != nil {
		t.Fatal(err)
	}
	customers := make([]string, n)
	for index := range customers {
		customers[index] = common.HexToAddress(fmt.Sprintf("0x%s%038x", prefix, index+1)).Hex()
	}
	addresses := "{" + strings.Join(customers, ",") + "}"
	mustExec(t, f.db, `
		WITH made AS (
		    INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		    SELECT gen_random_uuid(), address, ?, base + ordinality::int, 'm/44''/60''/0''/0/' || (base + ordinality),
		           now(), now()
		      FROM unnest(?::text[]) WITH ORDINALITY AS address,
		           (SELECT GREATEST(max(derivation_index), 1000) AS base FROM wallets WHERE meta_id = ?) AS seeded
		    RETURNING id, address)
		INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id,
		    actual_address_type, address, status, requested_by)
		SELECT made.id, ?, made.id, 'full-' || made.address, 'evm_hex', made.address, 'active',
		       'full-block-test'
		  FROM made`, meta, addresses, meta, f.blockchainID)
	requested := make([]string, len(assets))
	for index, asset := range assets {
		requested[index] = asset.String()
	}
	mustExec(t, f.db, `
		INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id)
		SELECT deposit.id, deposit.blockchain_id, asset
		  FROM deposit_wallets AS deposit CROSS JOIN unnest(?::uuid[]) AS asset
		 WHERE deposit.address = ANY(?::text[])`, "{"+strings.Join(requested, ",")+"}", addresses)
	return customers
}

// The block's traffic and its 600 customers, each asking for ether and the token; statistics are taken before it.
func honestFullBlock(t *testing.T) (evmCustomers, []chainevm.Observation) {
	t.Helper()
	f := seedEVMCustomersOn(t, "97")
	customers := seedCustomers(t, f, "c5", 600, f.native, f.token)
	mustExec(t, f.db, `ANALYZE`)

	var traffic []chainevm.Observation
	for index := 0; index < 2600; index++ {
		observation := chainevm.Observation{TxHash: fmt.Sprintf("0x%064x", 0xf0000+index), TransactionIndex: uint64(index),
			From: fmt.Sprintf("0x%040x", 0x5000+index%300), ValueAtomic: "0", FeeAtomic: "21000000000000", Input: "0x",
			Succeeded: true}
		switch {
		case index < 2000:
			observation.To, observation.ValueAtomic = new(fmt.Sprintf("0x%040x", 0x9000+index)), "1000000000000000"
		case index < 2400:
			observation.To = new(f.contract)
			observation.Logs = []chainevm.LogObservation{
				erc20TransferLog(uint64(index), f.contract, observation.From, customers[index-2000], 5_000_000)}
		default:
			observation.To, observation.ValueAtomic = new(strings.ToLower(customers[index-2000])), "20000000000000000"
		}
		traffic = append(traffic, observation)
	}
	return f, traffic
}

// One TRC-20 multi-send paying the Tron treasury 40000 times, through Tron's 60 s live run and 90 s lease.
func TestATRC20MultiSendToTheTronTreasuryCommitsInsideTheTronRun(t *testing.T) {
	testutil.Budget(t)
	f := seedTronUnrequested(t)
	_, treasuryTopic := tronAddress(t, 0x70)
	writeTronMultiSend(t, f, slices.Repeat([]string{treasuryTopic}, dustCount(40000)))
}

// One TRC-20 multi-send paying each topic's address 1 unit, written by the live scanner as Tron's runs make it; its hash.
func writeTronMultiSend(t *testing.T, f tronUnrequested, topics []string) string {
	t.Helper()
	logs := make([]chaintron.LogObservation, 0, len(topics))
	for index, topic := range topics {
		logs = append(logs, chaintron.LogObservation{ContractAddress: f.contract, LogIndex: uint64(index),
			Data: fmt.Sprintf("0x%064x", 1), Topics: []string{chaintron.TRC20TransferTopic, f.strangerTopic, topic}})
	}
	contract, hash := f.contract, fmt.Sprintf("%064x", 0xd057)
	node := &forkingNode[chaintron.Observation]{tip: 10, fork: "a", at: map[string]uint64{"a": 12},
		payload: []chaintron.Observation{{ContractType: chaintron.ContractTypeTriggerSmart, From: f.stranger,
			To: &contract, ValueSun: "0", FeeSun: "0", Succeeded: true, Logs: logs, TxHash: hash}},
		stamp: func(observation chaintron.Observation, hash string, position uint64) chaintron.Observation {
			observation.BlockHash, observation.BlockNumber = hash, position
			return observation
		},
		started: time.Now().UTC().Add(-time.Hour).Truncate(time.Second)}
	runtime := runtimeConnection(t, f.db)
	writer, err := canonical.NewWriter(runtime, canonical.WithAddressMode(f.blockchainID, canonical.AddressExact))
	if err != nil {
		t.Fatal(err)
	}
	processor, err := NewProcessor(runtime, "tron-live")
	if err != nil {
		t.Fatal(err)
	}
	const lease = 90 * time.Second
	scanner, err := scan.NewScanner[chaintron.Observation](runtime, scan.Envelopes[chaintron.Observation](node), f.decoder, writer, scan.Config{
		Stream: chaintron.Stream, BlockchainID: f.blockchainID, AllowlistRevision: 1, Owner: "tron-live",
		Provider: "tron-grpc", LeaseDuration: lease, MaxReorgDepth: 64, ReorgProjector: processor,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Provision(context.Background()); err != nil {
		t.Fatalf("provision: %v", err)
	}
	node.move("a", 15)
	runPast(t, f.db, f.blockchainID, chaintron.Stream, 12, 2, func() (scan.DrainResult, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		return scan.Drain(ctx, scanner, 60)
	}, 0)
	return hash
}
