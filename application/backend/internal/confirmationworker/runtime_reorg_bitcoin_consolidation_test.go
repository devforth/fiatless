package confirmationworker_test

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/bitcoinoutbound"
	btcaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/bitcoin/address"
	bitcoinruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/runtime"
	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

type depositKeys map[string]*btcec.PrivateKey

func (k depositKeys) KeyFor(address string) (*btcec.PrivateKey, error) {
	if key, ok := k[address]; ok {
		return key, nil
	}
	return nil, fmt.Errorf("no deposit key for %s", address)
}

// Two customer deposits confirmed beside a settled payout, and the consolidation lane over them.
type consolidationLane struct {
	versionsLane
	sweep     *bitcoinoutbound.Worker
	sweepSend *versionsSend
	sweepFee  *versionsFees
	settings  bitcoinoutbound.SweepSettings
	bundle    *bitcoinruntime.Bundle
	// The versions' ids, as mined, and their fees.
	sweepTxids, sweepJSON [2]string
	sweepWires            [2][]byte
	sweepFees             [2]int64
	deposits              [2]string
	owned                 int64
}

func seedTwoDeposits(t *testing.T) *consolidationLane {
	t.Helper()
	lane := &consolidationLane{versionsLane: seedTwoBitcoinVersions(t),
		settings: bitcoinoutbound.SweepSettings{MinimumSweepSat: 10_000}}
	lane.armBelowTheRace(t)
	root, keys := uuid.New(), depositKeys{}
	testutil.SeedCustodyRoot(t, lane.db, root, lane.blockchainID, lane.treasury)
	for index, sats := range []int64{400_000, 600_000} {
		key := bitcoinTestKey(byte(21 + index))
		address, _ := bitcoinTaprootAddress(t, key)
		keys[address] = key
		wallet := uuid.New()
		confirmationworker.MustExec(t, lane.db, `
			INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path) VALUES (?, ?, ?, ?, ?)`,
			wallet, address, root, index+1, fmt.Sprintf("m/86'/1'/0'/0/%d", index+1))
		confirmationworker.MustExec(t, lane.db, `
			INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id, actual_address_type, address, status,
			       history_sync_status, history_sync_completed_at, requested_by)
			VALUES (?, ?, ?, ?, 'p2tr', ?, 'active', 'completed', now(), 'consolidation-test')`,
			uuid.New(), lane.blockchainID, wallet, fmt.Sprintf("customer-%d", index), address)
		lane.deposits[index] = lane.outsidePayment(strings.Repeat(string(rune('a'+index)), 64), sats, address)
		lane.node.put(0, versionRaceBlock, lane.deposits[index])
	}
	lane.node.put(0, versionRaceBlock, lane.txJSON[1])
	lane.node.head = versionRaceBlock + 1
	lane.bundle = lane.runtime(t)
	lane.follow(t)
	if err := lane.worker.SettleNext(t.Context()); err != nil {
		t.Fatalf("settle the payout: %v", err)
	}

	treasury, err := bitcoinoutbound.NewTreasurySigner(
		bitcoinTestKey(1), lane.treasury, models.BitcoinSignet, btcaddress.P2TR, &chaincfg.SigNetParams)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := treasury.WithDepositKeys(keys)
	if err != nil {
		t.Fatal(err)
	}
	store, err := bitcoinoutbound.NewStore(lane.db)
	if err != nil {
		t.Fatal(err)
	}
	lane.sweepSend, lane.sweepFee = &versionsSend{}, &versionsFees{rate: 10}
	if lane.sweep, err = bitcoinoutbound.NewWorker(store, lane.sweepSend, lane.sweepFee, signer,
		bitcoinoutbound.SweepSettings{}.SweepWorkerConfig(lane.blockchainID)); err != nil {
		t.Fatal(err)
	}
	lane.owned = lane.ledger(t)
	return lane
}

// One consolidation of both signed twice: the first version's answer was lost and the node then refused it, the second
// is dearer.
func seedTwoConsolidationVersions(t *testing.T) *consolidationLane {
	t.Helper()
	lane := seedTwoDeposits(t)
	lane.openRun(t)
	lane.sendRun(t, bitcoinoutbound.SendAmbiguous, 10)
	lane.sendRun(t, bitcoinoutbound.SendRejected, 10)
	lane.sendRun(t, bitcoinoutbound.SendAccepted, 40)
	lane.readVersions(t)
	return lane
}

func (l *consolidationLane) openRun(t *testing.T) {
	t.Helper()
	if err := l.sweep.OpenSweep(t.Context(),
		bitcoinoutbound.SweepNetworkFor(l.blockchainID, l.assetID, l.treasury), l.settings); err != nil {
		t.Fatalf("open the consolidation: %v", err)
	}
}

