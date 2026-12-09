package bitcoinoutbound

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	chainbitcoin "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin"
	bitcoinruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/runtime"
	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/pkg/httpclient"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var errUnread = errors.New("the depth check runs before the node is read")

type unreadNode struct{}

func (unreadNode) BlockCount(context.Context) (uint64, error)        { return 0, errUnread }
func (unreadNode) BlockHash(context.Context, uint64) (string, error) { return "", errUnread }
func (unreadNode) Block(context.Context, string, int) (json.RawMessage, error) {
	return nil, errUnread
}
func (unreadNode) StreamBlock(context.Context, string, func(*httpclient.JSONStream) error) error {
	return errUnread
}
func (unreadNode) ChainInfo(context.Context) (chainbitcoin.ChainInfo, error) {
	return chainbitcoin.ChainInfo{}, errUnread
}

// The runtime each finding's one-block reorg needed: the shipped defaults, over the fixture's count-1 policy.
func (f *outboundFixture) composeFiveDeepRuntime(t *testing.T) error {
	t.Helper()
	var err error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		_, err = bitcoinruntime.New(runtime, unreadNode{}, bitcoinruntime.Network{
			BlockchainID: f.blockchainID, Reference: bitcoinruntime.SignetReference,
		}, bitcoinruntime.Config{Owner: "bitcoin-scanner", RequiredConfirmations: 6, MaxReorgDepth: 5})
	})
	return err
}

// The dearer of two versions of one consolidation lands, is linked, materialised and settles the run.
func (f *outboundFixture) settledConsolidation(t *testing.T) (runID uuid.UUID, txid string) {
	t.Helper()
	ctx, settings, fees := context.Background(), f.sweepSettings(), &stubFees{rate: 10}
	worker, runID := f.heldConsolidation(t, &scriptedNode{outcome: SendAccepted}, fees)
	coins := f.reservedCoins(t)
	mustExec(t, f.db, `ALTER TABLE bitcoin_sweep_intents DISABLE TRIGGER bitcoin_sweep_intents_immutable`)
	mustExec(t, f.db, `UPDATE bitcoin_sweep_intents SET created_at = clock_timestamp() - interval '3 hours'
		 WHERE run_id = ?`, runID)
	mustExec(t, f.db, `ALTER TABLE bitcoin_sweep_intents ENABLE TRIGGER bitcoin_sweep_intents_immutable`)
	fees.rate = 11
	f.rebroadcastDue(t, runID)
	if err := worker.SweepNext(ctx, settings); err != nil || f.sweepState(t, runID) != "broadcast/1/2/2" {
		t.Fatalf("re-price: %v, run %s; want two versions over the same coins", err, f.sweepState(t, runID))
	}
	var dearer struct {
		TxID     string `gorm:"column:txid"`
		Treasury int64  `gorm:"column:treasury_sat"`
		Fee      int64  `gorm:"column:fee_sat"`
	}
	if err := f.db.Raw(`SELECT txid, treasury_sat, fee_sat FROM bitcoin_sweep_intents WHERE run_id = ?
		 ORDER BY fee_sat DESC LIMIT 1`, runID).Scan(&dearer).Error; err != nil {
		t.Fatal(err)
	}
	f.observeConsolidation(t, dearer.TxID, coins, dearer.Treasury, dearer.Fee)
	if err := worker.LinkSweeps(ctx, settings); err != nil {
		t.Fatalf("link: %v", err)
	}
	processor, err := confirmationworker.NewProcessor(f.db, "bitcoin-confirmations")
	if err != nil {
		t.Fatal(err)
	}
	if err := processor.ProcessNext(ctx, f.blockchainID, chainbitcoin.Stream); err != nil {
		t.Fatalf("materialise: %v", err)
	}
	if err := worker.SettleSweeps(ctx, settings); err != nil {
		t.Fatalf("settle: %v", err)
	}
	return runID, dearer.TxID
}

