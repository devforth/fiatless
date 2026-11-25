package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/confirmationworker"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	"fiatless/internal/tronoutbound"
	"fiatless/pkg/chainhash"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// A network the shared planner serves: the pilot's Tron, Ethereum (Sepolia) and BSC (testnet), then Solana and XRPL.
type newsNetwork struct {
	name    string
	chainID int64 // an EIP-155 policy names its chain by id, not by reference
	seed    consolidationSeed
}

func evmNewsSeed(name, network, reference string) consolidationSeed {
	address := func() string { return "0x" + strings.ReplaceAll(uuid.NewString(), "-", "") + "00000000" }
	return consolidationSeed{
		coinCode: name, coinName: name, symbol: strings.ToUpper(name[:3]), chainCode: "evm-" + reference,
		chainName: name, network: network, namespace: EIP155Profile.Namespace, reference: reference,
		checkpointStream: EIP155Profile.CheckpointStream, nativeDecimals: 18, signerProfile: "evm-sweep",
		coinType: 60, addressType: "evm_hex", treasuryAddress: address(), depositAddress: address(),
		owner: "balance-skip-news-test", seedCredit: "100", feeEventKind: "evm_transaction_fee",
		keyPrefix: "evm", txHashWidth: 8,
	}
}

func newsNetworks(t *testing.T) []newsNetwork {
	t.Helper()
	return []newsNetwork{
		{name: "tron", seed: consolidationSeed{
			coinCode: "trx", coinName: "Tronix", symbol: "TRX", chainCode: "tron", chainName: "Tron",
			network: string(models.TronTestnetNile), namespace: TronProfile.Namespace,
			reference: tronSweepFixtureReference, checkpointStream: TronProfile.CheckpointStream,
			nativeDecimals: 6, signerProfile: "tron-sweep", coinType: 195, addressType: "tron_base58check",
			treasuryAddress: newTronSweepKey(t).Address(), depositAddress: newTronSweepKey(t).Address(),
			owner: "balance-skip-news-test", seedCredit: "100", feeEventKind: "tron_transaction_fee",
			keyPrefix: "tron", txHashWidth: 8, feeEffectNamesWallet: true,
		}},
		{name: "ethereum", chainID: 11155111,
			seed: evmNewsSeed("ethereum", string(models.EthereumTestnetSepolia), "11155111")},
		{name: "bsc", chainID: 97, seed: evmNewsSeed("bsc", string(models.BSCTestnet), "97")},
		{name: "solana", seed: consolidationSeed{
			coinCode: "sol", coinName: "Solana", symbol: "SOL", chainCode: "solana", chainName: "Solana",
			network: string(models.SolanaDevnet), namespace: SolanaProfile.Namespace,
			reference: solanaSweepFixtureReference, checkpointStream: SolanaProfile.CheckpointStream,
			nativeDecimals: 9, signerProfile: "solana-sweep", coinType: 501, addressType: "solana_base58",
			treasuryAddress: newSolanaSweepKey(t).address, depositAddress: newSolanaSweepKey(t).address,
			owner: "balance-skip-news-test", seedCredit: "100", feeEventKind: "solana_transaction_fee",
			keyPrefix: "solana", txHashWidth: 16, feePayerIsTreasury: true,
		}},
		{name: "xrpl", seed: consolidationSeed{
			coinCode: "xrp", coinName: "XRP", symbol: "XRP", chainCode: "xrpl", chainName: "XRPL",
			network: string(models.XRPLTestnet), namespace: XRPLProfile.Namespace,
			reference: xrplSweepFixtureReference, checkpointStream: XRPLProfile.CheckpointStream,
			nativeDecimals: 6, signerProfile: "xrpl-sweep", coinType: 144, addressType: "xrpl_classic",
			treasuryAddress: newXRPLSweepKey(t).address, depositAddress: newXRPLSweepKey(t).address,
			owner: "balance-skip-news-test", seedCredit: "1000", feeEventKind: xrplFeeEventKind,
			keyPrefix: xrplEventKeyPrefix, txHashWidth: 8,
		}},
	}
}

