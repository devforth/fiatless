package confirmationworker_test

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/bitcoinutxo"
	bitcoinruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/runtime"
	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// halted-scanner.md#reorg-past-depth: the count raised, the depth raised under it, the halt cleared.
func (l versionsLane) raisedPastTheReorg(t *testing.T, count int64) *bitcoinruntime.Bundle {
	t.Helper()
	testutil.NextVersionOfThePolicy(t, l.db, l.blockchainID, count)
	config := bitcoinLaneConfig("bitcoin-versions-runtime")
	config.MaxReorgDepth = uint64(count - 1)
	bundle, err := bitcoinruntime.New(l.db, l.node, bitcoinruntime.Network{
		BlockchainID: l.blockchainID, Reference: bitcoinruntime.SignetReference}, config)
	if err != nil {
		t.Fatalf("compose at the raised depth: %v", err)
	}
	if err := bundle.Provision(t.Context()); err != nil {
		t.Fatalf("provision at the raised depth: %v", err)
	}
	if _, err := ops.ClearHalt(t.Context(), l.db, ops.ClearHaltRequest{NetworkID: l.blockchainID,
		ConsoleDoor: clearHaltDoor(t, l.db, l.blockchainID, "the replaced blocks were counted")}); err != nil {
		t.Fatalf("clear the halt: %v", err)
	}
	return bundle
}

func (l versionsLane) ingest(t *testing.T) {
	t.Helper()
	ingester, err := bitcoinutxo.NewIngester(l.db, l.blockchainID, &chaincfg.SigNetParams, bitcoinutxo.IngestConfig{})
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := ingester.RunOnce(t.Context()); err != nil {
			t.Fatalf("ingest: %v", err)
		}
	}
}

func (l versionsLane) outsidePayment(txid string, sats int64, to string) string {
	return fmt.Sprintf(`{"txid":%q,"vin":[{"txid":%q,"vout":0,"prevout":{"value":1.00000000,`+
		`"scriptPubKey":{"address":%q}}}],"vout":[{"value":%s,"n":0,"scriptPubKey":{"address":%q}}]}`,
		txid, strings.Repeat("9", 63)+txid[:1], bitcoinMinerAddress, satoshisAsBTC(sats), to)
}

// A signed transaction as Core >= 25 serves it at verbosity 3: every input carries its prevout.
func (l versionsLane) asMined(t *testing.T, signed []byte) string {
	t.Helper()
	var tx wire.MsgTx
	if err := tx.Deserialize(bytes.NewReader(signed)); err != nil {
		t.Fatal(err)
	}
	var inputs, outputs []string
	for _, input := range tx.TxIn {
		var coin struct {
			Address   string `gorm:"column:address"`
			Script    string `gorm:"column:script"`
			AmountSat int64  `gorm:"column:amount_sat"`
		}
		if err := l.db.Raw(`SELECT address, encode(script_pubkey, 'hex') AS script, amount_sat FROM bitcoin_utxos
			 WHERE blockchain_id = ? AND txid = ? AND vout = ?`, l.blockchainID, input.PreviousOutPoint.Hash.String(),
			input.PreviousOutPoint.Index).Scan(&coin).Error; err != nil || coin.Address == "" {
			t.Fatalf("the coin %s the transaction spends: %+v (%v)", input.PreviousOutPoint, coin, err)
		}
		inputs = append(inputs, fmt.Sprintf(`{"txid":%q,"vout":%d,"prevout":{"value":%s,`+
			`"scriptPubKey":{"address":%q,"type":"witness_v1_taproot","hex":%q}}}`, input.PreviousOutPoint.Hash,
			input.PreviousOutPoint.Index, satoshisAsBTC(coin.AmountSat), coin.Address, coin.Script))
	}
	for index, output := range tx.TxOut {
		_, addresses, _, err := txscript.ExtractPkScriptAddrs(output.PkScript, &chaincfg.SigNetParams)
		if err != nil || len(addresses) != 1 {
			t.Fatalf("output %d pays %v (%v)", index, addresses, err)
		}
		outputs = append(outputs, fmt.Sprintf(`{"value":%s,"n":%d,"scriptPubKey":{"address":%q}}`,
			satoshisAsBTC(output.Value), index, addresses[0].EncodeAddress()))
	}
	return fmt.Sprintf(`{"txid":%q,"vin":[%s],"vout":[%s]}`, tx.TxHash(), strings.Join(inputs, ","), strings.Join(outputs, ","))
}

