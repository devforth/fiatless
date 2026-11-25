package evmsweep

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatless/internal/chainsync/scan"
	solanaruntime "fiatless/internal/chainsync/solana/runtime"
	"fiatless/internal/chainsync/tron"
	xrplruntime "fiatless/internal/chainsync/xrpl/runtime"
	"fiatless/internal/confirmationworker"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	tronaddress "fiatless/pkg/blockchains/tron/address"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// recordingTronBroadcaster keeps every wire the lane hands the node, then answers as the stub does.
type recordingTronBroadcaster struct {
	mu    sync.Mutex
	inner *stubTronBroadcaster
	wires [][]byte
}

func (r *recordingTronBroadcaster) BroadcastRaw(ctx context.Context, wire []byte) (bool, string, error) {
	r.mu.Lock()
	r.wires = append(r.wires, append([]byte(nil), wire...))
	r.mu.Unlock()
	return r.inner.BroadcastRaw(ctx, wire)
}

// count splits the sends into this wire's and every other.
func (r *recordingTronBroadcaster) count(wire []byte) (same, other int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, sent := range r.wires {
		if bytes.Equal(sent, wire) {
			same++
		} else {
			other++
		}
	}
	return same, other
}

func signedWire(t *testing.T, db *gorm.DB, executionID uuid.UUID) []byte {
	t.Helper()
	var wire []byte
	if err := db.Raw(`SELECT signed_transaction_bytes FROM evm_sweep_signed_transaction_intents
		WHERE evm_sweep_leg_execution_id = ?`, executionID).Row().Scan(&wire); err != nil || len(wire) == 0 {
		t.Fatalf("read the leg's signed bytes: %v (%d bytes)", err, len(wire))
	}
	return wire
}

// sweepReport is one line per leg, for the log of a failing run.
func sweepReport(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) string {
	t.Helper()
	var rows []struct {
		ID, Kind, Status, Reason, Item, Skip, Hold, Release, Cases string
		Settles                                                    int64
	}
	if err := db.Raw(`
		SELECT left(execution.id::text, 8) AS id, execution.kind, execution.status,
		       COALESCE(execution.attention_reason_code, '') AS reason,
		       item.status AS item, COALESCE(item.skip_reason_code, '') AS skip,
		       reservation.status AS hold, COALESCE(reservation.release_reason_code, '') AS release,
		       COALESCE((SELECT string_agg(reconciliation.status, ',') FROM evm_sweep_reconciliation_cases AS reconciliation
		                  WHERE reconciliation.evm_sweep_leg_execution_id = execution.id), '') AS cases,
		       (SELECT count(*) FROM evm_sweep_fee_settlements AS settlement
		         WHERE settlement.evm_sweep_leg_execution_id = execution.id) AS settles
		  FROM evm_sweep_leg_executions AS execution
		  JOIN evm_sweep_items AS item ON item.id = execution.evm_sweep_item_id
		  JOIN evm_sweep_fee_reservations AS reservation ON reservation.id = execution.fee_reservation_id
		 WHERE execution.blockchain_id = ?
		 ORDER BY execution.created_at, execution.id`, blockchainID).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for _, row := range rows {
		fmt.Fprintf(&out, "  leg %s %s %s(%s) item %s(%s) hold %s(%s) cases [%s] settlements %d\n", row.ID, row.Kind,
			row.Status, row.Reason, row.Item, row.Skip, row.Hold, row.Release, row.Cases, row.Settles)
	}
	return out.String()
}

// droppedTopUp: a TRC-20 sweep whose top-up the settle task linked while included, then a rewind dropped for good.
type droppedTopUp struct {
	*tronTRC20SweepFixture
	chain         *tronChain
	scanner       *scan.Scanner[tron.Observation]
	confirmations *confirmationworker.Processor
	recorder      *recordingTronBroadcaster
	leg           uuid.UUID
	hash          string
	wire          []byte
}

