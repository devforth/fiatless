package confirmationworker_test

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/blockchains/ethereum/utils/wallet"
	evmruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtime"
	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/evmoutbound"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/ops/opstest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The payout lane's view of the fork node: the nonce at a block is read by hash with requireCanonical.
type payoutForkNode struct {
	fork     *evmForkNode
	treasury common.Address
}

// Callers hold fork.mutex.
func (n *payoutForkNode) nonceThrough(position uint64) uint64 {
	var nonce uint64
	for p := uint64(0); p <= position; p++ {
		if block := n.fork.blocks[p]; block != nil {
			for _, transaction := range block.Transactions() {
				from, err := types.Sender(types.LatestSignerForChainID(transaction.ChainId()), transaction)
				if err == nil && from == n.treasury {
					nonce++
				}
			}
		}
	}
	return nonce
}

func (n *payoutForkNode) PendingNonceAt(context.Context, common.Address) (uint64, error) {
	n.fork.mutex.Lock()
	defer n.fork.mutex.Unlock()
	return n.nonceThrough(n.fork.head), nil
}

func (n *payoutForkNode) EstimateGas(context.Context, ethereum.CallMsg) (uint64, error) {
	return 21_000, nil
}

func (n *payoutForkNode) SuggestGasPrice(context.Context) (*big.Int, error) {
	return big.NewInt(1_000_000_000), nil
}

func (n *payoutForkNode) SuggestGasTipCap(context.Context) (*big.Int, error) {
	return big.NewInt(1_000_000_000), nil
}

func (n *payoutForkNode) HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error) {
	return n.fork.HeaderByNumber(ctx, number)
}

func (n *payoutForkNode) TransactionByHash(_ context.Context, hash common.Hash) (*types.Transaction, bool, error) {
	n.fork.mutex.Lock()
	defer n.fork.mutex.Unlock()
	for p := uint64(0); p <= n.fork.head; p++ {
		if block := n.fork.blocks[p]; block != nil {
			if transaction := block.Transaction(hash); transaction != nil {
				return transaction, false, nil
			}
		}
	}
	return nil, false, ethereum.NotFound
}

// The pool keeps nothing: what the lane sends is public from here on, and lands only where a test mines it.
func (n *payoutForkNode) SendRawTransaction(_ context.Context, wire []byte) (common.Hash, error) {
	var transaction types.Transaction
	if err := transaction.UnmarshalBinary(wire); err != nil {
		return common.Hash{}, err
	}
	return transaction.Hash(), nil
}

func (n *payoutForkNode) BalanceAtCanonicalHash(context.Context, common.Address, common.Hash) (*big.Int, error) {
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(30), nil), nil
}

func (n *payoutForkNode) ERC20BalanceAtCanonicalHash(
	context.Context, common.Address, common.Address, common.Hash,
) (*big.Int, error) {
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(30), nil), nil
}

func (n *payoutForkNode) CallContext(_ context.Context, result any, method string, args ...any) error {
	if method != "eth_getTransactionCount" || len(args) != 2 {
		return fmt.Errorf("the payout node does not answer %s", method)
	}
	selector, ok := args[1].(gethrpc.BlockNumberOrHash)
	if !ok || selector.BlockHash == nil || !selector.RequireCanonical {
		return errors.New("the nonce was not read at a canonical block by hash")
	}
	n.fork.mutex.Lock()
	defer n.fork.mutex.Unlock()
	for p := uint64(0); p <= n.fork.head; p++ {
		if header := n.fork.headers[p]; header != nil && header.Hash() == *selector.BlockHash {
			nonce := hexutil.Uint64(n.nonceThrough(p))
			*(result.(**hexutil.Uint64)) = &nonce
			return nil
		}
	}
	return errors.New("header for hash not found or not canonical")
}

func (n *evmForkNode) mineTreasuryTransaction(position uint64, transaction *types.Transaction) {
	n.mutex.Lock()
	defer n.mutex.Unlock()
	n.blocks[position] = types.NewBlockWithHeader(n.headers[position]).WithBody(
		types.Body{Transactions: types.Transactions{transaction}})
	n.remined = transaction.Hash()
	n.receipt = &types.Receipt{
		Status: types.ReceiptStatusSuccessful, TxHash: transaction.Hash(),
		BlockNumber: new(big.Int).SetUint64(position), BlockHash: n.blocks[position].Hash(),
		GasUsed: 21_000, EffectiveGasPrice: big.NewInt(1_000_000_000), TransactionIndex: 0, Type: transaction.Type(),
	}
}

