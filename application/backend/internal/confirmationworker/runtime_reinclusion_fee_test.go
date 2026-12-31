package confirmationworker_test

import (
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/blockchains/ethereum/utils/wallet"
	evmruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtime"
	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/evmoutbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

type reinclusionOutcome struct {
	liveErrors []string
	halted     bool
	haltReason string
	state      string
	rawFee     string
	liveFee    string
	charged    string
}

func (o reinclusionOutcome) String() string {
	return fmt.Sprintf("live errors %q; halted=%v (%q); transaction %s with raw fee %s, live fee effect %s; "+
		"the payout charged %s", o.liveErrors, o.halted, o.haltReason, o.state, o.rawFee, o.liveFee, o.charged)
}

func readReinclusion(t *testing.T, db *gorm.DB, withdrawalID, transactionID uuid.UUID, stream string) reinclusionOutcome {
	t.Helper()
	var outcome reinclusionOutcome
	if err := db.Raw(`
		SELECT checkpoint.halted_at IS NOT NULL, COALESCE(checkpoint.halt_reason, '')
		  FROM chain_sync_checkpoints AS checkpoint
		  JOIN chain_transactions AS transaction ON transaction.blockchain_id = checkpoint.blockchain_id
		 WHERE transaction.id = ? AND checkpoint.stream = ?`, transactionID, stream).Row().
		Scan(&outcome.halted, &outcome.haltReason); err != nil {
		t.Fatal(err)
	}
	if err := db.Raw(`
		SELECT transaction.state, COALESCE(transaction.raw_fee, ''),
		       COALESCE((SELECT effect.raw_amount
		                   FROM chain_events AS event
		                   JOIN chain_effects AS effect ON effect.event_id = event.id
		                  WHERE event.chain_transaction_id = transaction.id AND event.status = 'canonical'
		                    AND effect.kind = 'fee'), '')
		  FROM chain_transactions AS transaction WHERE transaction.id = ?`, transactionID).Row().
		Scan(&outcome.state, &outcome.rawFee, &outcome.liveFee); err != nil {
		t.Fatal(err)
	}
	outcome.charged = confirmationworker.PayoutCharged(t, db, withdrawalID, transactionID)
	return outcome
}

// The real EVM runtime (RPC source, decoder, scanner, writer) and a payout the lane signed as EIP-1559, settled at
// 21000 gas x 1 gwei: 2.5 + 0.000021.
type evmPayoutReinclusion struct {
	db     *gorm.DB
	node   *evmForkNode
	bundle *evmruntime.Bundle
	lane   evmLane
	signed *types.Transaction
}

func settleAnEIP1559Payout(t *testing.T) evmPayoutReinclusion {
	t.Helper()
	return settleAnEIP1559PayoutAs(t, true)
}

// succeeded false lands the payout reverted: it settles failed, charging only the fee.
func settleAnEIP1559PayoutAs(t *testing.T, succeeded bool) evmPayoutReinclusion {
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
	execution, err := store.ClaimForNetworks(t.Context(), "evm-worker", time.Minute, []uuid.UUID{blockchainID})
	if err != nil || execution == nil {
		t.Fatalf("claim: %v", err)
	}
	// Tip 0.1 gwei, cap 3 gwei: the lane signs EIP-1559 on any head with a base fee.
	prepared, err := store.PrepareSignedAttempt(t.Context(), execution.Lease, signer, evmoutbound.SignedAttemptEstimate{
		ObservedPendingNonce: 0, GasLimit: 21_000,
		MaxPriorityFeePerGas: big.NewInt(100_000_000), MaxFeePerGas: big.NewInt(3_000_000_000), ProviderID: "evm-node",
	})
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	if err := store.AcceptBroadcast(t.Context(), prepared, prepared.TxHash); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	observe, settledCharge := observeEVMInclusion, "2.500021"
	if !succeeded {
		observe, settledCharge = observeRevertedEVMInclusion, "0.000021"
	}
	transactionID := observe(t, db, node, blockchainID, assetID, prepared, sender)
	if settled, err := store.ProcessNextCanonicalWithdrawalForNetworks(
		t.Context(), "evm-settler", []uuid.UUID{blockchainID}, 0); err != nil || !settled.Settled {
		t.Fatalf("settle: %+v %v", settled, err)
	}
	lane := evmLane{db: db, node: node, blockchainID: blockchainID, assetID: assetID, withdrawalID: withdrawalID,
		transactionID: transactionID, sender: sender, txHash: prepared.TxHash}
	signed := lane.signedTransaction(t)
	if signed.Type() != types.DynamicFeeTxType {
		t.Fatalf("premise: the lane signed type %d, not EIP-1559", signed.Type())
	}
	if charged := confirmationworker.PayoutCharged(t, db, withdrawalID, transactionID); charged != settledCharge {
		t.Fatalf("premise: the settled payout charged %s, want %s", charged, settledCharge)
	}

	bundle, err := evmruntime.NewBundle(t.Context(), db, []evmruntime.Network{{
		BlockchainID: blockchainID, ChainID: evmLaneChainID, NodeProvider: "evm-runtime-reorg", Node: node,
		State: evmLaneState{},
	}}, evmLaneRuntimeConfig())
	if err != nil {
		t.Fatal(err)
	}
	inclusion := readInclusion(t, db, transactionID)
	armTheStreamAtTheFork(t, db, inclusion, "live:evm:canonical:v1")
	if err := bundle.Provision(t.Context()); err != nil {
		t.Fatal(err)
	}
	return evmPayoutReinclusion{db: db, node: node, bundle: bundle, lane: lane, signed: signed}
}

// A reorg drops the payout's block; the node forks from there with a salt of its own. What the payout settled stays
// charged; a fee that followed a later landing was that block's own effect and goes with it.
func (p evmPayoutReinclusion) reorg(t *testing.T, salt uint64) string {
	t.Helper()
	position := readInclusion(t, p.db, p.lane.transactionID).Position
	p.node.mutex.Lock()
	p.node.head = position + 2
	p.node.build(position, p.node.head, p.node.headers[position-1].Hash(), salt)
	p.node.mutex.Unlock()
	runLiveTask(t, p.bundle.Tasks(), "canonical-evm-live")
	assertReverted(t, p.db, p.lane.transactionID)
	return confirmationworker.PayoutCharged(t, p.db, p.lane.withdrawalID, p.lane.transactionID)
}

// The node re-mines the same bytes above the head, where base fee plus tip is price.
func (p evmPayoutReinclusion) reappear(t *testing.T, price int64) reinclusionOutcome {
	t.Helper()
	p.node.reappear(t, p.signed, evmLaneConfirmations)
	p.node.mutex.Lock()
	p.node.receipt.EffectiveGasPrice = big.NewInt(price)
	p.node.mutex.Unlock()
	var liveErrors []string
	for range 4 {
		for _, task := range p.bundle.Tasks() {
			if strings.HasPrefix(task.Name, "canonical-evm-live") || strings.HasPrefix(task.Name, "canonical-evm-confirmation") {
				if err := task.Do(t.Context()); err != nil {
					liveErrors = append(liveErrors, task.Name+": "+strings.SplitN(err.Error(), "\n", 2)[0])
				}
			}
		}
	}
	outcome := readReinclusion(t, p.db, p.lane.withdrawalID, p.lane.transactionID, "live:evm:canonical:v1")
	outcome.liveErrors = liveErrors
	return outcome
}

// 21000 gas at price, in ETH, as the ledger writes it.
func evmFee(price int64) (raw string, charged string) {
	atomic := new(big.Int).Mul(big.NewInt(21_000), big.NewInt(price))
	ether := new(big.Rat).SetFrac(atomic, new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil))
	total := new(big.Rat).Add(ether, big.NewRat(5, 2))
	return atomic.String(), strings.TrimRight(strings.TrimRight(total.FloatString(18), "0"), ".")
}