// The native asset's planner over one deposit wallet that has received nothing yet; the lane runs as the runtime role.
type newsFixture struct {
	*consolidationCore
	runtime *gorm.DB
	planner *Store
}

func newNewsFixture(t *testing.T, network newsNetwork, minimum string) *newsFixture {
	t.Helper()
	core := seedConsolidationChain(t, network.seed)
	core.requestAsset(t, core.nativeAsset)
	policy := AssetPolicy{
		Namespace: network.seed.namespace, ChainID: network.chainID,
		AssetKey: "native", MinimumSweepAmount: minimum, RetainAmount: "0",
	}
	if network.chainID == 0 {
		policy.Reference = network.seed.reference
	}
	policies, err := NewPolicySet([]AssetPolicy{policy})
	if err != nil {
		t.Fatal(err)
	}
	runtime := runtimeLogin(t, core.db)
	planner, err := NewStore(runtime, policies)
	if err != nil {
		t.Fatal(err)
	}
	return &newsFixture{consolidationCore: core, runtime: runtime, planner: planner}
}

func (f *newsFixture) headBlock(t *testing.T) (int64, string) {
	t.Helper()
	var block struct {
		Position int64  `gorm:"column:position"`
		Hash     string `gorm:"column:block_hash"`
	}
	if err := f.db.Raw(`SELECT position, block_hash FROM chain_blocks WHERE id = ?`, f.blockID).
		Scan(&block).Error; err != nil || block.Hash == "" {
		t.Fatalf("read the head block: hash=%q err=%v", block.Hash, err)
	}
	return block.Position, block.Hash
}

// nextBlock commits the next block as the scanner does and moves the checkpoint onto it.
func (f *newsFixture) nextBlock(t *testing.T) (int64, string) {
	t.Helper()
	position, parent := f.headBlock(t)
	position++
	hash := f.seed.blockHash(t, fmt.Sprintf("%02x", 0x30+position))
	blockID := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'provisional', now(), now())`,
		blockID, f.blockchainID, position, hash, parent)
	testutil.MustExec(t, f.db, `
		UPDATE chain_sync_checkpoints
		   SET version = version + 1, next_position = ?, last_block_id = ?, last_block_hash = ?,
		       observed_position = ?, observed_hash = ?, last_successful_scan_at = now(),
		       node_heads_observed_at = now(), updated_at = now()
		 WHERE blockchain_id = ? AND stream = ?`,
		position+1, blockID, hash, position, hash, f.blockchainID, f.seed.checkpointStream)
	f.blockID = blockID
	return position, hash
}

// pendingDeposit writes an unconfirmed transfer touching the deposit wallet as the scanner does: a detected
// transaction, its provisional event and the wallet's effect, in the head block. It returns the transaction.
func (f *newsFixture) pendingDeposit(t *testing.T, assetID uuid.UUID, amount string) uuid.UUID {
	t.Helper()
	position, blockHash := f.headBlock(t)
	key := uuid.New().String()[:8]
	txHash := "0x" + strings.Repeat(key, f.seed.txHashWidth)
	if protocol := chainhash.Protocol(f.seed.keyPrefix); protocol == chainhash.Tron {
		normalized, err := chainhash.Transaction(protocol, strings.Repeat(key, f.seed.txHashWidth))
		if err != nil {
			t.Fatal(err)
		}
		txHash = normalized
	}
	txID, eventID := uuid.New(), uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, effective_policy_id, effective_policy_version,
			confirmation_mode, required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, required_position,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'detected', ?, 1, 'count', 1, 0, 1, 0, ?, now(), true, now(), now())`,
		txID, f.blockchainID, txHash, f.blockID, position, blockHash, f.policyID, position)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, event_key,
			tx_id, event_kind, source, status, finality, allowlist_revision,
			event_time, created_at, updated_at, chain_transaction_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, 'transfer', 'node', 'canonical', 'provisional', 1, now(), now(), now(), ?)`,
		eventID, f.blockchainID, f.blockID, position, blockHash, f.seed.keyPrefix+"-pending-"+key, txHash, txID)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind, created_at
		) VALUES (?, ?, ?, ?, 0, ?, ?, ?, ?::numeric, ?, 'balance_delta', now())`,
		uuid.New(), f.blockchainID, eventID, f.seed.keyPrefix+"-pending-effect-"+key, assetID,
		f.depositRowID, f.seed.depositAddress, amount, amount)
	return txID
}

