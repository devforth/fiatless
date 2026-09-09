package confirmationworker_test

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	evmruntime "fiatless/internal/chainsync/evm/runtime"
	"fiatless/internal/confirmationworker"
	"fiatless/internal/evmoutbound"
	"fiatless/internal/historybackfill"
	historyevm "fiatless/internal/historybackfill/evm"
	"fiatless/internal/testutil"
	"fiatless/pkg/blockchains/ethereum/utils/wallet"
	"fiatless/pkg/services/etherscan"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// TestTheEVMRuntimeItselfProjectsAnOutboundReorg is G2 item 2 for EVM.
//
// EVM is the family whose reorg projection has the most existing coverage and
// the least of it through the runtime: every test in evmoutbound reaches the
// orphaned state by calling the projector inside a transaction the test opened,
// and reaches the reappearance by inserting a canonical block. Neither proves
// the scanner Provision builds detects the fork, and neither proves the
// projector is wired into it.
//
// It is also the family where the fixture cannot choose its own hashes. An EVM
// block hash is the keccak of its header, so the chain has to be built first
// and the withdrawal seeded into a block that already exists — which is the
// same order a real deployment experiences and a stronger fixture for it.
func TestTheEVMRuntimeItselfProjectsAnOutboundReorg(t *testing.T) {
	lane := seedSettledEVMLane(t)
	db := lane.db

	bundle, err := evmruntime.NewBundle(t.Context(), db, []evmruntime.Network{{
		BlockchainID: lane.blockchainID, ChainID: evmLaneChainID,
		NodeProvider: "evm-runtime-reorg", Node: lane.node,
		History:          &evmLaneHistoryClient{},
		TerminalVerifier: &evmLaneTerminalVerifier{},
	}}, evmLaneRuntimeConfig())
	if err != nil {
		t.Fatalf("compose the EVM runtime: %v", err)
	}

	inclusion := readInclusion(t, db, lane.transactionID)
	armTheStreamAtTheFork(t, db, inclusion, "live:evm:canonical:v1")
	if err := bundle.Provision(t.Context()); err != nil {
		t.Fatalf("provision the EVM runtime: %v", err)
	}
	lane.node.fork(inclusion.Position)

	runLiveTask(t, bundle.Tasks(), "canonical-evm-live")

	// EVM rebroadcasts rather than re-signs, so one settled withdrawal has one
	// signing generation. The shape is otherwise the shared one: a fence on each
	// consumed hold, and a reversal of each settlement debit.
	confirmationworker.AssertCanonicalOrphan(t, db, lane.withdrawalID, 1,
		"network_fee,principal", "network_fee,principal")

	assertReverted(t, db, lane.transactionID)
	lane.node.reappear(t, lane.signedTransaction(t), evmLaneConfirmations)
	drainLiveAndConfirm(t, bundle.Tasks(), "evm", 4)
	assertReconfirmed(t, db, lane.transactionID)

	confirmationworker.AssertCanonicalReappearance(t, db, lane.withdrawalID, 2)
}

// ── the lane ───────────────────────────────────────────────────────────────

const (
	evmLaneChainID       = int64(8453)
	evmLaneConfirmations = 2
	// Lowercase because EVM addresses are case-insensitive and the canonical
	// writer folds them; a fixture that disagreed with the fold would compare two
	// spellings of one address and see two.
	evmLaneDestination = "0x00000000000000000000000000000000000000dd"
)

type evmLane struct {
	db            *gorm.DB
	node          *evmForkNode
	blockchainID  uuid.UUID
	assetID       uuid.UUID
	withdrawalID  uuid.UUID
	transactionID uuid.UUID
	sender        string
	txHash        string
}

// signedTransaction reads back the bytes the lane DURABLY recorded and decodes
// them into the transaction the node will re-mine. Rebuilding an equivalent
// transaction here would produce a different hash and prove nothing: the point
// of a reappearance is that the very bytes that were broadcast landed.
func (l evmLane) signedTransaction(t *testing.T) *types.Transaction {
	t.Helper()
	var raw []byte
	if err := l.db.Raw(`
		SELECT intent.signed_transaction_bytes
		  FROM signed_transaction_intents intent
		 WHERE intent.withdrawal_id = ?
		 ORDER BY intent.signing_generation DESC
		 LIMIT 1
	`, l.withdrawalID).Row().Scan(&raw); err != nil {
		t.Fatalf("read the durable signed transaction: %v", err)
	}
	transaction := new(types.Transaction)
	if err := transaction.UnmarshalBinary(raw); err != nil {
		t.Fatalf("decode the durable signed transaction: %v", err)
	}
	if !strings.EqualFold(transaction.Hash().Hex(), l.txHash) {
		t.Fatalf("the durable bytes hash to %s, but the lane recorded %s",
			transaction.Hash().Hex(), l.txHash)
	}
	return transaction
}