// One cycle of the lane at a fee rate, its send answered so; its claim then lapses.
func (l *consolidationLane) sendRun(t *testing.T, outcome bitcoinoutbound.SendOutcome, rate int64) {
	t.Helper()
	if err := l.cycle(t, outcome, rate); (err == nil) != (outcome == bitcoinoutbound.SendAccepted) {
		t.Fatalf("a send answered %s returned %v", outcome, err)
	}
}

func (l *consolidationLane) cycle(t *testing.T, outcome bitcoinoutbound.SendOutcome, rate int64) error {
	t.Helper()
	l.sweepSend.outcome, l.sweepSend.err, l.sweepFee.rate = outcome, nil, rate
	if outcome != bitcoinoutbound.SendAccepted {
		l.sweepSend.err = errors.New("the node answered " + string(outcome))
	}
	err := l.sweep.SweepNext(t.Context(), l.settings)
	confirmationworker.MustExec(t, l.db, `
		UPDATE bitcoin_sweep_runs SET lease_acquired_at = clock_timestamp() - interval '2 minutes',
		       lease_expires_at = clock_timestamp() - interval '1 minute'
		 WHERE blockchain_id = ? AND status = 'signing'`, l.blockchainID)
	return err
}

// The two versions signed, the cheaper first.
func (l *consolidationLane) readVersions(t *testing.T) {
	t.Helper()
	var versions []struct {
		TxID   string `gorm:"column:txid"`
		FeeSat int64  `gorm:"column:fee_sat"`
		Wire   []byte `gorm:"column:signed_transaction_bytes"`
	}
	if err := l.db.Raw(`SELECT txid, fee_sat, signed_transaction_bytes FROM bitcoin_sweep_intents
		 WHERE blockchain_id = ? ORDER BY fee_sat`, l.blockchainID).Scan(&versions).Error; err != nil || len(versions) != 2 {
		t.Fatalf("the lane signed %+v (%v), want two versions", versions, err)
	}
	for index, version := range versions {
		l.sweepTxids[index], l.sweepWires[index], l.sweepFees[index] = version.TxID, version.Wire, version.FeeSat
		l.sweepJSON[index] = l.asMined(t, version.Wire)
	}
}

// The scanner to the head, the confirmations it brings and the coin lane.
func (l *consolidationLane) follow(t *testing.T) {
	t.Helper()
	for _, task := range []string{"canonical-bitcoin-live", "canonical-bitcoin-confirmation"} {
		if err := runBitcoinTask(t, l.bundle.Tasks(), task); err != nil {
			t.Fatalf("%s: %v", task, err)
		}
	}
	l.ingest(t)
}

// The consolidation lane's own tasks.
func (l *consolidationLane) settle(t *testing.T) {
	t.Helper()
	if err := l.sweep.LinkSweeps(t.Context(), l.settings); err != nil {
		t.Errorf("link: %v", err)
	}
	if err := l.sweep.SettleSweeps(t.Context(), l.settings); err != nil {
		t.Errorf("settle: %v", err)
	}
}

func (l versionsLane) ledger(t *testing.T) int64 {
	t.Helper()
	var sats int64
	if err := l.db.Raw(`SELECT (sum(CASE direction WHEN 'credit' THEN amount ELSE -amount END) * 100000000)::bigint
		  FROM ledger_postings WHERE blockchain_id = ?`, l.blockchainID).Row().Scan(&sats); err != nil {
		t.Fatal(err)
	}
	return sats
}

func (l versionsLane) lost(t *testing.T, owned int64) string {
	t.Helper()
	return fmt.Sprintf("%d sat lost", owned-l.ledger(t))
}

// What a Count of the treasury at the head answers.
func (l versionsLane) count(t *testing.T) string {
	t.Helper()
	answer := "open"
	if err := l.db.Transaction(func(tx *gorm.DB) error {
		evaluation, err := treasurycustody.Evaluate(tx, confirmationworker.PostingPaths(), l.blockchainID, l.assetID,
			int64(l.node.head), "")
		if !evaluation.Settled() {
			answer = evaluation.Reason
		}
		return err
	}); err != nil {
		t.Fatalf("evaluate the treasury: %v", err)
	}
	return answer
}

// The runs in the order they opened, what the ledger lost since the consolidation was signed, and the Count's answer.
func (l *consolidationLane) books(t *testing.T) string {
	t.Helper()
	var runs string
	if err := l.db.Raw(`SELECT string_agg(status, ' then ' ORDER BY created_at) FROM bitcoin_sweep_runs
		 WHERE blockchain_id = ?`, l.blockchainID).Row().Scan(&runs); err != nil {
		t.Fatal(err)
	}
	return runs + ", " + l.lost(t, l.owned) + ", count " + l.count(t)
}