// confirmAll runs the confirmation worker, as the runtime role, until it runs out of work.
func (f *newsFixture) confirmAll(t *testing.T) {
	t.Helper()
	processor, err := confirmationworker.NewProcessor(f.runtime, "balance-skip-news-test")
	if err != nil {
		t.Fatal(err)
	}
	for range 50 {
		err := processor.ProcessNext(context.Background(), f.blockchainID, f.seed.checkpointStream)
		if errors.Is(err, confirmationworker.ErrNoTransaction) {
			return
		}
		if err != nil {
			t.Fatalf("confirm: %v", err)
		}
	}
	t.Fatal("the confirmation worker never ran out of work")
}

func (f *newsFixture) transactionState(t *testing.T, txID uuid.UUID) string {
	t.Helper()
	return f.text(t, `SELECT state FROM chain_transactions WHERE id = ?`, txID)
}

// reorg rewinds the transaction's block as the scanner does: reverted, its events orphaned, in one transaction.
func (f *newsFixture) reorg(t *testing.T, txID uuid.UUID) {
	t.Helper()
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			UPDATE chain_transactions
			   SET state = 'reverted', inclusion_block_id = NULL, inclusion_position = NULL,
			       inclusion_block_hash = NULL, current_confirmation_count = 0,
			       remaining_confirmation_count = required_confirmation_count, progress_percent = 0,
			       required_position = NULL, processed_position = NULL,
			       confirmation_calculated_at = CURRENT_TIMESTAMP, scanner_stale = true, scanner_lag = NULL,
			       reverted_at = CURRENT_TIMESTAMP, updated_at = CURRENT_TIMESTAMP
			 WHERE id = ?`, txID).Error; err != nil {
			return err
		}
		return tx.Exec(`
			UPDATE chain_events SET status = 'orphaned', finality = 'provisional', updated_at = CURRENT_TIMESTAMP
			 WHERE chain_transaction_id = ?`, txID).Error
	}); err != nil {
		t.Fatalf("reorg the transaction: %v", err)
	}
	if state := f.transactionState(t, txID); state != "reverted" {
		t.Fatalf("the reorged transaction is %s", state)
	}
}

// reinclude records the reverted transaction in the next block as the writer does: detected, its events re-anchored.
func (f *newsFixture) reinclude(t *testing.T, txID uuid.UUID) {
	t.Helper()
	position, hash := f.nextBlock(t)
	testutil.MustExec(t, f.db, `
		UPDATE chain_transactions
		   SET inclusion_block_id = ?, inclusion_position = ?, inclusion_block_hash = ?, state = 'detected',
		       confirmation_calculated_at = now(), processed_position = NULL, scanner_stale = true,
		       scanner_lag = NULL, confirmed_at = NULL, reverted_at = NULL, updated_at = now(),
		       current_confirmation_count = 0, remaining_confirmation_count = required_confirmation_count,
		       progress_percent = 0, required_position = ? + required_confirmation_count - 1, current_phase = NULL
		 WHERE id = ?`, f.blockID, position, hash, position, txID)
	testutil.MustExec(t, f.db, `
		UPDATE chain_events
		   SET block_id = ?, block_position = ?, block_hash = ?, status = 'canonical', finality = 'provisional',
		       updated_at = now()
		 WHERE chain_transaction_id = ?`, f.blockID, position, hash, txID)
}

// plan runs one planning tick for the native asset, as the lane does, and reports whether it enrolled the wallet.
func (f *newsFixture) plan(t *testing.T) (uuid.UUID, bool) {
	t.Helper()
	ctx := context.Background()
	networks := []uuid.UUID{f.blockchainID}
	if _, err := f.planner.CompleteFinishedSessions(ctx, networks); err != nil {
		t.Fatalf("complete sessions: %v", err)
	}
	candidates, err := sweepSessionCandidates(ctx, f.planner.db, networks,
		[]models.AssetStandard{models.AssetStandardNative}, f.planner.balanceSkipQuietPeriod, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := openSweepSessions(ctx, f.planner, f.seed.owner, candidates); err != nil {
		t.Fatalf("open a session: %v", err)
	}
	lease, err := f.planner.ClaimPlanningForNetworks(ctx, "news-planner", time.Minute, networks)
	if err != nil || lease == nil {
		t.Fatalf("claim planning: lease=%v err=%v", lease, err)
	}
	if page, err := f.planner.AdvancePlanningPage(ctx, *lease, 50); err != nil || !page.Completed {
		t.Fatalf("plan: page=%+v err=%v", page, err)
	}
	enrolled := f.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE session_id = ? AND deposit_wallet_id = ?`,
		lease.SessionID, f.depositID)
	return lease.SessionID, enrolled == 1
}

