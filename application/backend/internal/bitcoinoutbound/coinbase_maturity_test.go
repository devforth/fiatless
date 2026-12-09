package bitcoinoutbound

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/bitcoinutxo"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"
)

// Refuses, as Bitcoin Core does, any spend of a coinbase output younger than 100 blocks; takes everything else.
type maturityNode struct {
	immature map[string]bool
	refused  int
	spent    map[string]int
}

func (n *maturityNode) inputs(raw []byte) (outpoints []string, premature bool) {
	var message wire.MsgTx
	if err := message.Deserialize(bytes.NewReader(raw)); err != nil {
		return nil, false
	}
	for _, input := range message.TxIn {
		outpoint := fmt.Sprintf("%s:%d", input.PreviousOutPoint.Hash.String(), input.PreviousOutPoint.Index)
		outpoints, premature = append(outpoints, outpoint), premature || n.immature[outpoint]
	}
	return outpoints, premature
}

func (n *maturityNode) SendRaw(_ context.Context, raw []byte) (SendOutcome, string, error) {
	outpoints, premature := n.inputs(raw)
	if premature {
		n.refused++
		return SendRejected, "", errors.New("sendrawtransaction: -26: bad-txns-premature-spend-of-coinbase")
	}
	for _, outpoint := range outpoints {
		n.spent[outpoint]++
	}
	return SendAccepted, "", nil
}

func (n *maturityNode) TestMempoolAccept(_ context.Context, raw []byte) (string, error) {
	if _, premature := n.inputs(raw); premature {
		return "bad-txns-premature-spend-of-coinbase", nil
	}
	return "", nil
}

// The scanner at next, at its node's head.
func (f *outboundFixture) scannerAt(t *testing.T, next int64) {
	t.Helper()
	mustExec(t, f.db, `UPDATE chain_sync_checkpoints SET next_position = ?, observed_position = ? WHERE blockchain_id = ?`,
		next, next-1, f.blockchainID)
}

func (f *outboundFixture) coinbaseAt(t *testing.T, coin uuid.UUID, position int64) {
	t.Helper()
	mustExec(t, f.db, `UPDATE bitcoin_utxos SET coinbase = true, observed_position = ? WHERE id = ?`, position, coin)
}

// w13 C2 and C2+: a coinbase deposit joined every consolidation at 6 confirmations and the node refused them all, so
// a depositor a pool pays in coinbases every few blocks held every other deposit back for good. Each coinbase coin
// now waits out its 100 blocks, and the run sends the rest.
func TestAConsolidationLeavesACoinbaseCoinOutUntilItIsAHundredBlocksDeep(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	ordinary := strings.Repeat("a1", 32)
	f.fundDeposit(t, 21, ordinary, 0, 400_000)
	// The scanner's tip is 199: a coin at 100 is exactly 100 blocks deep, one at 101 a block short.
	const next = 200
	node := &maturityNode{immature: map[string]bool{}, spent: map[string]int{}}
	want := map[string]int{ordinary + ":0": 1}
	for index, position := range []int64{70, 100, 101, 130, 160, 190} {
		txid := strings.Repeat(fmt.Sprintf("c%d", index), 32)
		coin, _ := f.fundDeposit(t, byte(30+index), txid, 0, 600_000+int64(index)*10_000)
		f.coinbaseAt(t, coin, position)
		if next-position < 100 {
			node.immature[txid+":0"] = true
		} else {
			want[txid+":0"] = 1
		}
	}
	f.scannerAt(t, next)

	worker := f.sweepWorker(t, node, &stubFees{rate: 10})
	if err := worker.OpenSweep(context.Background(), f.sweepNetwork(), f.sweepSettings()); err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := worker.SweepNext(context.Background(), f.sweepSettings()); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if node.refused != 0 || fmt.Sprint(node.spent) != fmt.Sprint(want) {
		t.Fatalf("the node refused %d sends and took %v, want none refused and %v", node.refused, node.spent, want)
	}
	if left := f.scalar(t, `SELECT count(*) FROM bitcoin_utxos WHERE blockchain_id = ? AND coinbase AND status = 'available'`,
		f.blockchainID); left != "4" {
		t.Fatalf("%s coinbase coins wait, want the 4 younger than 100 blocks", left)
	}
}