func newDroppedTopUp(t *testing.T) *droppedTopUp {
	t.Helper()
	window := tronSweepExpirationWindow
	tronSweepExpirationWindow = 2 * time.Second
	t.Cleanup(func() { tronSweepExpirationWindow = window })
	f := newTronTRC20SweepFixture(t)
	d := &droppedTopUp{tronTRC20SweepFixture: f, recorder: &recordingTronBroadcaster{inner: f.broadcaster}}
	f.worker.broadcaster = d.recorder
	deepenCountPolicy(t, f.db, f.blockchainID, 3)
	d.chain = &tronChain{blocks: map[uint64]scan.BlockEnvelope[tron.Observation]{}, head: 1}
	d.chain.blocks[1] = scan.BlockEnvelope[tron.Observation]{
		Position: 1, Hash: f.text(t, `SELECT block_hash FROM chain_blocks WHERE id = ?`, f.blockID),
		ParentHash: f.seed.blockHash(t, "cd"), BlockTime: time.Now().UTC(),
	}
	var err error
	if d.confirmations, err = confirmationworker.NewProcessor(f.db, "tron-confirmations"); err != nil {
		t.Fatal(err)
	}
	d.scanner = tronCanonicalScanner(t, f, d.chain, d.confirmations)
	for range 3 {
		d.chain.mine(t, "aa")
	}
	scanAll(t, d.scanner)
	f.reserve(t)
	d.hash = f.broadcastNext(t, "gas_top_up")
	d.leg = uuid.MustParse(f.text(t, `SELECT id::text FROM evm_sweep_leg_executions WHERE blockchain_id = ?
		AND kind = 'gas_top_up'`, f.blockchainID))
	d.wire = signedWire(t, f.db, d.leg)
	d.chain.mine(t, "aa", d.topUp(d.hash, f.deposit.Address()))
	scanAll(t, d.scanner)
	if err := f.worker.SettleNext(context.Background()); err != nil {
		t.Fatalf("link the included top-up: %v", err)
	}
	if got := f.scalar(t, `SELECT count(*) FROM evm_sweep_transaction_links WHERE evm_sweep_leg_execution_id = ?`,
		d.leg); got != 1 {
		t.Fatalf("premise: %d links to the included top-up, want the settle task's one", got)
	}
	d.chain.forkAbove(d.chain.head - 1)
	d.chain.mine(t, "bb")
	d.chain.mine(t, "bb")
	if rewound, err := d.scanner.RunOnce(context.Background()); err != nil || rewound.Outcome != scan.OutcomeRewound {
		t.Fatalf("the scanner's rewind = %+v, %v", rewound, err)
	}
	if got := d.linkedState(t); got != "reverted" {
		t.Fatalf("premise: the dropped top-up is %q, want reverted", got)
	}
	return d
}

func (d *droppedTopUp) topUp(hash, deposit string) tron.Observation {
	return tron.Observation{
		TxHash: hash, ContractType: tron.ContractTypeTransfer, From: d.treasury.Address(), To: &deposit,
		ValueSun: fmt.Sprint(trc20FixtureTokenCeilingSun), FeeSun: "100000", Succeeded: true,
	}
}

func (d *droppedTopUp) linkedState(t *testing.T) string {
	t.Helper()
	return d.text(t, `SELECT linked.state FROM evm_sweep_transaction_links AS link
		JOIN chain_transactions AS linked ON linked.id = link.chain_transaction_id
		WHERE link.evm_sweep_leg_execution_id = ?`, d.leg)
}

func (d *droppedTopUp) confirmAll(t *testing.T) {
	t.Helper()
	for {
		err := d.confirmations.ProcessNext(context.Background(), d.blockchainID, tron.Stream)
		if errors.Is(err, confirmationworker.ErrNoTransaction) {
			return
		}
		if err != nil {
			t.Fatalf("confirm: %v", err)
		}
	}
}

// buryExpiration lets the top-up's window close on the chain's clock and buries that below the rewind depth.
func (d *droppedTopUp) buryExpiration(t *testing.T) {
	t.Helper()
	time.Sleep(2500 * time.Millisecond)
	for range 70 {
		d.chain.mine(t, "bb")
	}
	scanAll(t, d.scanner)
	d.confirmAll(t)
}

// rounds runs every lane task as scheduled and returns the failures by task and message.
func (d *droppedTopUp) rounds(t *testing.T, rounds int) map[string]int {
	t.Helper()
	failures := map[string]int{}
	for range rounds {
		for _, task := range d.worker.Tasks(TronSweepTaskConfig{PollInterval: time.Minute}) {
			if err := task.Do(context.Background()); err != nil {
				failures[task.Name+": "+err.Error()]++
			}
		}
	}
	return failures
}