// A reorg from position: a new branch to head, heavier than the old one.
func (n *evmForkNode) forkFrom(position, head uint64) {
	n.mutex.Lock()
	defer n.mutex.Unlock()
	n.head = head
	// Another branch each time, also within one second.
	n.build(position, head, n.headers[position-1].Hash(), uint64(time.Now().UnixNano())) //nolint:gosec // G115: after 1970
}

func drainTo(t *testing.T, db *gorm.DB, bundle *evmruntime.Bundle, blockchainID uuid.UUID, next int64) {
	t.Helper()
	for range 40 {
		drainLiveAndConfirm(t, bundle.Tasks(), "evm", 1)
		var cursor int64
		if err := db.Raw(`SELECT next_position FROM chain_sync_checkpoints WHERE blockchain_id = ?
			AND stream = 'live:evm:canonical:v1'`, blockchainID).Scan(&cursor).Error; err != nil {
			t.Fatal(err)
		}
		if cursor >= next {
			drainLiveAndConfirm(t, bundle.Tasks(), "evm", 3)
			return
		}
	}
	t.Fatalf("the scanner did not reach position %d", next)
}

type landedPayoutTx struct {
	State     string `gorm:"column:state"`
	Succeeded string `gorm:"column:succeeded"`
	Position  int64  `gorm:"column:inclusion_position"`
}

func landedTx(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, hash string) landedPayoutTx {
	t.Helper()
	var row landedPayoutTx
	if err := db.Raw(`SELECT state, COALESCE(succeeded::text, 'null') AS succeeded,
		COALESCE(inclusion_position, -1) AS inclusion_position FROM chain_transactions
		WHERE blockchain_id = ? AND lower(tx_hash) = lower(?)`, blockchainID, hash).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row
}

type reorgedPayout struct {
	Status      string `gorm:"column:status"`
	FailureCode string `gorm:"column:failure_code"`
	ActiveHolds int64  `gorm:"column:active_holds"`
	Postings    int64  `gorm:"column:postings"`
	Incidents   int64  `gorm:"column:incidents"`
	Incident    string `gorm:"column:incident"`
}

func loadReorgedPayout(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID, hash string) reorgedPayout {
	t.Helper()
	var row reorgedPayout
	if err := db.Raw(`
		SELECT w.status, COALESCE(w.failure_code, '') AS failure_code,
		       (SELECT count(*) FROM withdrawal_reservations r WHERE r.withdrawal_id = w.id
		           AND r.status = 'active') AS active_holds,
		       (SELECT count(*) FROM ledger_postings p WHERE p.withdrawal_id = w.id) AS postings,
		       (SELECT count(*) FROM treasury_incidents i JOIN chain_transactions tx ON tx.id = i.chain_transaction_id
		         WHERE lower(tx.tx_hash) = lower(?) AND i.kind = 'failed_payout_landed') AS incidents,
		       COALESCE((SELECT i.amount::text || '/' || (i.chain_asset_id = w.chain_asset_id)::text
		                   FROM treasury_incidents i JOIN chain_transactions tx ON tx.id = i.chain_transaction_id
		                  WHERE lower(tx.tx_hash) = lower(?) AND i.kind = 'failed_payout_landed'), '') AS incident
		  FROM withdrawals w WHERE w.id = ?`, hash, hash, withdrawalID).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row
}