// Every coin, the largest first, "off chain" with its creator; then the coin cursor.
func (l versionsLane) coins(t *testing.T) string {
	t.Helper()
	var state string
	if err := l.db.Raw(`
		SELECT (SELECT string_agg(left(coin.txid, 4) || ':' || coin.vout || ' ' || coin.status ||
		                          CASE creator.state WHEN 'reverted' THEN ' off chain' ELSE '' END,
		                          ', ' ORDER BY coin.amount_sat DESC)
		          FROM bitcoin_utxos AS coin JOIN chain_transactions AS creator ON creator.id = coin.chain_transaction_id
		         WHERE coin.blockchain_id = ?) ||
		       (SELECT ' | next ' || next_position || ' replay ' || replay_position
		          FROM bitcoin_utxo_ingestion_cursors WHERE blockchain_id = ?)`,
		l.blockchainID, l.blockchainID).Row().Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

func (l versionsLane) requireCoins(t *testing.T, when, want string) {
	t.Helper()
	if got := l.coins(t); got != want {
		t.Fatalf("%s:\n got %s\nwant %s", when, got, want)
	}
}

func mustRunBitcoinTask(t *testing.T, bundle *bitcoinruntime.Bundle, prefix string) {
	t.Helper()
	if err := runBitcoinTask(t, bundle.Tasks(), prefix); err != nil {
		t.Fatalf("%s: %v", prefix, err)
	}
}

// The scanner meets a branch deeper than its depth and halts; the runbook brings it back.
func (l versionsLane) haltedAndRaised(t *testing.T, bundle *bitcoinruntime.Bundle, position, depth uint64) *bitcoinruntime.Bundle {
	t.Helper()
	l.node.fork(position, depth)
	if err := runBitcoinTask(t, bundle.Tasks(), "canonical-bitcoin-live"); err == nil ||
		!strings.Contains(err.Error(), "reorg_depth_exceeded") {
		t.Fatalf("a reorg of %d blocks at depth %d = %v, want the halt", depth, bitcoinLaneReorgDepth, err)
	}
	return l.raisedPastTheReorg(t, int64(depth)+1)
}

// The rewind commits and the new branch's first block is late, so the coin lane runs before anything of it is stored.
func (l versionsLane) ingestBetweenTheRewindAndTheNewBranch(t *testing.T, bundle *bitcoinruntime.Bundle, first uint64) {
	t.Helper()
	l.node.withheld = first
	if err := runBitcoinTask(t, bundle.Tasks(), "canonical-bitcoin-live"); err == nil ||
		!strings.Contains(err.Error(), "read_block_failed") {
		t.Fatalf("the scanner over a block the node does not have = %v, want its failed read", err)
	}
	l.ingest(t)
	l.node.withheld = 0
}

// A payout waits in the mempool while an outside deposit takes the coin cursor past the tip; the branch that wins has
// the payout below that cursor.
func TestABitcoinPayoutThatLandsBelowTheCoinCursorAfterAReorgSettles(t *testing.T) {
	t.Parallel()
	lane := seedTwoBitcoinVersions(t)
	lane.armBelowTheRace(t)
	deposit := lane.outsidePayment(strings.Repeat("d", 64), 450_000, lane.treasury)
	lane.node.put(0, versionRaceBlock, deposit)
	lane.node.put(1, versionRaceBlock, lane.txJSON[1])
	lane.node.put(1, versionRaceBlock+1, deposit)
	lane.node.head = versionRaceBlock + 1
	bundle := lane.runtime(t)
	mustRunBitcoinTask(t, bundle, "canonical-bitcoin-live")
	mustRunBitcoinTask(t, bundle, "canonical-bitcoin-confirmation")
	lane.ingest(t)
	lane.requireCoins(t, "before the reorg", "0123:0 reserved, dddd:0 available | next 12 replay 12")

	bundle = lane.haltedAndRaised(t, bundle, versionRaceBlock, 2)
	lane.ingestBetweenTheRewindAndTheNewBranch(t, bundle, versionRaceBlock)
	lane.requireCoins(t, "after the rewind", "0123:0 reserved, dddd:0 available off chain | next 11 replay 11")
	lane.node.head = versionRaceBlock + 4
	mustRunBitcoinTask(t, bundle, "canonical-bitcoin-live")
	mustRunBitcoinTask(t, bundle, "canonical-bitcoin-confirmation")
	lane.ingest(t)
	lane.requireCoins(t, "after the reorg", fmt.Sprintf(
		"0123:0 spent, dddd:0 available, %s:1 available | next 13 replay 13", lane.txids[1][:4]))
	if err := lane.worker.SettleNext(t.Context()); err != nil {
		t.Fatalf("settle the payout: %v", err)
	}
	if got, want := lane.payout(t), "confirmed tx="+lane.txids[1]+" account=active"; got != want {
		t.Fatalf("the payout ended as %q, want %q", got, want)
	}
	lane.paysAgain(t)
}

// Every block is replaced while a consolidation holds two customers' coins and a later payout the first one's change.
// Read again in other blocks of the new branch, each coin stays as it was held and is spent once.
func TestCoinsReadAgainAfterAReorgAreSpentOnceAndNoneStaysHeld(t *testing.T) {
	t.Parallel()
	lane := seedTwoConsolidationVersions(t)
	const outside = versionRaceBlock + 2
	returning := lane.outsidePayment(strings.Repeat("d", 64), 450_000, lane.treasury)
	lane.node.put(0, outside, returning)
	lane.node.put(0, outside, lane.outsidePayment(strings.Repeat("e", 64), 20_000, lane.treasury))
	lane.node.head = outside + 1
	lane.follow(t)
	later, laterID, laterFee := lane.sendAnotherPayout(t)
	first := lane.txids[1][:4]
	lane.requireCoins(t, "before the reorg", fmt.Sprintf("0123:0 spent, bbbb:0 reserved, dddd:0 reserved, "+
		"aaaa:0 reserved, %s:1 reserved, eeee:0 available | next 14 replay 14", first))

	lane.node.put(1, versionRaceBlock, lane.txJSON[1])
	lane.node.put(1, versionRaceBlock, returning)
	lane.node.put(1, versionRaceBlock+1, later)
	lane.node.put(1, versionRaceBlock+2, lane.deposits[0])
	lane.node.put(1, versionRaceBlock+2, lane.deposits[1])
	lane.node.put(1, versionRaceBlock+3, lane.sweepJSON[1])
	lane.bundle = lane.haltedAndRaised(t, lane.bundle, versionRaceBlock, 4)
	lane.ingestBetweenTheRewindAndTheNewBranch(t, lane.bundle, versionRaceBlock)
	lane.requireCoins(t, "after the rewind", fmt.Sprintf("0123:0 spent, bbbb:0 reserved off chain, "+
		"dddd:0 reserved off chain, aaaa:0 reserved off chain, %s:1 reserved off chain, eeee:0 available off chain"+
		" | next 11 replay 11", first))
	lane.node.head = versionRaceBlock + 8
	lane.follow(t)
	lane.settle(t)
	for range 2 {
		if err := lane.worker.SettleNext(t.Context()); err != nil {
			t.Fatalf("settle the payouts: %v", err)
		}
	}
	lane.requireCoins(t, "after the reorg", fmt.Sprintf("%s:0 available, 0123:0 spent, bbbb:0 spent, dddd:0 spent, "+
		"aaaa:0 spent, %s:1 spent, %s:1 available, eeee:0 available off chain | next 15 replay 15",
		lane.sweepTxids[1][:4], first, laterID[:4]))
	if got, want := lane.payouts(t), "confirmed,confirmed"; got != want {
		t.Fatalf("the payouts are %s, want %s", got, want)
	}
	if got, want := lane.books(t), fmt.Sprintf("confirmed, %d sat lost, count open",
		500_000+laterFee+lane.sweepFees[1]); got != want {
		t.Fatalf("the books: %s, want %s", got, want)
	}
}

// A run of the coin lane that chose its window before the rewind is waited for, not stepped over, and no deadlock ends
// either: it needs the blocks the rewind takes.
func TestARewindWaitsForACoinRunInFlight(t *testing.T) {
	t.Parallel()
	for _, run := range []struct{ name, waits string }{
		{"the network's first run", "INSERT INTO bitcoin_utxo_ingestion_cursors"},
		{"a later run", "LEAST(next_position"},
	} {
		t.Run(run.name, func(t *testing.T) {
			lane := seedTwoBitcoinVersions(t)
			lane.armBelowTheRace(t)
			if run.name == "a later run" {
				lane.ingest(t)
			}
			deposit := lane.outsidePayment(strings.Repeat("d", 64), 450_000, lane.treasury)
			lane.node.put(0, versionRaceBlock, deposit)
			lane.node.put(1, versionRaceBlock+1, deposit)
			lane.node.head = versionRaceBlock + 1
			bundle := lane.runtime(t)
			mustRunBitcoinTask(t, bundle, "canonical-bitcoin-live")
			mustRunBitcoinTask(t, bundle, "canonical-bitcoin-confirmation")
			bundle = lane.haltedAndRaised(t, bundle, versionRaceBlock, 2)

			ingester, err := bitcoinutxo.NewIngester(lane.db, lane.blockchainID, &chaincfg.SigNetParams, bitcoinutxo.IngestConfig{})
			if err != nil {
				t.Fatal(err)
			}
			busy := lane.db.Begin()
			t.Cleanup(func() { busy.Rollback() })
			confirmationworker.MustExec(t, busy, `LOCK TABLE bitcoin_utxos IN SHARE MODE`)
			ran, rewound := make(chan error, 1), make(chan error, 1)
			go func() {
				_, err := ingester.RunOnce(t.Context())
				ran <- err
			}()
			testutil.WaitForLockWait(t, lane.db, "INSERT INTO bitcoin_utxos")
			go func() { rewound <- runBitcoinTask(t, bundle.Tasks(), "canonical-bitcoin-live") }()
			testutil.WaitForLockWait(t, lane.db, run.waits)
			if err := busy.Commit().Error; err != nil {
				t.Fatal(err)
			}
			if err := <-ran; err != nil {
				t.Fatalf("the coin run: %v", err)
			}
			if err := <-rewound; err != nil {
				t.Fatalf("the rewind: %v", err)
			}
			lane.requireCoins(t, "after the rewind", "0123:0 reserved, dddd:0 available | next 11 replay 11")
		})
	}
}

// Signs and sends one more payout: as mined, its id and its fee.
func (l versionsLane) sendAnotherPayout(t *testing.T) (string, string, int64) {
	t.Helper()
	later := seedBitcoinWithdrawal(t, l.db, l.blockchainID, l.assetID)
	if err := l.worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("send a later payout: %v", err)
	}
	var version struct {
		TxID   string `gorm:"column:txid"`
		FeeSat int64  `gorm:"column:fee_sat"`
		Wire   []byte `gorm:"column:signed_transaction_bytes"`
	}
	if err := l.db.Raw(`SELECT version.txid, version.fee_sat, signed.signed_transaction_bytes
		  FROM bitcoin_transaction_intents AS version
		  JOIN signed_transaction_intents AS signed ON signed.id = version.signed_transaction_intent_id
		 WHERE version.withdrawal_id = ?`, later).Scan(&version).Error; err != nil || version.TxID == "" {
		t.Fatalf("the later payout signed %+v (%v)", version, err)
	}
	return l.asMined(t, version.Wire), version.TxID, version.FeeSat
}

func (l versionsLane) payouts(t *testing.T) string {
	t.Helper()
	var state string
	if err := l.db.Raw(`SELECT string_agg(status, ',') FROM withdrawals WHERE blockchain_id = ?`,
		l.blockchainID).Row().Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}