// requireDroppedTopUpExpired: its hold released for the expiration, sent once, and its link claims nothing.
func (d *droppedTopUp) requireDroppedTopUpExpired(t *testing.T) {
	t.Helper()
	if state := readReleasedState(t, d.consolidationCore, d.leg); state != (releasedState{
		Execution: "expired_unsent", Item: "skipped", Hold: "released", Reason: "expired_without_inclusion",
	}) {
		t.Fatalf("the dropped top-up ended as %+v\n%s", state, sweepReport(t, d.db, d.blockchainID))
	}
	if same, _ := d.recorder.count(d.wire); same != 1 {
		t.Fatalf("the dropped top-up's bytes went out %d times in all, want once", same)
	}
	if got := d.linkedState(t); got != "reverted" {
		t.Fatalf("the dropped top-up's link now names a %q transaction", got)
	}
	if got := d.scalar(t, `
		SELECT (SELECT count(*) FROM evm_sweep_fee_settlements WHERE evm_sweep_leg_execution_id = ?)
		     + (SELECT count(*) FROM project_asset_postings AS posting
		          JOIN chain_effects AS effect ON effect.id = posting.chain_effect_id
		          JOIN chain_events AS event ON event.id = effect.event_id
		          JOIN chain_transactions AS transaction ON transaction.id = event.chain_transaction_id
		         WHERE transaction.blockchain_id = ? AND transaction.tx_hash = ?)`,
		d.leg, d.blockchainID, d.hash); got != 0 {
		t.Fatalf("the dropped top-up carries %d fee settlements and postings, want none", got)
	}
}