func TestAnEIP1559PayoutReincludedAtAnotherBaseFeeReconfirms(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name  string
		price int64
	}{
		{"at the same price", 1_000_000_000},
		{"where base fee plus tip is 1.25 gwei", 1_250_000_000},
		{"where base fee plus tip is 0.8 gwei", 800_000_000},
	} {
		t.Run(test.name, func(t *testing.T) {
			payout := settleAnEIP1559Payout(t)
			if charged := payout.reorg(t, 1); charged != "2.500021" {
				t.Fatalf("off chain the payout charges %s, want the 2.500021 it settled", charged)
			}
			outcome := payout.reappear(t, test.price)
			fee, charged := evmFee(test.price)
			if len(outcome.liveErrors) != 0 || outcome.halted || outcome.state != "confirmed" ||
				outcome.rawFee != fee || outcome.liveFee != "-"+fee || outcome.charged != charged {
				t.Fatalf("re-mined payout: %s; want it reconfirmed with fee %s, charging %s", outcome, fee, charged)
			}
		})
	}
}

// Reorged again after its fee changed: whichever block holds the payout last, the ledger charges that block's fee once,
// and the settled one while none holds it.
func TestAPayoutReorgedAgainAfterItsFeeChangedStaysExact(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name  string
		price int64
	}{
		{"back at the second inclusion's price", 1_250_000_000},
		{"back at the settled price", 1_000_000_000},
		{"at a third price", 1_500_000_000},
	} {
		t.Run(test.name, func(t *testing.T) {
			payout := settleAnEIP1559Payout(t)
			payout.reorg(t, 1)
			if outcome := payout.reappear(t, 1_250_000_000); outcome.charged != "2.50002625" {
				t.Fatalf("premise: the first re-inclusion: %s", outcome)
			}
			if charged := payout.reorg(t, 3); charged != "2.500021" {
				t.Fatalf("off chain again the payout charges %s, want the 2.500021 it settled", charged)
			}
			outcome := payout.reappear(t, test.price)
			fee, charged := evmFee(test.price)
			if len(outcome.liveErrors) != 0 || outcome.halted || outcome.state != "confirmed" ||
				outcome.rawFee != fee || outcome.charged != charged {
				t.Fatalf("re-mined twice: %s; want fee %s, charging %s", outcome, fee, charged)
			}
		})
	}
}

