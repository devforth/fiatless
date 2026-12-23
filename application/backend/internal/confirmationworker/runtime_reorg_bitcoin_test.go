package confirmationworker_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/bitcoinoutbound"
	"github.com/devforth/fiatless/application/backend/internal/bitcoinutxo"
	btcaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/bitcoin/address"
	chainbitcoin "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/bitcointest"
	bitcoinruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	btcaddr "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Coins materialised on confirmation may already be spent, so a fork past the bound must halt, not rewind.
func TestTheBitcoinRuntimeHaltsRatherThanReversingASettledWithdrawal(t *testing.T) {
	t.Parallel()
	lane := seedSettledBitcoinLane(t)
	db := lane.db

	bundle, err := bitcoinruntime.New(db, lane.node, bitcoinruntime.Network{
		BlockchainID: lane.blockchainID, Reference: bitcoinruntime.SignetReference, TestBlocksWithoutProof: true,
	}, bitcoinLaneConfig("bitcoin-runtime-reorg"))
	if err != nil {
		t.Fatalf("compose the Bitcoin runtime: %v", err)
	}

	inclusion := readInclusion(t, db, lane.transactionID)
	armTheBitcoinStreamAboveTheWithdrawal(t, db, lane.node, inclusion)
	if err := bundle.Provision(t.Context()); err != nil {
		t.Fatalf("provision the Bitcoin runtime: %v", err)
	}

	before := bitcoinLedgerSnapshot(t, db, lane.withdrawalID, lane.transactionID)

	// The fork starts at the withdrawal's block: one above it would be repaired by a permitted rewind.
	lane.node.fork(inclusion.Position, bitcoinLaneReorgDepth+2)

	if err := runLiveTaskExpectingFailure(t, bundle.Tasks(), "canonical-bitcoin-live"); err == nil {
		t.Fatal("the Bitcoin lane accepted a fork deeper than its own bound " +
			"without erroring; a rewind that deep reverses coins that may " +
			"already be reserved, signed or spent")
	}

	assertBitcoinLaneHalted(t, db, lane.blockchainID)

	after := bitcoinLedgerSnapshot(t, db, lane.withdrawalID, lane.transactionID)
	if after != before {
		t.Fatalf("the halted lane still moved money: %+v, was %+v", after, before)
	}
	if before.ReorgCases != 0 {
		t.Fatalf("a reorg case was opened for a Bitcoin withdrawal: %+v", before)
	}
}