// seedSettledEVMLane drives the real EVM outbound lane to a confirmed
// withdrawal on a network the canonical runtime can serve.
func seedSettledEVMLane(t *testing.T) evmLane {
	t.Helper()
	db := testutil.NewPostgresDB(t)

	key, err := crypto.HexToECDSA(strings.Repeat("1", 64))
	if err != nil {
		t.Fatal(err)
	}
	signer := wallet.NewBaseEthereumWallet(key)
	sender := strings.ToLower(signer.GetAddress().Hex())

	node := newEVMForkNode(evmLaneChainID, 64)
	blockchainID, assetID := seedEVMNetwork(t, db, node, sender)

	store, err := evmoutbound.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	withdrawalID := seedEVMWithdrawal(t, db, blockchainID, assetID)

	execution, err := store.ClaimForNetworks(
		t.Context(), "evm-worker", time.Minute, []uuid.UUID{blockchainID})
	if err != nil || execution == nil {
		t.Fatalf("claim the EVM withdrawal: %v", err)
	}
	prepared, err := store.PrepareSignedAttempt(t.Context(), execution.Lease, signer,
		evmoutbound.SignedAttemptEstimate{
			ObservedPendingNonce: 0, GasLimit: 21_000,
			LegacyGasPrice: big.NewInt(1_000_000_000), ProviderID: "evm-node",
		})
	if err != nil {
		t.Fatalf("sign the EVM withdrawal: %v", err)
	}
	if err := store.AcceptBroadcast(t.Context(), prepared, prepared.TxHash); err != nil {
		t.Fatalf("accept the EVM broadcast: %v", err)
	}

	transactionID := observeEVMInclusion(t, db, node, blockchainID, assetID, prepared, sender)
	settled, err := store.ProcessNextCanonicalWithdrawalForNetworks(
		t.Context(), "evm-settler", []uuid.UUID{blockchainID})
	if err != nil || !settled.Settled {
		t.Fatalf("settle the EVM withdrawal: result=%+v err=%v", settled, err)
	}
	confirmationworker.AssertWithdrawalConfirmed(t, db, withdrawalID)

	return evmLane{
		db: db, node: node, blockchainID: blockchainID, assetID: assetID,
		withdrawalID: withdrawalID, transactionID: transactionID,
		sender: sender, txHash: prepared.TxHash,
	}
}