// skip records the observation's verdict on the wallet's item: the balance it confirmed was not worth a sweep.
func (f *newsFixture) skip(t *testing.T, sessionID uuid.UUID, reason string) {
	t.Helper()
	result := f.db.Exec(`
		UPDATE evm_sweep_items SET status = 'skipped', skip_reason_code = ?, updated_at = clock_timestamp()
		 WHERE session_id = ? AND deposit_wallet_id = ? AND status = 'queued'`, reason, sessionID, f.depositID)
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("skip the wallet as %s: rows=%d err=%v", reason, result.RowsAffected, result.Error)
	}
}

// Observed on Nile: skipped while its deposit was pending, then confirmed, the wallet waited out the hour.
func TestADepositConfirmedAfterItsWalletWasSkippedIsPlannedAtTheNextSession(t *testing.T) {
	t.Parallel()
	for _, network := range newsNetworks(t) {
		t.Run(network.name, func(t *testing.T) {
			f := newNewsFixture(t, network, "0.000001")
			deposit := f.pendingDeposit(t, f.nativeAsset, "100")
			first, enrolled := f.plan(t)
			if !enrolled {
				t.Fatal("a new deposit did not enrol its wallet")
			}
			f.skip(t, first, "zero_balance")
			if _, enrolled := f.plan(t); enrolled {
				t.Fatal("the wallet was planned again while its deposit was still pending")
			}

			f.confirmAll(t)
			if state := f.transactionState(t, deposit); state != "confirmed" {
				t.Fatalf("the deposit is %s, want it confirmed", state)
			}
			after, enrolled := f.plan(t)
			if !enrolled {
				t.Fatal("the session after the deposit confirmed did not plan its wallet")
			}

			f.skip(t, after, "below_threshold")
			if _, enrolled := f.plan(t); enrolled {
				t.Fatal("a wallet whose confirmed balance has not moved since its last skip was planned again")
			}
		})
	}
}

// A reorg of a deposit that never confirmed moves no confirmed balance; its re-confirmation does.
func TestAReorgedPendingDepositIsPlannedOnlyOnceItConfirmsAgain(t *testing.T) {
	t.Parallel()
	for _, network := range newsNetworks(t) {
		t.Run(network.name, func(t *testing.T) {
			f := newNewsFixture(t, network, "0.000001")
			deposit := f.pendingDeposit(t, f.nativeAsset, "100")
			first, _ := f.plan(t)
			f.skip(t, first, "zero_balance")

			f.reorg(t, deposit)
			if _, enrolled := f.plan(t); enrolled {
				t.Fatal("the reorg of a deposit that never confirmed planned its wallet")
			}
			f.reinclude(t, deposit)
			if _, enrolled := f.plan(t); enrolled {
				t.Fatal("the deposit back in a block but unconfirmed planned its wallet")
			}

			f.confirmAll(t)
			if state := f.transactionState(t, deposit); state != "confirmed" {
				t.Fatalf("the re-included deposit is %s, want it confirmed", state)
			}
			if _, enrolled := f.plan(t); !enrolled {
				t.Fatal("the session after the deposit confirmed again did not plan its wallet")
			}
		})
	}
}