// One version of a consolidation confirms, a reorg deeper than the count takes it, and the other lands in its place:
// the ledger loses that version's fee alone.
func TestABitcoinConsolidationIsBookedByWhicheverVersionLandsAcrossAReorg(t *testing.T) {
	t.Parallel()
	const refused, recorded, landed = 0, 1, versionRaceBlock + 2
	for _, race := range []struct {
		name                string
		orphaned, replacing int
		settled             bool
	}{
		{"the recorded version loses to the refused one once the run settled", recorded, refused, true},
		{"the refused version loses to the recorded one once the run settled", refused, recorded, true},
		{"the recorded version loses to the refused one before the run settled", recorded, refused, false},
		{"the recorded version comes back in another block", recorded, recorded, true},
	} {
		t.Run(race.name, func(t *testing.T) {
			lane := seedTwoConsolidationVersions(t)
			lane.node.put(0, landed, lane.sweepJSON[race.orphaned])
			lane.node.put(1, landed+1, lane.sweepJSON[race.replacing])
			lane.node.head = landed + 1
			lane.follow(t)
			status := "broadcast"
			if race.settled {
				lane.settle(t)
				status = "confirmed"
			}
			lane.requireBooks(t, "before the reorg", status, lane.sweepFees[race.orphaned], "open")

			lane.bundle = lane.haltedAndRaised(t, lane.bundle, landed, 2)
			// Detected, the consolidation lane's own tasks run over it; then it confirms.
			mustRunBitcoinTask(t, lane.bundle, "canonical-bitcoin-live")
			lane.settle(t)
			lane.requireBooks(t, "while the other version confirms", "confirmed", 0, "movement_unconfirmed")
			lane.node.head = landed + 4
			lane.follow(t)
			lane.settle(t)
			lane.requireBooks(t, "after the reorg", "confirmed", lane.sweepFees[race.replacing], "open")
			// The cheaper version's coin is the larger one.
			var coins string
			for version, txid := range lane.sweepTxids {
				switch version {
				case race.replacing:
					coins += txid[:4] + ":0 available, "
				case race.orphaned:
					coins += txid[:4] + ":0 available off chain, "
				}
			}
			lane.requireCoins(t, "after the reorg", coins+"0123:0 spent, bbbb:0 spent, aaaa:0 spent, "+
				lane.txids[1][:4]+":1 available | next 15 replay 15")
		})
	}
}

// A run that gave up signed transactions a node or a miner still holds: whichever of them stands on the chain after a
// reorg is booked, the treasury can be counted, and the lane sends none of them again.
func TestABitcoinConsolidationGivenUpIsBookedByWhateverLandsAcrossAReorg(t *testing.T) {
	t.Parallel()
	const landed = versionRaceBlock + 2
	for name, race := range map[string]func(t *testing.T, lane *consolidationLane) (string, string, int64){
		"every send of its two versions was refused": func(t *testing.T, lane *consolidationLane) (string, string, int64) {
			lane.openRun(t)
			lane.refusedToTheEnd(t, 10, 13)
			lane.readVersions(t)
			return lane.sweepJSON[0], lane.sweepJSON[1], lane.sweepFees[1]
		},
		"it lost its coins to an earlier run given up": func(t *testing.T, lane *consolidationLane) (string, string, int64) {
			lane.openRun(t)
			lane.refusedToTheEnd(t, 10)
			lane.openRun(t)
			lane.sendRun(t, bitcoinoutbound.SendAccepted, 13)
			lane.readVersions(t)
			return lane.sweepJSON[0], lane.sweepJSON[1], lane.sweepFees[1]
		},
		"it lost its coins to a transaction altered on its way": func(t *testing.T, lane *consolidationLane) (string, string, int64) {
			lane.openRun(t)
			lane.sendRun(t, bitcoinoutbound.SendAmbiguous, 10)
			lane.sendRun(t, bitcoinoutbound.SendRejected, 10)
			lane.sendRun(t, bitcoinoutbound.SendAccepted, 40)
			lane.readVersions(t)
			return lane.altered(t, lane.sweepTxids[1]), lane.sweepJSON[0], lane.sweepFees[0]
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lane := seedTwoDeposits(t)
			first, second, fee := race(t, lane)
			lane.node.put(0, landed, first)
			lane.node.put(1, landed+1, second)
			lane.node.head = landed + 1
			lane.live(t)
			before := lane.books(t)
			if !strings.Contains(before, "failed, ") || strings.Contains(before, "broadcast") {
				t.Fatalf("before the reorg: %s, want every run given up", before)
			}
			lane.sweepSend.wires = nil
			lane.bundle = lane.haltedAndRaised(t, lane.bundle, landed, 2)
			lane.node.head = landed + 4
			lane.live(t)
			after, _, _ := strings.Cut(before, ",")
			lane.requireBooks(t, "after the reorg", after, fee, "open")

			// Another reorg, and the first one stands again.
			lane.node.put(2, landed+1, lane.sweepJSON[0])
			lane.bundle = lane.haltedAndRaised(t, lane.bundle, landed, 5)
			lane.node.head = landed + 7
			lane.live(t)
			lane.requireBooks(t, "after the second reorg", after, lane.sweepFees[0], "open")
			if sent := len(lane.sweepSend.wires); sent != 0 {
				t.Fatalf("a run given up was sent %d times", sent)
			}
		})
	}
}