// seedEVMNetwork writes the immutable configuration the canonical EVM runtime
// reads and the withdrawal lane's admission gates require. The runtime does not
// seed its own: unlike Tron, Solana and XRPL, an EVM network's identity, assets
// and policy are provisioned outside it.
func seedEVMNetwork(
	t *testing.T, db *gorm.DB, node *evmForkNode, sender string,
) (uuid.UUID, uuid.UUID) {
	t.Helper()
	coinID, chainID, blockchainID, assetID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]

	confirmationworker.MustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol, is_active)
		VALUES (?, ?, 'Ether', 'ETH', true)`, coinID, "eth-"+suffix)
	confirmationworker.MustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'EVM', 'ETH', ?, true)`, chainID,
		// The claim gate requires the logical chain's code to name the SAME
		// numeric chain the runtime identity does, or be one of the two chains
		// that predate the convention. A uuid-suffixed code is refused, and the
		// refusal reads as "no eligible withdrawal" with nothing else to go on.
		"evm-"+strconv.FormatInt(evmLaneChainID, 10), coinID)
	confirmationworker.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'EVM reorg test', 'ETH', ?)`,
		blockchainID, chainID, "EVM_REORG_"+strings.ToUpper(suffix))
	confirmationworker.MustExec(t, db, `
		INSERT INTO chain_runtime_identities (
			blockchain_id, namespace, reference, activated_at,
			created_by, change_reason, created_at
		) VALUES (?, 'eip155', ?, now() - interval '1 minute',
			'evm-reorg-test', 'test runtime identity', now() - interval '2 minutes')`,
		blockchainID, strconv.FormatInt(evmLaneChainID, 10))
	confirmationworker.MustExec(t, db, `
		INSERT INTO asset_allowlist_revisions (
			blockchain_id, revision, manifest, asset_count, content_hash,
			created_by, activated_at, created_at
		) VALUES (?, 1, ?::jsonb, 1, ?, 'evm-reorg-test',
			now() - interval '1 minute', now() - interval '2 minutes')`,
		blockchainID, fmt.Sprintf(
			`[{"asset_id":"%s","asset_key":"native","standard":"native",`+
				`"amount_model":"atomic_integer","decimals":18,"identity":{"kind":"native"}}]`,
			assetID), "evm-reorg-"+suffix)
	confirmationworker.MustExec(t, db, `
		INSERT INTO chain_assets (
			id, coin_id, blockchain_id, asset_key, standard, amount_model,
			decimals, identity, registered_revision, created_at, updated_at
		) VALUES (?, ?, ?, 'native', 'native', 'atomic_integer', 18,
			'{"kind":"native"}'::jsonb, 1, now(), now())`,
		assetID, coinID, blockchainID)
	confirmationworker.MustExec(t, db, `
		INSERT INTO chain_asset_states (
			chain_asset_id, blockchain_id, state, deposit_enabled, withdraw_enabled,
			sweep_enabled, allowlist_revision, verified_position, verification,
			created_at, updated_at
		) VALUES (?, ?, 'active', true, true, false, 1, 1,
			'{"test":true}'::jsonb, now(), now())`, assetID, blockchainID)
	confirmationworker.MustExec(t, db, `
		INSERT INTO chain_signer_bindings (
			blockchain_id, signer_profile, derivation_scheme, coin_type,
			main_address, main_derivation_path, activated_at,
			created_by, change_reason, created_at
		) VALUES (?, 'evm-local', 'bip44', 60, ?, ?, now() - interval '1 minute',
			'evm-reorg-test', 'test binding', now() - interval '2 minutes')`,
		blockchainID, sender, "m/44'/60'/0'/0/0")

	policyID := uuid.New()
	confirmationworker.MustExec(t, db, `
		INSERT INTO confirmation_policies (
			id, blockchain_id, version, mode, required_confirmation_count,
			created_by, change_reason, activated_at, created_at
		) VALUES (?, ?, 1, 'count', ?, 'evm-reorg-test', 'test policy',
			now() - interval '1 minute', now() - interval '2 minutes')`,
		policyID, blockchainID, evmLaneConfirmations)
	confirmationworker.MustExec(t, db, `
		INSERT INTO confirmation_policy_heads (
			blockchain_id, policy_id, policy_version, activated_by,
			activation_reason, activated_at, created_at, updated_at
		) VALUES (?, ?, 1, 'evm-reorg-test', 'test policy head',
			now() - interval '1 minute', now() - interval '2 minutes', now())`, blockchainID, policyID)

	confirmationworker.SeedProjectAssetAccount(t, db, blockchainID, assetID, "evm-reorg-test")
	seedHealthyEVMCheckpoint(t, db, node, blockchainID)
	return blockchainID, assetID
}

// seedHealthyEVMCheckpoint anchors the canonical stream at the node's genesis,
// with the hash that header really has. Without it the withdrawal cannot even be
// claimed: the spend gate refuses a network whose canonical cursor is missing,
// stale or halted, which is the same refusal a real deployment gets while its
// scanner is behind.
func seedHealthyEVMCheckpoint(
	t *testing.T, db *gorm.DB, node *evmForkNode, blockchainID uuid.UUID,
) {
	t.Helper()
	hash := node.hashAt(0)
	blockID := uuid.New()
	confirmationworker.MustExec(t, db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, 0, ?, NULL, now(), 'canonical', 'finalized', now(), now())`,
		blockID, blockchainID, hash)
	confirmationworker.MustExec(t, db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id, last_block_hash,
			allowlist_revision, version, observed_position, observed_hash,
			node_heads_observed_at, last_successful_scan_at, scanner_stale,
			scanner_lag, created_at, updated_at
		) VALUES (?, ?, 'live:evm:canonical:v1', 1, ?, ?, 1, 1, 0, ?,
			now(), now(), false, 0, now(), now())`,
		uuid.New(), blockchainID, blockID, hash, hash)
}

func seedEVMWithdrawal(t *testing.T, db *gorm.DB, blockchainID, assetID uuid.UUID) uuid.UUID {
	t.Helper()
	withdrawalID := uuid.New()
	// 2.5 against a fee that cannot equal it: the two settlement amounts must
	// differ so a reversal posted to the wrong role cannot pass unnoticed.
	confirmationworker.MustExec(t, db, `
		INSERT INTO withdrawals (
			id, project_id, blockchain_id, chain_asset_id, allowlist_revision,
			source, amount, raw_amount, destination_type, destination_address,
			fee_policy, status, max_attempts, next_attempt_at, requested_by,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, 1, 'treasury', 2.5, '2.5',
			'address', ?, 'normal', 'queued', 10, now() - interval '1 minute',
			'evm-reorg-test', now(), now())`,
		withdrawalID, confirmationworker.DefaultProjectID, blockchainID, assetID,
		evmLaneDestination)
	return withdrawalID
}

// observeEVMInclusion records the transaction in a block the NODE already
// serves, so the runtime's scanner and this fixture agree about the chain's
// shape. A hand-chosen block hash would be one no header could produce.
func observeEVMInclusion(
	t *testing.T, db *gorm.DB, node *evmForkNode,
	blockchainID, assetID uuid.UUID, prepared evmoutbound.PreparedSignedAttempt,
	sender string,
) uuid.UUID {
	t.Helper()
	position, blockHash, parentHash := node.landing()
	blockID := uuid.New()
	confirmationworker.MustExec(t, db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'finalized', now(), now())`,
		blockID, blockchainID, position, blockHash, parentHash)

	policyID, required, version := confirmationworker.ConfirmationPolicyHead(t, db, blockchainID)
	const feeAtomic = "21000000000000"
	const feeDisplay = "0.000021"
	txID := uuid.New()
	confirmationworker.MustExec(t, db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, succeeded, sender_address, recipient_address,
			fee, raw_fee, effective_policy_id, effective_policy_version,
			confirmation_mode, required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'confirmed', true, ?, ?, ?::numeric, ?,
			?, ?, 'count', ?, ?, 0, 100, now(), now(), false, now(), now())`,
		txID, blockchainID, prepared.TxHash, blockID, position, blockHash,
		sender, evmLaneDestination, feeDisplay, feeAtomic,
		policyID, version, required, required)

	principalEventID, feeEventID := uuid.New(), uuid.New()
	for _, event := range []struct {
		id   uuid.UUID
		key  string
		kind string
	}{
		{principalEventID, "evm:" + prepared.TxHash + ":native", "evm_native_transfer"},
		{feeEventID, "evm:" + prepared.TxHash + ":fee", "evm_transaction_fee"},
	} {
		confirmationworker.MustExec(t, db, `
			INSERT INTO chain_events (
				id, blockchain_id, block_id, block_position, block_hash,
				chain_transaction_id, event_key, tx_id, event_kind, source, status,
				finality, allowlist_revision, event_time, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'node', 'canonical',
				'finalized', 1, now(), now(), now())`,
			event.id, blockchainID, blockID, position, blockHash, txID,
			event.key, prepared.TxHash, event.kind)
	}
	confirmationworker.MustExec(t, db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			address, amount, raw_amount, kind
		) VALUES
			(?, ?, ?, ?, 0, ?, ?, (-?::numeric), ?, 'balance_delta'),
			(?, ?, ?, ?, 1, ?, ?, ?::numeric, ?, 'balance_delta')`,
		uuid.New(), blockchainID, principalEventID, "from:"+sender, assetID, sender,
		prepared.PrincipalAmount, "-"+prepared.PrincipalAmountAtomic,
		uuid.New(), blockchainID, principalEventID, "to:"+evmLaneDestination, assetID,
		evmLaneDestination, prepared.PrincipalAmount, prepared.PrincipalAmountAtomic)
	confirmationworker.MustExec(t, db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			address, amount, raw_amount, kind
		) VALUES (?, ?, ?, ?, 0, ?, ?, (-?::numeric), ?, 'fee')`,
		uuid.New(), blockchainID, feeEventID, "payer:"+sender, assetID, sender,
		feeDisplay, "-"+feeAtomic)
	return txID
}

func evmLaneRuntimeConfig() evmruntime.Config {
	history := historybackfill.DefaultConfig()
	history.WorkerID = "evm-reorg-" + uuid.NewString()
	history.LeaseDuration = 10 * time.Second
	history.HeartbeatPeriod = 2 * time.Second
	history.PollPeriod = 50 * time.Millisecond
	history.RetryBaseDelay = 10 * time.Millisecond
	history.RetryMaximumDelay = 100 * time.Millisecond
	history.AttemptTimeout = 5 * time.Second
	history.ShutdownBudget = time.Second
	return evmruntime.Config{
		Owner: "evm-runtime-reorg", MaxReorgDepth: 8,
		History: history, HistoryTaskTimeout: 7 * time.Second,
	}
}

// ── the node ───────────────────────────────────────────────────────────────

// evmForkNode serves a synthetic EVM chain whose branch above one height can be
// replaced. Header hashes are keccak of the header, exactly as on a real chain,
// so the fixture cannot choose them and every hash in the database has to come
// from here.
type evmForkNode struct {
	mutex   sync.Mutex
	chainID *big.Int
	headers map[uint64]*types.Header
	blocks  map[uint64]*types.Block
	receipt *types.Receipt
	remined common.Hash
	head    uint64
	// landingPosition is the height the withdrawal is seeded into: far enough
	// below the head that the confirmation policy is already satisfied.
	landingPosition uint64
}

func newEVMForkNode(chainID int64, head uint64) *evmForkNode {
	node := &evmForkNode{
		chainID: big.NewInt(chainID),
		headers: make(map[uint64]*types.Header, head+1),
		blocks:  make(map[uint64]*types.Block, head+1),
		head:    head, landingPosition: head - 8,
	}
	node.build(0, head, common.Hash{}, 0)
	return node
}

// build lays a self-consistent run of headers, each naming the previous one's
// real hash. salt distinguishes a replacement branch from the original.
func (n *evmForkNode) build(from, to uint64, parent common.Hash, salt uint64) {
	baseTime := uint64(time.Now().UTC().Add(-time.Hour).Unix())
	for position := from; position <= to; position++ {
		header := &types.Header{
			ParentHash: parent,
			Number:     new(big.Int).SetUint64(position),
			GasLimit:   30_000_000,
			Time:       baseTime + position,
			Extra:      []byte(fmt.Sprintf("fiatless-evm-reorg-%d-%d", salt, position)),
		}
		n.headers[position] = header
		n.blocks[position] = types.NewBlockWithHeader(header)
		parent = header.Hash()
	}
}

// hashAt is the real keccak hash of the header at a height, lowercased the way
// the canonical writer stores an EVM hash.
func (n *evmForkNode) hashAt(position uint64) string {
	n.mutex.Lock()
	defer n.mutex.Unlock()
	return strings.ToLower(n.headers[position].Hash().Hex())
}

// landing is where the withdrawal is recorded as having landed.
func (n *evmForkNode) landing() (uint64, string, string) {
	n.mutex.Lock()
	defer n.mutex.Unlock()
	header := n.headers[n.landingPosition]
	return n.landingPosition, strings.ToLower(header.Hash().Hex()),
		strings.ToLower(header.ParentHash.Hex())
}

// fork replaces every block from position upward. Everything below keeps the
// hash this deployment ingested, so the rewind walks back to the common
// ancestor and stops.
func (n *evmForkNode) fork(position uint64) {
	n.mutex.Lock()
	defer n.mutex.Unlock()
	n.head = position + 2
	n.build(position, n.head, n.headers[position-1].Hash(), 1)
}

// reappear mines the durably signed transaction again, above the current head,
// and grows the branch far enough for the confirmation policy to be satisfied.
func (n *evmForkNode) reappear(
	t *testing.T, transaction *types.Transaction, depth uint64,
) {
	t.Helper()
	n.mutex.Lock()
	defer n.mutex.Unlock()

	position := n.head + 1
	header := &types.Header{
		ParentHash: n.headers[n.head].Hash(),
		Number:     new(big.Int).SetUint64(position),
		GasLimit:   30_000_000,
		Time:       n.headers[n.head].Time + 1,
		Extra:      []byte("fiatless-evm-reorg-reappearance"),
	}
	n.headers[position] = header
	n.blocks[position] = types.NewBlockWithHeader(header).WithBody(
		types.Body{Transactions: types.Transactions{transaction}})
	n.remined = transaction.Hash()
	n.receipt = &types.Receipt{
		Status: types.ReceiptStatusSuccessful, TxHash: transaction.Hash(),
		BlockNumber: new(big.Int).SetUint64(position),
		BlockHash:   n.blocks[position].Hash(),
		GasUsed:     21_000, EffectiveGasPrice: big.NewInt(1_000_000_000),
		TransactionIndex: 0, Type: transaction.Type(),
	}
	n.head = position + depth
	n.build(position+1, n.head, n.blocks[position].Hash(), 2)
}

func (n *evmForkNode) ChainID(context.Context) (*big.Int, error) {
	return new(big.Int).Set(n.chainID), nil
}

func (n *evmForkNode) BlockNumber(context.Context) (uint64, error) {
	n.mutex.Lock()
	defer n.mutex.Unlock()
	return n.head, nil
}

func (n *evmForkNode) HeaderByNumber(
	_ context.Context, number *big.Int,
) (*types.Header, error) {
	n.mutex.Lock()
	defer n.mutex.Unlock()
	if number == nil {
		return n.headers[n.head], nil
	}
	if !number.IsUint64() {
		// Safe and finalized are negative sentinels. This chain reports neither,
		// which is the conservative shape: the scanner then anchors behind the
		// accepted reorg window rather than at a tag it cannot trust.
		return nil, errors.New("this node exposes no block tags")
	}
	header, produced := n.headers[number.Uint64()]
	if !produced {
		return nil, fmt.Errorf("no EVM header %s on this branch", number)
	}
	return header, nil
}

func (n *evmForkNode) BlockByNumber(
	_ context.Context, number *big.Int,
) (*types.Block, error) {
	n.mutex.Lock()
	defer n.mutex.Unlock()
	if number == nil || !number.IsUint64() {
		return nil, errors.New("invalid block-body request")
	}
	block, produced := n.blocks[number.Uint64()]
	if !produced {
		return nil, fmt.Errorf("no EVM block %s on this branch", number)
	}
	return block, nil
}

func (n *evmForkNode) TransactionReceipt(
	_ context.Context, hash common.Hash,
) (*types.Receipt, error) {
	n.mutex.Lock()
	defer n.mutex.Unlock()
	if n.receipt == nil || hash != n.remined {
		return nil, fmt.Errorf("no receipt for %s", hash)
	}
	return n.receipt, nil
}

func (n *evmForkNode) TransactionByHash(
	context.Context, common.Hash,
) (*types.Transaction, bool, error) {
	return nil, false, errors.New("by-hash path is not exercised by this test")
}

// ── history dependencies the bundle refuses to compose without ─────────────

type evmLaneHistoryClient struct{}

func (*evmLaneHistoryClient) ListNormalTransactions(
	context.Context, int64, string, int64, int64, int, int,
) ([]etherscan.Transaction, error) {
	return nil, nil
}

func (*evmLaneHistoryClient) ListInternalTransactions(
	context.Context, int64, string, int64, int64, int, int,
) ([]etherscan.Transaction, error) {
	return nil, nil
}

func (*evmLaneHistoryClient) ListERC20TransferLogs(
	context.Context, int64, string, string, bool, int64, int64, int, int,
) ([]etherscan.TransferLog, error) {
	return nil, nil
}

func (*evmLaneHistoryClient) GetTransactionByHash(
	context.Context, int64, string,
) (etherscan.ProxyTransaction, error) {
	return etherscan.ProxyTransaction{}, nil
}

func (*evmLaneHistoryClient) GetTransactionReceipt(
	context.Context, int64, string,
) (etherscan.TransactionReceipt, error) {
	return etherscan.TransactionReceipt{}, nil
}

func (*evmLaneHistoryClient) GetBlockByNumber(
	context.Context, int64, int64,
) (etherscan.BlockIdentity, error) {
	return etherscan.BlockIdentity{}, nil
}

type evmLaneTerminalVerifier struct{}

func (*evmLaneTerminalVerifier) Name() string { return "test_indexed_through" }

func (*evmLaneTerminalVerifier) VerifyTerminal(
	_ context.Context, request historyevm.TerminalVerificationRequest,
) (historyevm.TerminalEvidence, error) {
	return historyevm.TerminalEvidence{
		Verifier: "test_indexed_through", Provider: request.Provider,
		ChainID:        request.ChainID,
		IndexedThrough: request.FrozenPosition, BoundaryHash: request.FrozenBlockHash,
	}, nil
}