// Once a person raised the count and the depth past the fork, the same reorg takes the settled payout back into a case:
// its postings and its spent coin stay, and the network runs on, through a restart too.
func TestARaisedDepthTakesASettledBitcoinPayoutBackIntoItsCase(t *testing.T) {
	t.Parallel()
	lane := seedSettledBitcoinLane(t)
	db := lane.db
	compose := func(depth uint64) *bitcoinruntime.Bundle {
		t.Helper()
		config := bitcoinLaneConfig("bitcoin-runtime-reorg")
		config.MaxReorgDepth = depth
		bundle, err := bitcoinruntime.New(db, lane.node, bitcoinruntime.Network{
			BlockchainID: lane.blockchainID, Reference: bitcoinruntime.SignetReference, TestBlocksWithoutProof: true,
		}, config)
		if err != nil {
			t.Fatalf("compose at depth %d: %v", depth, err)
		}
		if err := bundle.Provision(t.Context()); err != nil {
			t.Fatalf("provision at depth %d: %v", depth, err)
		}
		return bundle
	}
	inclusion := readInclusion(t, db, lane.transactionID)
	armTheBitcoinStreamAboveTheWithdrawal(t, db, lane.node, inclusion)
	// The fork's common ancestor.
	confirmationworker.MustExec(t, db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		VALUES (gen_random_uuid(), ?, ?, ?, ?, now(), 'canonical')`, lane.blockchainID, inclusion.Position-1,
		lane.node.hashAt(inclusion.Position-1), lane.node.hashAt(inclusion.Position-2))
	bundle := compose(bitcoinLaneReorgDepth)
	before := bitcoinLedgerSnapshot(t, db, lane.withdrawalID, lane.transactionID)
	lane.node.fork(inclusion.Position, bitcoinLaneReorgDepth+2)
	if err := runLiveTaskExpectingFailure(t, bundle.Tasks(), "canonical-bitcoin-live"); err == nil {
		t.Fatal("a fork deeper than the depth did not halt")
	}
	assertBitcoinLaneHalted(t, db, lane.blockchainID)

	testutil.NextVersionOfThePolicy(t, db, lane.blockchainID, 5)
	bundle = compose(4)
	if _, err := ops.ClearHalt(t.Context(), db, ops.ClearHaltRequest{NetworkID: lane.blockchainID,
		ConsoleDoor: clearHaltDoor(t, db, lane.blockchainID, "the replaced blocks were counted")}); err != nil {
		t.Fatalf("clear the halt: %v", err)
	}
	for range 2 {
		if err := runLiveTaskExpectingFailure(t, bundle.Tasks(), "canonical-bitcoin-live"); err != nil {
			t.Fatalf("the scanner at the raised depth: %v", err)
		}
		bundle = compose(4)
	}
	want := before
	want.TransactionState, want.ReorgCases, want.FrozenAccounts = "reverted", 1, 1
	if after := bitcoinLedgerSnapshot(t, db, lane.withdrawalID, lane.transactionID); after != want {
		t.Fatalf("after the repair %+v, want %+v", after, want)
	}
}

const (
	bitcoinLaneConfirmations = 2
	// Strictly below the confirmation count, which the runtime enforces.
	bitcoinLaneReorgDepth = 1
)

func bitcoinLaneConfig(owner string) bitcoinruntime.Config {
	return bitcoinruntime.Config{
		Owner:                 owner,
		RequiredConfirmations: bitcoinLaneConfirmations, MaxReorgDepth: bitcoinLaneReorgDepth,
	}
}

// Past the confirmation depth: one block past would leave it within a permitted rewind.
func armTheBitcoinStreamAboveTheWithdrawal(
	t *testing.T, db *gorm.DB, node *bitcoinForkNode, inclusion inclusionCoordinates,
) {
	t.Helper()
	cursor := inclusion.Position + bitcoinLaneConfirmations
	var lastBlockID uuid.UUID
	for position := inclusion.Position + 1; position < cursor; position++ {
		lastBlockID = uuid.New()
		confirmationworker.MustExec(t, db, `
			INSERT INTO chain_blocks (
				id, blockchain_id, position, block_hash, parent_hash, block_time,
				status, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, now(), 'canonical', now(), now())`,
			lastBlockID, inclusion.BlockchainID, position,
			node.hashAt(position), node.hashAt(position-1))
	}
	result := db.Exec(`
		UPDATE chain_sync_checkpoints
		   SET next_position = ?, last_block_id = ?, last_block_hash = ?,
		       observed_position = ?, observed_hash = ?,
		       node_heads_observed_at = now(), last_successful_scan_at = now(),
		       scanner_stale = false, scanner_lag = 0, version = version + 1,
		       updated_at = now()
		 WHERE blockchain_id = ? AND stream = 'live:bitcoin:canonical:v1'
	`, cursor, lastBlockID, node.hashAt(cursor-1), cursor-1, node.hashAt(cursor-1),
		inclusion.BlockchainID)
	if result.Error != nil {
		t.Fatalf("arm the Bitcoin cursor: %v", result.Error)
	}
	if result.RowsAffected != 1 {
		t.Fatalf("armed %d Bitcoin cursors, want exactly 1", result.RowsAffected)
	}
}

// Exported fields: gorm silently leaves unexported ones zero.
type bitcoinLedgerState struct {
	WithdrawalStatus string `gorm:"column:withdrawal_status"`
	TransactionState string `gorm:"column:transaction_state"`
	SettlementRows   int64  `gorm:"column:settlement_rows"`
	ReversalRows     int64  `gorm:"column:reversal_rows"`
	AvailableCoins   int64  `gorm:"column:available_coins"`
	SpentCoins       int64  `gorm:"column:spent_coins"`
	ReorgCases       int64  `gorm:"column:reorg_cases"`
	FrozenAccounts   int64  `gorm:"column:frozen_accounts"`
}

func bitcoinLedgerSnapshot(
	t *testing.T, db *gorm.DB, withdrawalID, transactionID uuid.UUID,
) bitcoinLedgerState {
	t.Helper()
	var state bitcoinLedgerState
	if err := db.Raw(`
		SELECT withdrawal.status AS withdrawal_status,
		       transaction.state AS transaction_state,
		       (SELECT count(*) FROM ledger_postings posting
		         WHERE posting.withdrawal_id = withdrawal.id
		           AND posting.source_type = 'withdrawal_settlement') AS settlement_rows,
		       (SELECT count(*) FROM ledger_postings posting
		         WHERE posting.withdrawal_id = withdrawal.id
		           AND posting.source_type = 'reversal') AS reversal_rows,
		       (SELECT count(*) FROM bitcoin_utxos coin
		         WHERE coin.blockchain_id = withdrawal.blockchain_id
		           AND coin.status = 'available') AS available_coins,
		       (SELECT count(*) FROM bitcoin_utxos coin
		         WHERE coin.blockchain_id = withdrawal.blockchain_id
		           AND coin.status = 'spent') AS spent_coins,
		       (SELECT count(*) FROM outbound_canonical_reorg_cases reorg
		         WHERE reorg.withdrawal_id = withdrawal.id) AS reorg_cases,
		       (SELECT count(*) FROM ledger_accounts account
		         WHERE account.blockchain_id = withdrawal.blockchain_id
		           AND account.status <> 'active') AS frozen_accounts
		  FROM withdrawals withdrawal
		  JOIN chain_transactions transaction ON transaction.id = ?
		 WHERE withdrawal.id = ?
	`, transactionID, withdrawalID).Scan(&state).Error; err != nil {
		t.Fatalf("snapshot the Bitcoin ledger: %v", err)
	}
	if state.WithdrawalStatus != "confirmed" || state.SettlementRows == 0 {
		t.Fatalf("the fixture withdrawal is not a settled one: %+v", state)
	}
	return state
}

func assertBitcoinLaneHalted(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) {
	t.Helper()
	// Coalesced, not pointers: %v on a nil-able column prints the pointer.
	var row struct {
		Halted bool   `gorm:"column:halted"`
		Reason string `gorm:"column:halt_reason"`
		Stale  bool   `gorm:"column:scanner_stale"`
	}
	if err := db.Raw(`
		SELECT halted_at IS NOT NULL AS halted,
		       coalesce(halt_reason, 'none') AS halt_reason, scanner_stale
		  FROM chain_sync_checkpoints
		 WHERE blockchain_id = ? AND stream = 'live:bitcoin:canonical:v1'
	`, blockchainID).Scan(&row).Error; err != nil {
		t.Fatalf("read the Bitcoin checkpoint: %v", err)
	}
	if !row.Halted || row.Reason != "reorg_depth_exceeded" {
		t.Fatalf("checkpoint halt = halted:%t reason:%s, want reorg_depth_exceeded",
			row.Halted, row.Reason)
	}
	if !row.Stale {
		t.Fatal("a halted Bitcoin checkpoint still reports a healthy scanner")
	}
}

// Still fails if the runtime contributed no such task, so a vanished lane cannot pass as a refusal.
func runLiveTaskExpectingFailure(
	t *testing.T, scheduled []tasks.Task, prefix string,
) error {
	t.Helper()
	for _, task := range scheduled {
		if strings.HasPrefix(task.Name, prefix) {
			return task.Do(context.Background())
		}
	}
	t.Fatalf("the provisioned runtime contributed no %s task", prefix)
	return nil
}

type bitcoinLane struct {
	db            *gorm.DB
	node          *bitcoinForkNode
	blockchainID  uuid.UUID
	withdrawalID  uuid.UUID
	transactionID uuid.UUID
}

func seedSettledBitcoinLane(t *testing.T) bitcoinLane {
	t.Helper()
	payout := seedBitcoinPayout(t)
	db, node, blockchainID, assetID := payout.db, payout.node, payout.blockchainID, payout.assetID
	sent := payout.send(t)
	transactionID := observeBitcoinSpend(
		t, db, node, blockchainID, assetID, payout.treasury, sent.TxID)
	if err := payout.store.SettleNext(t.Context(), "bitcoin-settler"); err != nil {
		t.Fatalf("settle the Bitcoin withdrawal: %v", err)
	}
	confirmationworker.AssertWithdrawalConfirmed(t, db, payout.withdrawalID)

	return bitcoinLane{
		db: db, node: node, blockchainID: blockchainID,
		withdrawalID: payout.withdrawalID, transactionID: transactionID,
	}
}

// A signet network with a funded treasury and one queued payout, before the lane claims it.
type bitcoinPayout struct {
	db                                  *gorm.DB
	node                                *bitcoinForkNode
	blockchainID, assetID, withdrawalID uuid.UUID
	treasury                            string
	store                               *bitcoinoutbound.Store
	signer                              *bitcoinoutbound.TreasurySigner
}

func seedBitcoinPayout(t *testing.T) bitcoinPayout {
	t.Helper()
	db := testutil.NewPostgresDB(t)

	key := bitcoinTestKey(1)
	treasury, script := bitcoinTaprootAddress(t, key)
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]

	confirmationworker.MustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol)
		VALUES (?, ?, 'Bitcoin', 'BTC')`, coinID, "btc-"+suffix)
	confirmationworker.MustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Bitcoin', 'BTC', ?, true)`, chainID, "bitcoin-"+suffix, coinID)
	confirmationworker.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'Bitcoin reorg test', 'BTC', 'signet')`, blockchainID, chainID)

	// Must match the runtime's count: Provision refuses a disagreeing policy.
	if err := provisioning.Seed(t.Context(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "bip122",
		Reference:      bitcoinruntime.SignetReference,
		NativeDecimals: 8, RequiredConfirmations: bitcoinLaneConfirmations,
		ProvisioningReason: "bitcoin reorg test", VerificationSource: "test",
	}}, "bitcoin-reorg-test"); err != nil {
		t.Fatalf("provision the canonical Bitcoin configuration: %v", err)
	}
	confirmationworker.MustExec(t, db, `
		INSERT INTO chain_signer_bindings (
			blockchain_id, signer_profile, derivation_scheme, coin_type,
			main_address, main_derivation_path, activated_at, created_by, change_reason
		) VALUES (?, 'local', 'bip86', 1, ?, 'm/86h/1h/0h/0/0', now(), 'test', 'fixture')`,
		blockchainID, treasury)

	var assetID uuid.UUID
	if err := db.Raw(`
		SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'
	`, blockchainID).Row().Scan(&assetID); err != nil {
		t.Fatalf("load the native Bitcoin asset: %v", err)
	}
	confirmationworker.SeedLedgerAccount(t, db, blockchainID, assetID, "bitcoin-reorg-test")

	node := newBitcoinForkNode()
	seedBitcoinCheckpoint(t, db, node, blockchainID)
	blockID, chainTxID := seedBitcoinProvenance(t, db, node, blockchainID)
	fundBitcoinTreasury(t, db, blockchainID, treasury, script, blockID, chainTxID)
	withdrawalID := seedBitcoinWithdrawal(t, db, blockchainID, assetID)

	store, err := bitcoinoutbound.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := bitcoinoutbound.NewTreasurySigner(
		key, treasury, models.BitcoinSignet, btcaddress.P2TR, &chaincfg.SigNetParams)
	if err != nil {
		t.Fatalf("build the treasury signer: %v", err)
	}
	return bitcoinPayout{
		db: db, node: node, blockchainID: blockchainID, assetID: assetID, withdrawalID: withdrawalID,
		treasury: treasury, store: store, signer: signer,
	}
}

// Claims, signs and sends the payout, the node taking it.
func (p bitcoinPayout) send(t *testing.T) bitcoinoutbound.PreparedTransaction {
	t.Helper()
	execution, err := p.store.Claim(
		t.Context(), "bitcoin-worker", []uuid.UUID{p.blockchainID}, 5*time.Minute)
	if err != nil || execution == nil {
		t.Fatalf("claim the Bitcoin withdrawal: %v", err)
	}
	sent, err := p.store.PrepareSignedTransaction(t.Context(), execution.Lease, p.signer,
		bitcoinoutbound.SigningRequest{
			FeeRateSatPerVByte: 10, CoinLeaseDuration: 10 * time.Minute,
			ProviderID: "bitcoin-core",
		})
	if err != nil {
		t.Fatalf("sign the Bitcoin withdrawal: %v", err)
	}
	if _, err := p.store.Broadcast(t.Context(), sent, 0,
		func(context.Context, []byte) (bitcoinoutbound.SendOutcome, string, error) {
			return bitcoinoutbound.SendAccepted, "node-1", nil
		}); err != nil {
		t.Fatalf("broadcast the Bitcoin withdrawal: %v", err)
	}
	return sent
}

// A reservation is refused without exactly one healthy canonical checkpoint.
func seedBitcoinCheckpoint(
	t *testing.T, db *gorm.DB, node *bitcoinForkNode, blockchainID uuid.UUID,
) {
	t.Helper()
	hash := node.hashAt(0)
	blockID := uuid.New()
	confirmationworker.MustExec(t, db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, created_at, updated_at
		) VALUES (?, ?, 0, ?, repeat('0', 64), now(), 'canonical', now(), now())`,
		blockID, blockchainID, hash)
	confirmationworker.MustExec(t, db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id, last_block_hash,
			allowlist_revision, version, observed_position, observed_hash,
			node_heads_observed_at, last_successful_scan_at, scanner_stale,
			scanner_lag, created_at, updated_at
		) VALUES (?, ?, 'live:bitcoin:canonical:v1', 1, ?, ?, 1, 1, 0, ?,
			now(), now(), false, 0, now(), now())`,
		uuid.New(), blockchainID, blockID, hash, hash)
}

func seedBitcoinProvenance(
	t *testing.T, db *gorm.DB, node *bitcoinForkNode, blockchainID uuid.UUID,
) (uuid.UUID, uuid.UUID) {
	t.Helper()
	const position = bitcoinProvenancePosition
	blockHash := node.hashAt(position)
	blockID := uuid.New()
	confirmationworker.MustExec(t, db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, now(), 'canonical', now(), now())`,
		blockID, blockchainID, position, blockHash, node.hashAt(position-1))

	policyID, _, _ := confirmationworker.ConfirmationPolicyHead(t, db, blockchainID)
	chainTxID := uuid.New()
	confirmationworker.MustExec(t, db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, effective_policy_id, effective_policy_version, required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'confirmed', ?, 1, ?, ?, 0, 100,
			now(), now(), false, now(), now())`,
		chainTxID, blockchainID, strings.Repeat("44", 32), blockID, position,
		blockHash, policyID, bitcoinLaneConfirmations, bitcoinLaneConfirmations)
	return blockID, chainTxID
}

func fundBitcoinTreasury(
	t *testing.T, db *gorm.DB, blockchainID uuid.UUID,
	treasury string, script []byte, blockID, chainTxID uuid.UUID,
) {
	t.Helper()
	confirmationworker.MustExec(t, db, `
		INSERT INTO bitcoin_utxos (
			id, blockchain_id, txid, vout, address, script_pubkey, amount_sat,
			observed_block_id, observed_position, chain_transaction_id, status
		) VALUES (?, ?, ?, 0, ?, ?, 900000, ?, ?, ?, 'available')`,
		uuid.New(), blockchainID, bitcoinNonPalindromicTxID, treasury, script,
		blockID, bitcoinProvenancePosition, chainTxID)
}

func seedBitcoinWithdrawal(
	t *testing.T, db *gorm.DB, blockchainID, assetID uuid.UUID,
) uuid.UUID {
	t.Helper()
	// A real signet P2TR address: the signer derives its script.
	destination, _ := bitcoinTaprootAddress(t, bitcoinTestKey(7))
	withdrawalID := uuid.New()
	confirmationworker.MustExec(t, db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id,
			amount, destination_type, destination_address,
			fee_policy, status, max_attempts, next_attempt_at, requested_by,
			created_at, updated_at, external_id
		) VALUES (?, ?, ?, 0.005::numeric, 'address', ?,
			'normal', 'queued', 10, now(), 'bitcoin-reorg-test', now(), now(), gen_random_uuid()::text)`,
		withdrawalID, blockchainID, assetID,
		destination)
	return withdrawalID
}