// The dropped top-up never settles or goes out again, expires once buried, and the wallet is swept once more.
func TestATronTopUpTheSiblingDropsExpiresAndTheWalletIsSweptOnce(t *testing.T) {
	d := newDroppedTopUp(t)
	ctx := context.Background()
	scanAll(t, d.scanner)
	d.confirmAll(t)
	d.rounds(t, 2)
	if same, other := d.recorder.count(d.wire); same != 1 || other != 0 {
		t.Fatalf("before its window closed the dropped top-up went out %d times, beside %d other wires", same, other)
	}
	requireLeg(t, d.consolidationCore, "broadcast", "active")

	d.buryExpiration(t)
	if failures := d.rounds(t, 5); len(failures) != 0 {
		t.Errorf("lane failures once the window was buried: %v", failures)
	}
	d.requireDroppedTopUpExpired(t)
	var newHash string
	if err := d.db.Raw(`SELECT intent.tx_hash FROM evm_sweep_signed_transaction_intents AS intent
		JOIN evm_sweep_leg_executions AS execution ON execution.id = intent.evm_sweep_leg_execution_id
		WHERE execution.blockchain_id = ? AND execution.kind = 'gas_top_up' AND execution.id <> ?
		  AND execution.status = 'broadcast'`, d.blockchainID, d.leg).Scan(&newHash).Error; err != nil {
		t.Fatal(err)
	}
	if _, other := d.recorder.count(d.wire); newHash == "" || other != 1 {
		t.Fatalf("the wallet was not swept again with new bytes once (new hash %q, %d new wires)\n%s",
			newHash, other, sweepReport(t, d.db, d.blockchainID))
	}

	// The new top-up lands; once ingestion posts its fee, the settle task settles it once.
	d.chain.mine(t, "bb", d.topUp(newHash, d.deposit.Address()))
	for range 4 {
		d.chain.mine(t, "bb")
	}
	for range 3 {
		scanAll(t, d.scanner)
		d.confirmAll(t)
		if err := d.worker.SettleNext(ctx); err != nil {
			t.Fatalf("settle the new top-up: %v", err)
		}
	}
	if got := d.scalar(t, `SELECT count(*) FROM evm_sweep_fee_settlements WHERE blockchain_id = ?`, d.blockchainID); got != 1 {
		t.Fatalf("%d fee settlements, want the new top-up's one\n%s", got, sweepReport(t, d.db, d.blockchainID))
	}
	if got := d.scalar(t, `SELECT count(*) FROM evm_sweep_leg_executions WHERE blockchain_id = ? AND kind = 'gas_top_up'
		AND status = 'settled'`, d.blockchainID); got != 1 {
		t.Fatalf("%d settled top-ups, want the new one", got)
	}
	d.requireDroppedTopUpExpired(t)
	if got := d.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE blockchain_id = ? AND attempt_count > 0`,
		d.blockchainID); got != 0 {
		t.Fatalf("%d items charged", got)
	}
}

// addTronTokenDeposit enrols another customer address holding amount tokens, confirmed and on the node.
func (d *droppedTopUp) addTronTokenDeposit(t *testing.T, amount int64) (*tronSweepKey, uuid.UUID) {
	t.Helper()
	key := newTronSweepKey(t)
	walletRow, depositID := uuid.New(), uuid.New()
	testutil.MustExec(t, d.db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 2, 'm/44''/195''/0''/0/2', now(), now())`, walletRow, key.Address(), d.metaID)
	testutil.MustExec(t, d.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type, address, status,
			history_sync_status, history_sync_completed_at, max_attempts, next_attempt_at, requested_by, completed_at,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, 'tron_base58check', 'tron_base58check', ?, 'active', 'completed',
			now() - interval '2 minutes', 10, NULL, ?, now() - interval '2 minutes', now() - interval '3 minutes',
			now() - interval '2 minutes')`,
		depositID, d.blockchainID, walletRow, "tron-sweep-second-"+d.suffix, key.Address(), tronSweepFixtureOwner)
	testutil.MustExec(t, d.db, `
		INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision, created_at)
		VALUES (?, ?, ?, 1, now() - interval '3 minutes')`, depositID, d.blockchainID, d.tokenAsset)
	d.creditWallet(t, walletRow, key.Address(), d.tokenAsset, fmt.Sprint(amount/1_000_000))
	d.executions.tronResolver.(tronSweepKeyring)[key.Address()] = key
	d.node.token[key.Address()] = big.NewInt(amount)
	return key, depositID
}

// landSent mines, in one block, every leg the lane has sent that the chain has not carried yet, and moves the node.
func (d *droppedTopUp) landSent(t *testing.T, mined map[string]bool) {
	t.Helper()
	var sent []struct {
		Hash   string `gorm:"column:tx_hash"`
		Kind   string `gorm:"column:kind"`
		Source string `gorm:"column:source_address"`
		Target string `gorm:"column:destination_address"`
		Value  int64  `gorm:"column:value"`
	}
	if err := d.db.Raw(`
		SELECT intent.tx_hash, execution.kind, execution.source_address, execution.destination_address,
		       (CASE WHEN execution.kind = 'gas_top_up' THEN leg.value_atomic ELSE plan.token_amount_atomic END)::bigint AS value
		  FROM evm_sweep_leg_executions AS execution
		  JOIN evm_sweep_signed_transaction_intents AS intent ON intent.evm_sweep_leg_execution_id = execution.id
		  JOIN evm_sweep_erc20_plan_legs AS leg ON leg.id = execution.erc20_plan_leg_id
		  JOIN evm_sweep_erc20_plans AS plan ON plan.id = execution.erc20_plan_id
		 WHERE execution.blockchain_id = ? AND execution.status = 'broadcast'
		 ORDER BY execution.created_at`, d.blockchainID).Scan(&sent).Error; err != nil {
		t.Fatal(err)
	}
	var block []tron.Observation
	for _, leg := range sent {
		if mined[leg.Hash] {
			continue
		}
		mined[leg.Hash] = true
		if leg.Kind == "gas_top_up" {
			observation := d.topUp(leg.Hash, leg.Target)
			observation.ValueSun = fmt.Sprint(leg.Value)
			block = append(block, observation)
			d.node.trx[leg.Target] = new(big.Int).Add(d.heldTRX(leg.Target), big.NewInt(leg.Value))
			continue
		}
		contract := trc20SweepFixtureContract
		block = append(block, tron.Observation{
			TxHash: leg.Hash, ContractType: tron.ContractTypeTriggerSmart, From: leg.Source, To: &contract,
			ValueSun: "0", FeeSun: "100000", Succeeded: true,
			Logs: []tron.LogObservation{{ContractAddress: contract, Data: fmt.Sprintf("0x%064x", leg.Value),
				Topics: []string{tron.TRC20TransferTopic, tronTopic(t, leg.Source), tronTopic(t, leg.Target)}}},
		})
		d.node.token[leg.Source] = big.NewInt(0)
	}
	d.chain.mine(t, "bb", block...)
}

func (d *droppedTopUp) heldTRX(address string) *big.Int {
	if held, ok := d.node.trx[address]; ok {
		return held
	}
	return big.NewInt(0)
}

// tronTopic is an address as a TVM log topic: 12 zero bytes, then the 20 bytes behind the 0x41 network byte.
func tronTopic(t *testing.T, address string) string {
	t.Helper()
	parsed, err := tronaddress.NewTronAddressFromBase58(address)
	if err != nil {
		t.Fatal(err)
	}
	return "0x" + strings.Repeat("0", 24) + parsed.Hex()[2:]
}

// The dropped top-up no longer holds the token's session or the treasury's lane: a second customer is swept once.
func TestADroppedLinkedTopUpNoLongerStopsTheNetworksTokenSweeps(t *testing.T) {
	d := newDroppedTopUp(t)
	d.buryExpiration(t)
	// The scanner ingests a token transfer only from a revision that lists the token, as an admission publishes it.
	testutil.WithTriggersDisabled(t, d.db, "asset_allowlist_revisions", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			UPDATE asset_allowlist_revisions AS revision
			   SET manifest = revision.manifest || jsonb_build_array(jsonb_build_object(
			           'asset_id', asset.id::text, 'asset_key', asset.asset_key, 'standard', asset.standard,
			           'amount_model', asset.amount_model, 'decimals', asset.decimals, 'identity', asset.identity)),
			       asset_count = revision.asset_count + 1
			  FROM chain_assets AS asset
			 WHERE asset.id = ? AND revision.blockchain_id = asset.blockchain_id AND revision.revision = 1`,
			d.tokenAsset)
	})
	second, secondDeposit := d.addTronTokenDeposit(t, 50_000_000)
	mined := map[string]bool{}
	failures := map[string]int{}
	settledItems := func(deposit uuid.UUID) int64 {
		return d.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE deposit_wallet_id = ? AND status = 'settled'`, deposit)
	}
	round := 0
	for ; round < 40 && (settledItems(d.depositID) == 0 || settledItems(secondDeposit) == 0); round++ {
		for task, count := range d.rounds(t, 1) {
			failures[task] += count
		}
		d.landSent(t, mined)
		scanAll(t, d.scanner)
		d.confirmAll(t)
	}
	report := sweepReport(t, d.db, d.blockchainID)
	t.Logf("after %d rounds, %d legs mined:\n%s", round, len(mined), report)
	if len(failures) != 0 {
		t.Errorf("lane failures: %v\n%s", failures, report)
	}
	d.requireDroppedTopUpExpired(t)
	for name, deposit := range map[string]uuid.UUID{"first": d.depositID, "second": secondDeposit} {
		if got := settledItems(deposit); got != 1 {
			t.Fatalf("the %s customer's tokens were swept %d times, want once\n%s", name, got, report)
		}
	}
	// One wire per signed leg, the dropped top-up's included.
	if intents, wires := d.scalar(t, `SELECT count(*) FROM evm_sweep_signed_transaction_intents WHERE blockchain_id = ?`,
		d.blockchainID), int64(len(d.recorder.wires)); wires != intents {
		t.Fatalf("%d wires for %d signed legs\n%s", wires, intents, report)
	}
	if got := d.scalar(t, `SELECT count(*) FROM evm_sweep_leg_executions WHERE blockchain_id = ? AND kind = 'token_transfer'
		AND source_address = ?`, d.blockchainID, second.Address()); got != 1 {
		t.Fatalf("%d token legs from the second customer, want one\n%s", got, report)
	}
	if doubled := d.scalar(t, `SELECT count(*) FROM (SELECT chain_effect_id FROM project_asset_postings
		WHERE chain_effect_id IS NOT NULL GROUP BY chain_effect_id HAVING count(*) > 1) AS twice`); doubled != 0 {
		t.Fatalf("%d effects posted twice", doubled)
	}
	if active := d.scalar(t, `SELECT count(*) FROM evm_sweep_fee_reservations WHERE blockchain_id = ? AND status = 'active'`,
		d.blockchainID); active != 0 {
		t.Fatalf("%d fee holds still active after both sweeps settled\n%s", active, report)
	}
}

// A broadcast leg on each family, linked while included and then reverted, with its family's horizon passed.
var droppedLinkedLegs = []struct {
	name  string
	build func(t *testing.T) (provenExpiry, string)
}{
	{"tron", func(t *testing.T) (provenExpiry, string) {
		f := newTronSweepFixture(t)
		p := provenExpiry{f.core(), TronProfile.CheckpointStream, f.laneTasks()}
		hash := p.linkThenRevert(t, f.sweepToBroadcast(t))
		f.advanceTronChain(t, "1 millisecond")
		return p, hash
	}},
	{"solana", func(t *testing.T) (provenExpiry, string) {
		f := newSolanaSweepFixture(t, models.AssetStandardNative, true)
		p := provenExpiry{f.core(), SolanaProfile.CheckpointStream, f.laneTasks()}
		hash := p.linkThenRevert(t, f.sweepToBroadcast(t))
		f.advanceChain(t, uint64(f.scalar(t, `
			SELECT last_valid_block_height FROM solana_sweep_transaction_intents WHERE blockchain_id = ?`,
			f.blockchainID))+1+solanaruntime.MaxReorgDepthCeiling)
		return p, hash
	}},
	{"xrpl", func(t *testing.T) (provenExpiry, string) {
		f := newXRPLSweepFixture(t)
		p := provenExpiry{f.core(), XRPLProfile.CheckpointStream, f.laneTasks()}
		hash := p.linkThenRevert(t, f.sweepToBroadcast(t))
		f.advanceChain(t, f.scalar(t, `
			SELECT last_ledger_sequence FROM xrpl_sweep_transaction_intents WHERE blockchain_id = ?`,
			f.blockchainID)+int64(xrplruntime.MaxReorgDepth))
		return p, hash
	}},
}

// linkThenRevert: the settle task links the included leg, then a rewind orphans its block and reverts it.
func (p provenExpiry) linkThenRevert(t *testing.T, hash string) string {
	t.Helper()
	position := p.scalar(t, `SELECT next_position FROM chain_sync_checkpoints WHERE blockchain_id = ? AND stream = ?`,
		p.blockchainID, p.stream)
	blockID := uuid.New()
	testutil.MustExec(t, p.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status, finality,
			created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'provisional', now(), now())`,
		blockID, p.blockchainID, position, p.seed.blockHash(t, "6a"), p.seed.blockHash(t, "ab"))
	testutil.MoveCheckpoint(t, p.db, p.blockchainID, p.stream, position)
	testutil.MustExec(t, p.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
			sender_address, effective_policy_id, effective_policy_version, confirmation_mode, required_confirmation_count,
			current_confirmation_count, remaining_confirmation_count, progress_percent, confirmation_calculated_at,
			scanner_stale, created_at, updated_at
		) SELECT gen_random_uuid(), ?, ?, block.id, block.position, block.block_hash, 'detected', TRUE, ?, ?, 1, 'count',
		         1, 0, 1, 0, now(), false, now(), now()
		    FROM chain_blocks AS block WHERE block.id = ?`,
		p.blockchainID, hash, p.seed.depositAddress, p.policyID, blockID)
	runLaneTask(t, p.lane, "settlement")
	if got := p.scalar(t, `SELECT count(*) FROM evm_sweep_transaction_links WHERE blockchain_id = ? AND tx_hash = ?`,
		p.blockchainID, hash); got != 1 {
		t.Fatalf("premise: %d links to the included leg, want the settle task's one", got)
	}
	testutil.MustExec(t, p.db, `UPDATE chain_blocks SET status = 'orphaned', updated_at = now() WHERE id = ?`, blockID)
	testutil.MustExec(t, p.db, `
		UPDATE chain_transactions SET state = 'reverted', inclusion_block_id = NULL, inclusion_position = NULL,
		       inclusion_block_hash = NULL, reverted_at = now(), updated_at = now()
		 WHERE blockchain_id = ? AND tx_hash = ?`, p.blockchainID, hash)
	testutil.MoveCheckpoint(t, p.db, p.blockchainID, p.stream, position-1)
	return hash
}

// On every family a link to a reverted transaction claims nothing, live or parked on a refused expiry proof.
func TestALinkedLegARewindDroppedExpiresOnEveryFamily(t *testing.T) {
	t.Parallel()
	for _, family := range droppedLinkedLegs {
		for _, parkedBefore := range []bool{false, true} {
			name := family.name + "/live"
			if parkedBefore {
				name = family.name + "/parked on a refused expiry proof"
			}
			t.Run(name, func(t *testing.T) {
				p, _ := family.build(t)
				leg := p.anyExecution(t)
				if parkedBefore {
					// What the exit writes when the guard refuses its proof.
					testutil.MustExec(t, p.db, `
						UPDATE evm_sweep_leg_executions
						   SET status = 'operator_attention', attention_reason_code = 'expiry_proof_refused',
						       attention_requested_at = clock_timestamp(),
						       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
						       updated_at = clock_timestamp()
						 WHERE id = ?`, leg)
				}
				if err := runExpiryAsRuntime(t, p); err != nil {
					t.Fatalf("the exit on a leg whose linked transaction a rewind dropped: %v", err)
				}
				if state := readReleasedState(t, p.consolidationCore, leg); state != (releasedState{
					Execution: "expired_unsent", Item: "skipped", Hold: "released", Reason: "expired_without_inclusion",
				}) {
					t.Fatalf("the leg ended as %+v", state)
				}
				// Nothing reads the link as a settlement claim afterwards.
				runLaneTask(t, p.lane, "settlement")
				runLaneTask(t, p.lane, "reconciliation")
				if got := p.scalar(t, `
					SELECT (SELECT count(*) FROM evm_sweep_fee_settlements WHERE blockchain_id = ?)
					     + (SELECT count(*) FROM evm_sweep_leg_executions WHERE id = ? AND status <> 'expired_unsent')
					     + (SELECT count(*) FROM evm_sweep_transaction_links AS link
					          JOIN chain_transactions AS linked ON linked.id = link.chain_transaction_id
					         WHERE link.evm_sweep_leg_execution_id = ? AND linked.state <> 'reverted')`,
					p.blockchainID, leg, leg); got != 0 {
					t.Fatalf("the expired leg was settled, moved or relinked (%d)", got)
				}
			})
		}
	}
}

// A re-inclusion that lands between the leg guard and the commit still cannot leave an expired leg claiming it.
func TestAnExpiredLegCannotCommitBesideALinkedTransactionThatCameBack(t *testing.T) {
	t.Parallel()
	for _, family := range droppedLinkedLegs {
		t.Run(family.name, func(t *testing.T) {
			p, hash := family.build(t)
			tx := p.db.Begin()
			defer tx.Rollback()
			expireAsTheExitDid(t, tx, p.anyExecution(t))
			testutil.MustExec(t, tx, `UPDATE chain_transactions SET state = 'detected', reverted_at = NULL,
				updated_at = clock_timestamp() WHERE blockchain_id = ? AND tx_hash = ?`, p.blockchainID, hash)
			requireSweepRefusal(t, tx.Commit().Error, "23514",
				"an expired-unsent sweep execution cannot carry a canonical transaction link")
		})
	}
}

// An exit that leaves the leg's case open cannot commit on any family.
func TestAnExpiredLegCannotKeepAnOpenCase(t *testing.T) {
	t.Parallel()
	for _, family := range provenExpiries {
		t.Run(family.name, func(t *testing.T) {
			p := family.build(t)
			tx := p.db.Begin()
			defer tx.Rollback()
			expireAsTheExitDid(t, tx, p.anyExecution(t))
			requireSweepRefusal(t, tx.Commit().Error, "23514",
				"an expired-unsent sweep execution cannot keep an open reconciliation case")
		})
	}
}

// A TRX leg linked while included, then reverted: once expired, the wallet is swept again with new bytes once.
func TestALinkedThenRevertedTRXLegExpiresAndIsSweptAgainOnce(t *testing.T) {
	t.Parallel()
	f := newTronSweepFixture(t)
	recorder := &recordingTronBroadcaster{inner: f.broadcaster}
	f.worker.broadcaster = recorder
	p := provenExpiry{f.core(), TronProfile.CheckpointStream, f.laneTasks()}
	p.linkThenRevert(t, f.sweepToBroadcast(t))
	leg := f.tronExecution(t)
	wire := signedWire(t, f.db, leg)
	f.advanceTronChain(t, "1 millisecond")
	failures := map[string]int{}
	for range 6 {
		for _, task := range f.laneTasks() {
			if err := task.Do(context.Background()); err != nil {
				failures[task.Name+": "+err.Error()]++
			}
		}
	}
	report := sweepReport(t, f.db, f.blockchainID)
	if len(failures) != 0 {
		t.Errorf("lane failures: %v\n%s", failures, report)
	}
	if state := readReleasedState(t, f.core(), leg); state != (releasedState{
		Execution: "expired_unsent", Item: "skipped", Hold: "released", Reason: "expired_without_inclusion",
	}) {
		t.Fatalf("a TRX leg linked and then reverted ended as %+v\n%s", state, report)
	}
	if same, other := recorder.count(wire); same != 1 || other != 1 {
		t.Fatalf("the old bytes went out %d times (want 1) and %d new wires (want 1)\n%s", same, other, report)
	}
}

// Cases the exit left open before this release resolve once at the upgrade; an open case of a live leg stays.
func TestTheUpgradeClosesTheCasesOfLegsThatAlreadyExpired(t *testing.T) {
	t.Parallel()
	p := provenExpiries[0].build(t)
	leg := p.anyExecution(t)
	upgrade := migrationNamed(t, "_a_linked_leg_a_rewind_dropped_expires_and_its_case_closes.up.sql")
	openCase := func() string {
		return p.text(t, `SELECT status || '/' || COALESCE(resolution_code, '') || '/' || COALESCE(resolution_actor_id, '')
			FROM evm_sweep_reconciliation_cases WHERE evm_sweep_leg_execution_id = ?`, leg)
	}
	testutil.MustExec(t, p.db, upgrade)
	if got := openCase(); got != "pending//" {
		t.Fatalf("the upgrade touched a live leg's case: %s", got)
	}
	// Written as before this release, under the barrier then in force; the upgrade restores today's.
	before := migrationNamed(t, "_signed_evm_legs_recover_from_chain_evidence.up.sql")
	start := strings.Index(before, "CREATE OR REPLACE FUNCTION public.assert_evm_sweep_broadcast_state_consistency(")
	end := strings.Index(before[max(start, 0):], "\n$$;")
	if start < 0 || end < 0 {
		t.Fatal("the barrier before this release is not in its migration")
	}
	testutil.MustExec(t, p.db, before[start:start+end+len("\n$$;")])
	tx := p.db.Begin()
	expireAsTheExitDid(t, tx, leg)
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if got := openCase(); got != "pending//" {
		t.Fatalf("premise: the expired leg's case is %s, want pending", got)
	}
	testutil.MustExec(t, p.db, upgrade)
	if got := openCase(); got != "resolved/expired_unsent/migration-103" {
		t.Fatalf("after the upgrade the expired leg's case is %s", got)
	}
}

// expireAsTheExitDid writes the exit's four rows and leaves the case open.
func expireAsTheExitDid(t *testing.T, tx *gorm.DB, leg uuid.UUID) {
	t.Helper()
	for _, write := range []string{
		`UPDATE evm_sweep_leg_executions SET status = 'expired_unsent', lease_owner = NULL, lease_acquired_at = NULL,
		        lease_expires_at = NULL, attention_reason_code = NULL, attention_requested_at = NULL,
		        updated_at = clock_timestamp() WHERE id = ?`,
		`UPDATE evm_sweep_nonce_allocations SET status = 'expired_unsent', terminal_at = clock_timestamp(),
		        updated_at = clock_timestamp() WHERE evm_sweep_leg_execution_id = ? AND nonce IS NULL AND terminal_at IS NULL`,
		`UPDATE evm_sweep_items SET status = 'skipped', skip_reason_code = 'expired_unsent', updated_at = clock_timestamp()
		  WHERE id = (SELECT evm_sweep_item_id FROM evm_sweep_leg_executions WHERE id = ?) AND status = 'reserved'`,
		`UPDATE evm_sweep_fee_reservations SET status = 'released', release_reason_code = 'expired_without_inclusion',
		        released_by = 'test', terminal_at = clock_timestamp(), updated_at = clock_timestamp()
		  WHERE id = (SELECT fee_reservation_id FROM evm_sweep_leg_executions WHERE id = ?) AND status = 'active'`,
	} {
		if result := tx.Exec(write, leg); result.Error != nil || result.RowsAffected != 1 {
			t.Fatalf("expire the leg as the exit did: rows=%d err=%v\n%s", result.RowsAffected, result.Error, write)
		}
	}
}

func migrationNamed(t *testing.T, suffix string) string {
	t.Helper()
	dir := testutil.MigrationsDir(t)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), suffix) {
			body, err := os.ReadFile(filepath.Join(dir, entry.Name()))
			if err != nil {
				t.Fatal(err)
			}
			return string(body)
		}
	}
	t.Fatalf("no migration named *%s", suffix)
	return ""
}