func payoutWorker(
	t *testing.T, runtime *gorm.DB, blockchainID uuid.UUID, node evmoutbound.NodeRPC, signer *wallet.BaseEthereumWallet,
	reorgDepth uint64,
) *evmoutbound.Worker {
	t.Helper()
	store, err := evmoutbound.NewStore(runtime)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := evmoutbound.NewWorkerWithConfig(store, evmoutbound.WorkerConfig{
		Owner: "evm-consumed-nonce-worker", LeaseDuration: 2 * time.Minute, ObservationTimeout: 30 * time.Second,
		BroadcastTimeout: 10 * time.Second, RetryDelay: time.Microsecond, ReorgDepth: reorgDepth,
	}, map[uuid.UUID]evmoutbound.Network{blockchainID: {
		Provider: "evm-node", Node: node, Signer: signer,
		Policy: evmoutbound.NetworkPolicy{
			GasHeadroomBPS: 12_000, BaseFeeHeadroomBPS: 20_000, SlowFeeMultiplierBPS: 10_000,
			NormalFeeMultiplierBPS: 12_500, FastFeeMultiplierBPS: 15_000, MaximumGasLimit: 500_000,
			MaximumFeePerGasAtomic: big.NewInt(200_000_000_000),
			MaximumTotalFeeAtomic:  big.NewInt(100_000_000_000_000_000),
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return worker
}

// A payout whose send went unanswered, and a treasury transaction the gateway did not send that took its nonce at
// block 18. The scanner has read through block 20 under a 2-block count and follows reorgs 8 deep.
type consumedNonceLane struct {
	db           *gorm.DB
	node         *evmForkNode
	payoutNode   *payoutForkNode
	bundle       *evmruntime.Bundle
	blockchainID uuid.UUID
	withdrawalID uuid.UUID
	signer       *wallet.BaseEthereumWallet
	payoutTx     *types.Transaction
	payoutHash   string
	cancel       *types.Transaction // the manual cancel that took its nonce
}

func seedConsumedNonceLane(t *testing.T) consumedNonceLane {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	key, err := crypto.HexToECDSA(strings.Repeat("1", 64))
	if err != nil {
		t.Fatal(err)
	}
	signer := wallet.NewBaseEthereumWallet(key)
	treasury := common.HexToAddress(signer.GetAddress().Hex())

	node := newEVMForkNode(evmLaneChainID, 20)
	blockchainID, assetID := seedEVMNetwork(t, db, node, strings.ToLower(treasury.Hex()))
	anchorID := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time,
		                          status, created_at, updated_at)
		VALUES (?, ?, 15, ?, ?, now(), 'canonical', now(), now())`,
		anchorID, blockchainID, node.hashAt(15), node.hashAt(14))
	testutil.MustExec(t, db, `
		UPDATE chain_sync_checkpoints
		   SET next_position = 16, last_block_id = ?, last_block_hash = ?, observed_position = 15, observed_hash = ?,
		       node_heads_observed_at = now(), last_successful_scan_at = now(), scanner_stale = false,
		       scanner_lag = 0, version = version + 1, updated_at = now()
		 WHERE blockchain_id = ? AND stream = 'live:evm:canonical:v1'`,
		anchorID, node.hashAt(15), node.hashAt(15), blockchainID)
	store, err := evmoutbound.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	withdrawalID := seedEVMWithdrawal(t, db, blockchainID, assetID)
	execution, err := store.ClaimForNetworks(t.Context(), "evm-worker", time.Minute, []uuid.UUID{blockchainID})
	if err != nil || execution == nil {
		t.Fatalf("claim the payout: %v", err)
	}
	prepared, err := store.PrepareSignedAttempt(t.Context(), execution.Lease, signer, evmoutbound.SignedAttemptEstimate{
		ObservedPendingNonce: 0, GasLimit: 21_000, LegacyGasPrice: big.NewInt(1_000_000_000), ProviderID: "evm-node",
	})
	if err != nil {
		t.Fatalf("sign the payout: %v", err)
	}
	if err := store.MarkBroadcastAmbiguous(t.Context(), prepared, "provider_timeout_outcome_unknown"); err != nil {
		t.Fatal(err)
	}
	lane := consumedNonceLane{db: db, node: node, blockchainID: blockchainID, withdrawalID: withdrawalID,
		signer: signer, payoutNode: &payoutForkNode{fork: node, treasury: treasury}, payoutHash: prepared.TxHash,
		payoutTx: new(types.Transaction)}
	if err := lane.payoutTx.UnmarshalBinary(prepared.SignedTransactionBytes()); err != nil {
		t.Fatal(err)
	}

	// A manual cancel at the payout's nonce 0, mined at 18.
	cancel, err := types.SignTx(types.NewTx(&types.LegacyTx{
		Nonce: 0, GasPrice: big.NewInt(2_000_000_000), Gas: 21_000, To: &treasury, Value: new(big.Int),
	}), types.LatestSignerForChainID(big.NewInt(evmLaneChainID)), key)
	if err != nil {
		t.Fatal(err)
	}
	lane.cancel = cancel
	node.mineTreasuryTransaction(18, cancel)
	lane.bundle, err = evmruntime.NewBundle(t.Context(), db, []evmruntime.Network{{
		BlockchainID: blockchainID, ChainID: evmLaneChainID, NodeProvider: "evm-consumed-nonce", Node: node,
		State: evmLaneState{},
	}}, evmLaneRuntimeConfig())
	if err != nil {
		t.Fatalf("compose the EVM runtime: %v", err)
	}
	if err := lane.bundle.Provision(t.Context()); err != nil {
		t.Fatalf("provision the EVM runtime: %v", err)
	}
	drainTo(t, db, lane.bundle, blockchainID, 21)
	if got := landedTx(t, db, blockchainID, cancel.Hash().Hex()); got.State != "confirmed" {
		t.Fatalf("the cancel at block 18 is %+v, want confirmed", got)
	}
	return lane
}

func (lane consumedNonceLane) runLanes(t *testing.T, reorgDepth uint64, ticks int) {
	t.Helper()
	testutil.WithPostgresRole(t, lane.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		worker := payoutWorker(t, runtime, lane.blockchainID, lane.payoutNode, lane.signer, reorgDepth)
		for tick := range ticks {
			for name, run := range map[string]func(context.Context) error{
				"reconcile": worker.ReconcileNext, "settle": worker.SettleNext, "recover": worker.RecoverExpired,
			} {
				if err := run(t.Context()); err != nil {
					t.Fatalf("%s tick %d: %v", name, tick, err)
				}
			}
		}
	})
}

// The treasury's wallet row, which a landing incident names.
func (lane consumedNonceLane) nameTheTreasuryWallet(t *testing.T) {
	t.Helper()
	metaID, treasury := uuid.New(), strings.ToLower(lane.payoutNode.treasury.Hex())
	testutil.SeedCustodyRoot(t, lane.db, metaID, lane.blockchainID, treasury)
	testutil.MustExec(t, lane.db, `INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
		VALUES (?, ?, ?, 0, 'm/44''/60''/0''/0/0')`, uuid.New(), treasury, metaID)
}

// A reorg three deep (inside the scanner's eight, past the count's two) takes blocks 18-20 and the cancel with them;
// the new branch carries the payout's own public bytes at nonce 0.
func (lane consumedNonceLane) reorgInThePayout(t *testing.T) {
	t.Helper()
	lane.node.forkFrom(18, 22)
	lane.node.mineTreasuryTransaction(18, lane.payoutTx)
	drainTo(t, lane.db, lane.bundle, lane.blockchainID, 23)
}

// A proof counts only once its block is below the deepest reorg the scanner follows, so the door cannot fail a
// payout that reorg can still land: it lands, and settles once.
func TestADeepReorgCannotLandAPayoutTheConsumedNonceDoorFailed(t *testing.T) {
	t.Parallel()
	lane := seedConsumedNonceLane(t)
	lane.nameTheTreasuryWallet(t)
	const runtimeDepth = 8
	lane.runLanes(t, runtimeDepth, 2)
	// Read at the confirmed block, where a full node keeps state, and kept until it sinks.
	var proofs []struct {
		Depth   int64 `gorm:"column:followed_reorg_depth"`
		Counted bool  `gorm:"column:counted"`
	}
	if err := lane.db.Raw(`
		SELECT followed_reorg_depth,
		       COALESCE(block_position <= evm_nonce_proof_position(blockchain_id, followed_reorg_depth), FALSE) AS counted
		  FROM evm_nonce_consumption_proofs WHERE blockchain_id = ?`, lane.blockchainID).Scan(&proofs).Error; err != nil ||
		len(proofs) != 1 || proofs[0].Depth != runtimeDepth || proofs[0].Counted {
		t.Fatalf("proofs %+v (%v), want one read at the confirmed block naming depth %d, not counted yet", proofs, err,
			runtimeDepth)
	}
	_, err := opstest.Fail(t, lane.db, lane.withdrawalID)
	opstest.RequireRefusal(t, err, ops.PayoutSendMayLand, "while a followed reorg can take the cancel")

	lane.reorgInThePayout(t)
	if got := landedTx(t, lane.db, lane.blockchainID, lane.payoutHash); got.State != "confirmed" ||
		got.Succeeded != "true" {
		t.Fatalf("the payout's bytes are %+v on chain, want confirmed and successful", got)
	}
	lane.runLanes(t, runtimeDepth, 3)
	drainLiveAndConfirm(t, lane.bundle.Tasks(), "evm", 2)
	if final := loadReorgedPayout(t, lane.db, lane.withdrawalID, lane.payoutHash); final.Status != "confirmed" ||
		final.Postings == 0 || final.ActiveHolds != 0 || final.Incidents != 0 {
		t.Fatalf("the landed payout is %+v, want it settled once, charged, with no incident", final)
	}
}

// A payout the chain itself failed is linked to its transaction: that transaction confirming again names no landing.
func TestAPayoutTheChainFailedRaisesNoLandingIncident(t *testing.T) {
	t.Parallel()
	payout := settleAnEIP1559PayoutAs(t, false)
	metaID := uuid.New()
	testutil.SeedCustodyRoot(t, payout.db, metaID, payout.lane.blockchainID, payout.lane.sender)
	testutil.MustExec(t, payout.db, `INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
		VALUES (?, ?, ?, 0, 'm/44''/60''/0''/0/0')`, uuid.New(), payout.lane.sender, metaID)
	payout.reorg(t, 1)
	payout.remineAs(t, false)
	if failures := payout.drain(t, 4, "canonical-evm-live", "canonical-evm-confirmation"); len(failures) != 0 {
		t.Fatalf("the lanes failed on the re-inclusion: %q", failures)
	}
	final := loadReorgedPayout(t, payout.db, payout.lane.withdrawalID, payout.lane.txHash)
	if final.Status != "failed" || final.FailureCode != "protocol_execution_failed" {
		t.Fatalf("premise: the re-included payout is %+v, want failed by the chain", final)
	}
	if final.Incidents != 0 {
		t.Fatalf("a payout the chain failed raised %d landing incidents, want none", final.Incidents)
	}
}

// The defence behind it: a payout failed on a proof whose depth turned out short (the scanner now follows deeper)
// lands anyway. The confirmation lane names it instead of skipping our own signed hash, and one an earlier landing had
// linked is charged the fee its landing burned.
func TestAFailedPayoutWhoseOwnBytesLandRaisesAnIncident(t *testing.T) {
	t.Parallel()
	for name, charged := range map[string]string{"never landed before": "0", "linked to a landing a reorg took": "0.000021"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lane := seedConsumedNonceLane(t)
			const shortDepth = 1
			lane.runLanes(t, shortDepth, 2)
			if charged != "0" {
				testutil.WithTriggersDisabled(t, lane.db, "withdrawals", func(tx *gorm.DB) {
					testutil.MustExec(t, tx, `
						WITH landed AS (
						    INSERT INTO chain_transactions (id, blockchain_id, tx_hash, sender_address, recipient_address,
						           state, effective_policy_id,
						           effective_policy_version, required_confirmation_count, current_confirmation_count,
						           remaining_confirmation_count, progress_percent, confirmation_calculated_at, reverted_at)
						    SELECT gen_random_uuid(), blockchain_id, ?, ?, ?, 'reverted', policy_id, policy_version, 2, 0, 2, 0, now(), now()
						      FROM confirmation_policy_heads WHERE blockchain_id = ?
						    RETURNING id)
						UPDATE withdrawals SET status = 'confirming', tx_hash = ?, broadcast_at = now(), lease_owner = NULL,
						       lease_acquired_at = NULL, lease_expires_at = NULL, chain_transaction_id = landed.id
						  FROM landed WHERE withdrawals.id = ?`, lane.payoutHash, strings.ToLower(lane.payoutNode.treasury.Hex()),
						evmLaneDestination, lane.blockchainID, lane.payoutHash, lane.withdrawalID)
				})
			}
			if failed, err := opstest.Fail(t, lane.db, lane.withdrawalID); err != nil || failed.ReleasedHolds != 2 {
				t.Fatalf("the door answered %+v, %v; want the payout failed on its shallow proof", failed, err)
			}
			lane.nameTheTreasuryWallet(t)
			lane.reorgInThePayout(t)
			landed := landedTx(t, lane.db, lane.blockchainID, lane.payoutHash)
			if landed.State != "confirmed" {
				t.Fatalf("the failed payout's bytes are %+v on chain, want confirmed", landed)
			}
			lane.runLanes(t, shortDepth, 2)
			drainLiveAndConfirm(t, lane.bundle.Tasks(), "evm", 2)
			final := loadReorgedPayout(t, lane.db, lane.withdrawalID, lane.payoutHash)
			if final.Status != "failed" || final.FailureCode != ops.OperatorFailedCode || final.Incidents != 1 ||
				final.Incident != "-2.5/true" {
				t.Fatalf("the landed failed payout is %+v, want one failed_payout_landed incident of -2.5 in its asset", final)
			}
			var transactionID uuid.UUID
			if err := lane.db.Raw(`SELECT id FROM chain_transactions WHERE tx_hash = ?`, lane.payoutHash).
				Row().Scan(&transactionID); err != nil {
				t.Fatal(err)
			}
			if got := confirmationworker.PayoutCharged(t, lane.db, lane.withdrawalID, transactionID); got != charged {
				t.Fatalf("the landed failed payout charges %s, want %s", got, charged)
			}
		})
	}
}