func observeBitcoinSpend(
	t *testing.T, db *gorm.DB, node *bitcoinForkNode,
	blockchainID, assetID uuid.UUID, treasury, spendHash string,
) uuid.UUID {
	t.Helper()
	const position = bitcoinSpendPosition
	blockHash := node.hashAt(position)
	blockID := uuid.New()
	confirmationworker.MustExec(t, db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, now(), 'canonical', now(), now())`,
		blockID, blockchainID, position, blockHash, node.hashAt(position-1))

	policyID, _, _ := confirmationworker.ConfirmationPolicyHead(t, db, blockchainID)
	// Bitcoin settles without a fee effect: no address pays the fee, so the proof is the scanner's recorded fee.
	var feeSat int64
	if err := db.Raw(`
		SELECT COALESCE(max(fee_sat), 0) FROM bitcoin_transaction_intents
		 WHERE blockchain_id = ? AND txid = ?
	`, blockchainID, spendHash).Row().Scan(&feeSat); err != nil {
		t.Fatalf("read the Bitcoin intent fee: %v", err)
	}
	txID := uuid.New()
	confirmationworker.MustExec(t, db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, succeeded, fee, raw_fee,
			effective_policy_id, effective_policy_version,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'confirmed', true,
			(?::numeric / 100000000), ?, ?, 1, ?, ?, 0, 100,
			now(), now(), false, now(), now())`,
		txID, blockchainID, spendHash, blockID, position, blockHash,
		feeSat, strconv.FormatInt(feeSat, 10), policyID,
		bitcoinLaneConfirmations, bitcoinLaneConfirmations)

	eventID := uuid.New()
	confirmationworker.MustExec(t, db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id, event_key,
			tx_id, event_kind, source, status, finality, allowlist_revision,
			event_time, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'bitcoin_transfer', 'node', 'canonical',
			'finalized', 1, now(), now(), now())`,
		eventID, blockchainID, blockID, position, blockHash, txID, spendHash, spendHash)
	confirmationworker.MustExec(t, db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			address, amount, raw_amount, kind
		) VALUES (?, ?, ?, ?, 0, ?, ?, (-0.005)::numeric, '-0.005', 'balance_delta')`,
		uuid.New(), blockchainID, eventID,
		"in:"+bitcoinNonPalindromicTxID+":0", assetID, treasury)
	testutil.RecordPayoutTransfer(t, db, txID)

	ingester, err := bitcoinutxo.NewIngester(
		db, blockchainID, &chaincfg.SigNetParams, bitcoinutxo.IngestConfig{})
	if err != nil {
		t.Fatalf("build the Bitcoin coin ingester: %v", err)
	}
	if _, err := ingester.RunOnce(t.Context()); err != nil {
		t.Fatalf("ingest the Bitcoin spend: %v", err)
	}
	return txID
}