// A reorg that takes back a confirmed transfer moves the confirmed balance: here the debit that emptied the wallet.
func TestAReorgOfAConfirmedTransferAfterTheSkipPlansTheWallet(t *testing.T) {
	t.Parallel()
	for _, network := range newsNetworks(t) {
		t.Run(network.name, func(t *testing.T) {
			f := newNewsFixture(t, network, "0.000001")
			f.pendingDeposit(t, f.nativeAsset, "2")
			debit := f.pendingDeposit(t, f.nativeAsset, "-2")
			f.confirmAll(t)
			if state := f.transactionState(t, debit); state != "confirmed" {
				t.Fatalf("the debit is %s, want it confirmed", state)
			}
			first, _ := f.plan(t)
			f.skip(t, first, "zero_balance")
			if _, enrolled := f.plan(t); enrolled {
				t.Fatal("an emptied wallet was planned again with nothing moved")
			}

			f.reorg(t, debit)
			if _, enrolled := f.plan(t); !enrolled {
				t.Fatal("the reorg that took back a confirmed debit did not plan its wallet")
			}
		})
	}
}

// Only the asset's own confirmed balance is news: a token deposit confirming does not re-plan the TRX skip.
func TestAConfirmationInAnotherAssetDoesNotReplanTheWallet(t *testing.T) {
	t.Parallel()
	f := newNewsFixture(t, newsNetworks(t)[0], "0.000001")
	tokenKey := TronProfile.tokenAssetKey(trc20SweepFixtureContract)
	token := provisioning.DeriveCanonicalAssetID(f.blockchainID, tokenKey)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_assets (
			id, blockchain_id, coin_id, asset_key, standard, amount_model, decimals,
			identity, registered_revision, created_at, updated_at
		) VALUES (?, ?, ?, ?, 'tron_trc20', 'atomic_integer', 6,
			jsonb_build_object('contract_address', ?::text), 1, now(), now())`,
		token, f.blockchainID, f.coinID, tokenKey, trc20SweepFixtureContract)
	first, _ := f.plan(t)
	f.skip(t, first, "zero_balance")

	transfer := f.pendingDeposit(t, token, "50")
	f.confirmAll(t)
	if state := f.transactionState(t, transfer); state != "confirmed" {
		t.Fatalf("the token deposit is %s, want it confirmed", state)
	}
	if _, enrolled := f.plan(t); enrolled {
		t.Fatal("a token deposit's confirmation re-planned the wallet's TRX")
	}
}

// The Tron lane over the news fixture, its node answering per address: the real observation decides each item.
type tronNewsLane struct {
	*newsFixture
	node   *tronLedgerNode
	worker *TronSweepWorker
}

func newTronNewsLane(t *testing.T, minimum string) *tronNewsLane {
	t.Helper()
	f := newNewsFixture(t, newsNetworks(t)[0], minimum)
	node := &tronLedgerNode{
		reference: tronSweepFixtureReference, trx: map[string]*big.Int{}, token: map[string]*big.Int{},
		prices:         TronFeePrices{BandwidthPerByte: 1000, EnergyPerUnit: 420},
		referenceBlock: tronoutbound.ReferenceBlock{Number: 1, ID: make([]byte, 32)},
	}
	observation, err := NewTronObservationNetwork(f.blockchainID, tronSweepFixtureReference, "tron-sweep-grpc", node)
	if err != nil {
		t.Fatal(err)
	}
	planning, err := NewTronPlanningNetwork(
		f.blockchainID, tronSweepFixtureReference, "tron-sweep-grpc", node, TronFeePolicyDigest())
	if err != nil {
		t.Fatal(err)
	}
	executions, err := NewTronExecutionStore(f.runtime, f.planner.policies, tronSweepKeyring{})
	if err != nil {
		t.Fatal(err)
	}
	worker, err := NewTronSweepWorker(f.planner, executions, observation, planning,
		&stubTronBroadcaster{accepted: true, code: "SUCCESS"},
		TronSweepWorkerConfig{
			Owner: f.seed.owner, LeaseDuration: 2 * time.Minute, PlanningPageSize: 50,
			NodeTimeout: 20 * time.Second, BroadcastTimeout: 15 * time.Second,
		})
	if err != nil {
		t.Fatal(err)
	}
	return &tronNewsLane{newsFixture: f, node: node, worker: worker}
}

// holds sets what the node reports at the deposit address, in TRX.
func (l *tronNewsLane) holds(trx string) {
	l.node.trx[l.seed.depositAddress] = decimal.RequireFromString(trx).Shift(6).BigInt()
}

// tick runs the lane's session, planning and reserve tasks once; it returns the wallet's item in the session it
// planned, as status/skip reason, or "" when that session did not enrol the wallet.
func (l *tronNewsLane) tick(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	if err := l.worker.QueueSessions(ctx); err != nil {
		t.Fatalf("queue sessions: %v", err)
	}
	if err := l.worker.PlanNext(ctx); err != nil {
		t.Fatalf("plan: %v", err)
	}
	if err := l.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve: %v", err)
	}
	return l.text(t, `
		SELECT COALESCE((
		    SELECT item.status || COALESCE('/' || item.skip_reason_code, '')
		      FROM evm_sweep_items AS item
		     WHERE item.deposit_wallet_id = ? AND item.session_id = (
		           SELECT id FROM evm_sweep_sessions WHERE blockchain_id = ? AND chain_asset_id = ?
		            ORDER BY created_at DESC, id DESC LIMIT 1)), '')`,
		l.depositID, l.blockchainID, l.nativeAsset)
}

// The below-threshold skip has the same hole: a deposit pending while the wallet sat under its minimum lifts it.
func TestADepositThatLiftsAWalletOverItsMinimumIsSweptOnceItConfirms(t *testing.T) {
	t.Parallel()
	lane := newTronNewsLane(t, "1")
	lane.creditDeposit(t, lane.nativeAsset, "0.5")
	lane.holds("0.5")
	if got := lane.tick(t); got != "skipped/below_threshold" {
		t.Fatalf("the wallet holding 0.5 TRX against a minimum of 1 is %q, want skipped/below_threshold", got)
	}

	lane.pendingDeposit(t, lane.nativeAsset, "2")
	lane.holds("2.5")
	if got := lane.tick(t); got != "skipped/below_threshold" {
		t.Fatalf("with 2 TRX pending the wallet is %q, want skipped/below_threshold on its confirmed 0.5", got)
	}
	if got := lane.tick(t); got != "" {
		t.Fatalf("the wallet was planned again (%q) while its deposit was still pending", got)
	}

	lane.confirmAll(t)
	if got := lane.tick(t); got != "reserved" {
		t.Fatalf("the session after the deposit confirmed left the wallet %q, want its sweep reserved", got)
	}
	if got := lane.text(t, `
		SELECT plan.outcome || ' ' || plan.balance_ceiling_atomic::text
		  FROM evm_sweep_native_plans AS plan
		  JOIN evm_sweep_items AS item ON item.id = plan.evm_sweep_item_id
		 WHERE item.deposit_wallet_id = ? AND item.status = 'reserved'`, lane.depositID); got != "native_transfer 2500000" {
		t.Fatalf("the reserved plan is %q, want a transfer of all 2.5 TRX confirmed", got)
	}
}