// Nothing to consolidate but coins the node would refuse opens no run.
func TestOnlyImmatureCoinbaseCoinsOpenNoConsolidation(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	coin, _ := f.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
	f.coinbaseAt(t, coin, 5)
	f.scannerAt(t, 104)
	worker := f.sweepWorker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10})
	if err := worker.OpenSweep(context.Background(), f.sweepNetwork(), f.sweepSettings()); err != nil {
		t.Fatalf("open: %v", err)
	}
	if runs := f.scalar(t, `SELECT count(*) FROM bitcoin_sweep_runs WHERE blockchain_id = ?`, f.blockchainID); runs != "0" {
		t.Fatalf("%s consolidation runs opened for a coin the node would refuse", runs)
	}
}

// A treasury coin a coinbase created neither funds a payout nor reads as payable until it is 100 blocks deep.
func TestATreasuryCoinbaseCoinPaysOutOnlyOnceItMatures(t *testing.T) {
	t.Parallel()
	for name, testCase := range map[string]struct {
		next      int64
		want      string
		payable0  bool
		unclaimed bool
	}{
		"99 blocks deep": {next: 104, want: "queued/0/-/treasury_funds_insufficient/0/0/0", payable0: true,
			unclaimed: true},
		"100 blocks deep": {next: 105, want: "broadcast/1/-/-/2/1/1"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOutboundFixture(t)
			f.coinbaseAt(t, f.fund(t, nonPalindromicTxID, 0, 900_000), 5)
			f.scannerAt(t, testCase.next)
			testutil.SeedCustodyRoot(t, f.db, uuid.New(), f.blockchainID, f.treasury)
			fees, err := NewPolicyFeeSource(staticEstimator(0.0001), bitcoinutxo.FeeRatePolicy{
				ConfirmationTarget: 6, MinimumSatPerVByte: 1, MaximumSatPerVByte: 10,
			})
			if err != nil {
				t.Fatal(err)
			}
			worker, err := NewWorker(f.store, &stubNode{outcome: SendAccepted}, fees, f.signer, WorkerConfig{
				Owner: "bitcoin-coinbase", NetworkIDs: []uuid.UUID{f.blockchainID},
				LeaseDuration: 5 * time.Minute, CoinLeaseDuration: 10 * time.Minute,
				RetryDelay: time.Second, ProviderID: "bitcoin-core",
			})
			if err != nil {
				t.Fatal(err)
			}
			networks, err := treasurycustody.Overview(context.Background(), f.db, worker.PayoutCeilings())
			if err != nil {
				t.Fatalf("overview: %v", err)
			}
			payable := ""
			for _, network := range networks {
				for _, asset := range network.Assets {
					if asset.AssetID == f.assetID {
						payable = asset.Payable
					}
				}
			}
			if (payable == "0") != testCase.payable0 || payable == "" {
				t.Fatalf("ready to pay out = %q, want zero %v", payable, testCase.payable0)
			}

			f.asRuntime(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10}, func(worker *Worker) {
				f.cycles(t, worker, 3)
			})
			if got := f.outcome(t); got != testCase.want {
				t.Fatalf("outcome = %s, want %s", got, testCase.want)
			}
			// The gate holds it back: a claim refunded after selection refused the coin would read the same above.
			claims := f.scalar(t, `SELECT lease_fencing_token::text FROM withdrawals WHERE id = ?`, f.withdrawalID)
			if testCase.unclaimed && claims != "0" {
				t.Fatalf("the payout was claimed %s times, want none while its only coin is immature", claims)
			}
		})
	}
}