const (
	bitcoinProvenancePosition = 5
	bitcoinSpendPosition      = 10
	bitcoinGenesisTime        = 1_690_000_000
	// SignetReference is the first 32 characters of signet's real genesis hash.
	bitcoinSignetGenesisHash = "00000008819873e925422c1ff0f99f7cc9bbb232af63a077a480a3633bee1ef6"
	bitcoinMinerAddress      = "3J98t1WpEZ73CNmQviecrnyiWrnqRhWNLy"
	// Asymmetric, so a byte-order reversal changes the value.
	bitcoinNonPalindromicTxID = "0123456789abcdef" + "fedcba9876543210" +
		"00112233445566ff" + "99aabbccddeeff00"
)

type bitcoinForkNode struct {
	head     uint64
	salt     uint64
	forkFrom uint64
}

func newBitcoinForkNode() *bitcoinForkNode {
	return &bitcoinForkNode{head: bitcoinSpendPosition + bitcoinLaneConfirmations}
}

// Builds depth blocks on the new branch, so the scanner's backward walk exhausts its bound.
func (n *bitcoinForkNode) fork(position uint64, depth uint64) {
	n.salt++
	n.forkFrom = position
	n.head = position + depth
}

func (n *bitcoinForkNode) hashAt(position uint64) string {
	if position == 0 {
		return bitcoinSignetGenesisHash
	}
	if n.salt > 0 && position >= n.forkFrom {
		return fmt.Sprintf("%064x", 0x9000+position+n.salt*0x10000)
	}
	return fmt.Sprintf("%064x", 0x1000+position)
}