// Specula bitcoin-versions BV-1 to BV-7, each up to the one-block reorg that harmed it on a network confirming at
// 1 under a scanner following five-deep reorgs: no runtime following that reorg composes there now.
func TestNoBitcoinRuntimeFollowsAReorgAsDeepAsTheCount(t *testing.T) {
	t.Parallel()
	const coin = nonPalindromicTxID + ":0"
	for _, finding := range []struct {
		name string
		// Reaches the state the reorg harmed and reads it, with what it must read.
		reach func(t *testing.T, f *outboundFixture) (got, want string)
	}{
		{"BV-1 a settled version whose sibling then lands", func(t *testing.T, f *outboundFixture) (string, string) {
			f.fund(t, nonPalindromicTxID, 0, 900_000)
			_, second := f.twoVersions(t)
			f.observeSpend(t, second.TxID, []string{coin})
			f.settleAsRuntime(t)
			return f.reorgState(t), "confirmed tx=" + second.TxID + " cases= account=active"
		}},
		{"BV-2 a settled cheaper version", func(t *testing.T, f *outboundFixture) (string, string) {
			f.fund(t, nonPalindromicTxID, 0, 900_000)
			first, _ := f.twoVersions(t)
			f.observeSpend(t, first.TxID, []string{coin})
			f.settleAsRuntime(t)
			return f.reorgState(t), "confirmed tx=" + first.TxID + " cases= account=active"
		}},
		{"BV-3 a version ingested before it settled", func(t *testing.T, f *outboundFixture) (string, string) {
			f.fund(t, nonPalindromicTxID, 0, 900_000)
			_, second := f.twoVersions(t)
			f.observeSpend(t, second.TxID, []string{coin})
			return f.scalar(t, `SELECT status || ' by ' || spent_by_txid FROM bitcoin_utxos WHERE txid = ? AND vout = 0`,
				nonPalindromicTxID), "spent by " + second.TxID
		}},
		{"BV-4 a payout over a version's change", func(t *testing.T, f *outboundFixture) (string, string) {
			f.fund(t, nonPalindromicTxID, 0, 900_000)
			first, _ := f.twoVersions(t)
			f.observeSpend(t, first.TxID, []string{coin})
			mustExec(t, f.db, `
				INSERT INTO bitcoin_utxos (id, blockchain_id, txid, vout, address, script_pubkey, amount_sat,
					observed_block_id, observed_position, chain_transaction_id, status)
				SELECT ?, ?, ?, 1, ?, ?, 398440, inclusion_block_id, inclusion_position, id, 'available'
				  FROM chain_transactions WHERE tx_hash = ?`,
				uuid.New(), f.blockchainID, first.TxID, f.treasury, f.script, first.TxID)
			f.withdrawalID = f.seedWithdrawal(t, "0.001")
			f.asRuntime(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10}, func(w *Worker) { f.cycles(t, w, 1) })
			return f.scalar(t, `SELECT w.status || ' over ' || coin.txid || ':' || coin.vout FROM withdrawals AS w
				  JOIN bitcoin_utxo_reservations AS held ON held.withdrawal_id = w.id
				  JOIN bitcoin_utxos AS coin ON coin.reserved_by_reservation_id = held.id
				 WHERE w.id = ?`, f.withdrawalID), "broadcast over " + first.TxID + ":1"
		}},
		{"BV-5 a version the ingester passed", func(t *testing.T, f *outboundFixture) (string, string) {
			f.fund(t, nonPalindromicTxID, 0, 900_000)
			_, second := f.twoVersions(t)
			f.observeSpend(t, second.TxID, []string{coin})
			return f.scalar(t, `SELECT (cursor.next_position > landed.inclusion_position)::text
				  FROM bitcoin_utxo_ingestion_cursors AS cursor, chain_transactions AS landed
				 WHERE cursor.blockchain_id = ? AND landed.tx_hash = ?`, f.blockchainID, second.TxID), "true"
		}},
		{"BV-6 a settled consolidation with a sibling", func(t *testing.T, f *outboundFixture) (string, string) {
			runID, _ := f.settledConsolidation(t)
			return f.scalar(t, `SELECT status FROM bitcoin_sweep_runs WHERE id = ?`, runID), "confirmed"
		}},
		{"BV-7 a payout over a settled consolidation's output", func(t *testing.T, f *outboundFixture) (string, string) {
			_, txid := f.settledConsolidation(t)
			f.asRuntime(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10}, func(w *Worker) { f.cycles(t, w, 1) })
			return f.scalar(t, `SELECT w.status || ' over ' || coin.txid FROM withdrawals AS w
				  JOIN bitcoin_utxo_reservations AS held ON held.withdrawal_id = w.id
				  JOIN bitcoin_utxos AS coin ON coin.reserved_by_reservation_id = held.id
				 WHERE w.id = ?`, f.withdrawalID), "broadcast over " + txid
		}},
	} {
		t.Run(finding.name, func(t *testing.T) {
			f := newOutboundFixture(t)
			if got, want := finding.reach(t, f); got != want {
				t.Fatalf("premise: %s, want %s", got, want)
			}
			want := "BITCOIN_CANONICAL_MAX_REORG_DEPTH 5 must be below the 1 confirmations"
			if err := f.composeFiveDeepRuntime(t); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("the runtime that follows this reorg = %v, want the refusal %q", err, want)
			}
		})
	}
}