// A reorg takes a settled consolidation and no version of it comes back by itself: each cycle of the lane sends the one
// that had confirmed, byte for byte, until a version stands on the chain, and the ledger is whole again.
func TestABitcoinConsolidationAReorgTookIsSentUntilAVersionLands(t *testing.T) {
	t.Parallel()
	const landed = versionRaceBlock + 2
	lane := seedTwoConsolidationVersions(t)
	lane.node.put(0, landed, lane.sweepJSON[0])
	lane.node.head = landed + 1
	lane.live(t)
	lane.requireBooks(t, "before the reorg", "confirmed", lane.sweepFees[0], "open")
	lane.sweepSend.wires = nil

	lane.bundle = lane.haltedAndRaised(t, lane.bundle, landed, 2)
	lane.node.head = landed + 4
	lane.live(t)
	if len(lane.sweepSend.wires) != 4 {
		t.Fatalf("four cycles sent %d wires, want the version that had confirmed each time", len(lane.sweepSend.wires))
	}
	for _, wire := range lane.sweepSend.wires {
		if !bytes.Equal(wire, lane.sweepWires[0]) {
			t.Fatal("the lane sent other bytes than those that had confirmed")
		}
	}
	lane.requireBooks(t, "off the chain", "confirmed", 0, "open")

	lane.node.put(1, landed+5, lane.sweepJSON[1])
	lane.node.head = landed + 5
	lane.live(t)
	if len(lane.sweepSend.wires) != 4 {
		t.Fatal("the consolidation went out again beside its other version on chain")
	}
	lane.node.head = landed + 7
	lane.live(t)
	lane.requireBooks(t, "once the other version landed", "confirmed", lane.sweepFees[1], "open")
}

// Cycles of the lane whose every send is refused, at each rate and then at the last, until the run gives up.
func (l *consolidationLane) refusedToTheEnd(t *testing.T, rates ...int64) {
	t.Helper()
	for cycle := range 30 {
		if err := l.cycle(t, bitcoinoutbound.SendRejected, rates[min(cycle, len(rates)-1)]); err == nil {
			return
		} else if !errors.Is(err, bitcoinoutbound.ErrSweepNotSent) {
			t.Fatal(err)
		}
	}
	t.Fatal("the run never gave up")
}

// A signed version changed so that its id is another and its outputs are the same.
func (l *consolidationLane) altered(t *testing.T, txid string) string {
	t.Helper()
	var signed []byte
	if err := l.db.Raw(`SELECT signed_transaction_bytes FROM bitcoin_sweep_intents WHERE blockchain_id = ? AND txid = ?`,
		l.blockchainID, txid).Row().Scan(&signed); err != nil {
		t.Fatal(err)
	}
	signed[0]++ // the version number
	return l.asMined(t, signed)
}

// The scanner, the coin lane and the consolidation lane, a few cycles of each.
func (l *consolidationLane) live(t *testing.T) {
	t.Helper()
	for range 4 {
		l.follow(t)
		l.sweepSend.outcome, l.sweepSend.err = bitcoinoutbound.SendAccepted, nil
		if err := l.sweep.SweepNext(t.Context(), l.settings); err != nil {
			t.Fatalf("the consolidation lane: %v", err)
		}
		l.settle(t)
	}
}

func (l *consolidationLane) requireBooks(t *testing.T, when, status string, lost int64, count string) {
	t.Helper()
	if got, want := l.books(t), fmt.Sprintf("%s, %d sat lost, count %s", status, lost, count); got != want {
		t.Fatalf("%s: %s, want %s", when, got, want)
	}
}