// Core spells hashes as they are stored.
func (n *bitcoinForkNode) nodeHash(position uint64) string {
	return n.hashAt(position)
}

func (n *bitcoinForkNode) BlockCount(context.Context) (uint64, error) { return n.head, nil }

func (n *bitcoinForkNode) BlockHash(_ context.Context, position uint64) (string, error) {
	if position > n.head {
		return "", fmt.Errorf("block height %d out of range", position)
	}
	return n.nodeHash(position), nil
}

func (n *bitcoinForkNode) Block(
	_ context.Context, hash string, _ int,
) (json.RawMessage, error) {
	for position := uint64(0); position <= n.head; position++ {
		if n.nodeHash(position) == hash {
			return json.RawMessage(n.blockJSON(position)), nil
		}
	}
	return nil, fmt.Errorf("block not found: %s", hash)
}

func (n *bitcoinForkNode) StreamBlock(ctx context.Context, hash string, read func(*httpclient.JSONStream) error) error {
	raw, err := n.Block(ctx, hash, 3)
	return bitcointest.Stream(raw, err, read)
}

func (n *bitcoinForkNode) ChainInfo(context.Context) (chainbitcoin.ChainInfo, error) {
	// Bitcoin Core 25.1.0, unpruned: the only shape that can serve prevouts.
	return chainbitcoin.ChainInfo{Version: 250100}, nil
}