// Tron burns what the sender's bandwidth and energy do not cover at that block, so a re-inclusion costs its own fee.
func TestATronPayoutReincludedAtAnotherFeeReconfirms(t *testing.T) {
	t.Parallel()
	orphan := confirmationworker.SeedSettledTronLane(t, false)
	db := orphan.DB()
	inclusion := readInclusion(t, db, orphan.TransactionID())
	orphaned := readOrphanedTransaction(t, db, orphan.TransactionID())
	settled := confirmationworker.PayoutCharged(t, db, orphan.WithdrawalID(), orphan.TransactionID())
	node := newTronForkNode(t, inclusion)
	bundle, err := tronruntime.New(db, node, tronruntime.Network{
		BlockchainID: inclusion.BlockchainID,
		Reference:    tronruntime.NileReference,
	}, tronReorgConfig("tron-runtime-reinclusion"))
	if err != nil {
		t.Fatalf("compose the Tron runtime: %v", err)
	}
	armTheStreamAtTheFork(t, db, inclusion, "live:tron:canonical:v1")
	if err := bundle.Provision(t.Context()); err != nil {
		t.Fatalf("provision the Tron runtime: %v", err)
	}
	node.fork()
	runLiveTask(t, bundle.Tasks(), "canonical-tron-live")
	assertReverted(t, db, orphan.TransactionID())

	node.reappear(t, orphaned, tronRequiredConfirmations)
	const extraSun = 345_000
	reminedFee := orphaned.RawFee + extraSun
	node.reappearInfo.Fee = reminedFee
	drainLiveAndConfirm(t, bundle.Tasks(), "tron", 4)
	assertReconfirmed(t, db, orphan.TransactionID())

	fee := strconv.FormatInt(reminedFee, 10)
	outcome := readReinclusion(t, db, orphan.WithdrawalID(), orphan.TransactionID(), "live:tron:canonical:v1")
	want, _ := new(big.Rat).SetString(settled)
	want.Add(want, big.NewRat(extraSun, 1_000_000))
	if outcome.halted || outcome.rawFee != fee || outcome.liveFee != "-"+fee ||
		outcome.charged != strings.TrimRight(strings.TrimRight(want.FloatString(6), "0"), ".") {
		t.Fatalf("re-mined Tron payout: %s; want fee %s and %s more charged than the settled %s",
			outcome, fee, big.NewRat(extraSun, 1_000_000).FloatString(6), settled)
	}
	if got := confirmationworker.PayoutState(t, db, orphan.WithdrawalID()); got !=
		"confirmed/- off_chain=false confirmed=1 failed=0 incidents=-" {
		t.Fatalf("the re-mined Tron payout is %q, want it confirmed as it settled", got)
	}
}