func (n *bitcoinForkNode) blockJSON(position uint64) string {
	parent := fmt.Sprintf("%064x", 0x0fff)
	if position > 0 {
		parent = n.nodeHash(position - 1)
	}
	coinbase := fmt.Sprintf(`{"txid":%q,
		"vin":[{"coinbase":"03a01f0c","sequence":4294967295}],
		"vout":[{"value":6.25000000,"n":0,"scriptPubKey":{"address":%q}}]}`,
		fmt.Sprintf("%064x", 0xc000+position), bitcoinMinerAddress)
	return fmt.Sprintf(
		`{"hash":%q,"height":%d,"time":%d,"previousblockhash":%q,"tx":[%s]}`,
		n.nodeHash(position), position,
		bitcoinGenesisTime+int64(position)*600, parent, coinbase)
}

func bitcoinTestKey(seed byte) *btcec.PrivateKey {
	raw := make([]byte, 32)
	raw[31] = seed
	key, _ := btcec.PrivKeyFromBytes(raw)
	return key
}

func bitcoinTaprootAddress(t *testing.T, key *btcec.PrivateKey) (string, []byte) {
	t.Helper()
	outputKey := txscript.ComputeTaprootKeyNoScript(key.PubKey())
	address, err := btcaddr.NewAddressTaproot(
		schnorr.SerializePubKey(outputKey), &chaincfg.SigNetParams)
	if err != nil {
		t.Fatalf("derive taproot address: %v", err)
	}
	script, err := txscript.PayToAddrScript(address)
	if err != nil {
		t.Fatalf("build taproot script: %v", err)
	}
	return address.EncodeAddress(), script
}
