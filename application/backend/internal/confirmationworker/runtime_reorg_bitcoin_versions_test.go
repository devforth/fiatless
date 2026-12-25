package confirmationworker_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/bitcoinoutbound"
	"github.com/devforth/fiatless/application/backend/internal/bitcoinutxo"
	btcaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/bitcoin/address"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/bitcointest"
	bitcoinruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A payout signs twice over one coin (a lost answer, then a dearer version the node accepts), two miners find the
// next block at once with one version each, and the other branch wins: the real worker, runtime, rewind and settlement.
func TestABitcoinPayoutEndsByWhicheverVersionLandsAcrossAReorg(t *testing.T) {
	t.Parallel()
	const lost, recorded = 0, 1
	for _, race := range []struct {
		name                string
		orphaned, replacing int
		restart             bool
	}{
		{"the recorded version loses to the lost-answer one", recorded, lost, false},
		{"the lost-answer version loses to the recorded one", lost, recorded, false},
		{"the lost-answer version loses to the recorded one while the process is down", lost, recorded, true},
		{"the lost-answer version comes back in the other block", lost, lost, false},
		{"the recorded version comes back in the other block", recorded, recorded, false},
	} {
		t.Run(race.name, func(t *testing.T) {
			lane := seedTwoBitcoinVersions(t)
			lane.armBelowTheRace(t)
			lane.node.put(0, versionRaceBlock, lane.txJSON[race.orphaned])
			lane.node.put(1, versionRaceBlock, lane.txJSON[race.replacing])

			bundle := lane.runtime(t)
			if err := runBitcoinTask(t, bundle.Tasks(), "canonical-bitcoin-live"); err != nil {
				t.Fatalf("import block %d: %v", versionRaceBlock, err)
			}
			lane.node.fork(versionRaceBlock, 1)
			if race.restart {
				bundle = lane.runtime(t)
			}
			if err := runBitcoinTask(t, bundle.Tasks(), "canonical-bitcoin-live"); err != nil {
				t.Fatalf("the live scanner failed on a one-block reorg of a payout version: %v", err)
			}
			if halted := lane.halted(t); halted != "-" {
				t.Fatalf("the reorg halted the Bitcoin chain: %s", halted)
			}
			want := "broadcast tx=" + lane.txids[recorded] + " account=active"
			if got := lane.payout(t); got != want {
				t.Fatalf("after the reorg the payout is %q, want %q", got, want)
			}

			if err := runBitcoinTask(t, bundle.Tasks(), "canonical-bitcoin-confirmation"); err != nil {
				t.Fatalf("confirm the landed version: %v", err)
			}
			ingester, err := bitcoinutxo.NewIngester(
				lane.db, lane.blockchainID, &chaincfg.SigNetParams, bitcoinutxo.IngestConfig{})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ingester.RunOnce(t.Context()); err != nil {
				t.Fatalf("ingest the landed version's spend: %v", err)
			}
			if err := lane.worker.SettleNext(t.Context()); err != nil {
				t.Fatalf("settle the payout: %v", err)
			}
			want = "confirmed tx=" + lane.txids[race.replacing] + " account=active"
			if got := lane.payout(t); got != want {
				t.Fatalf("the payout ended as %q, want %q", got, want)
			}
			lane.paysAgain(t)
		})
	}
}

// The coin lane has read a payout's version, and nothing settled it, when a reorg takes it and a transaction made
// outside with the treasury's key takes its coins, in the block that makes them. Once that one confirms, the door for
// what it paid ends the payout, the other refuses, and the ledger lost what the chain did.
func TestAPayoutWhoseCoinsAnotherTransactionTakesAfterAReorgEndsThroughItsDoor(t *testing.T) {
	t.Parallel()
	spender := strings.Repeat("f7", 32)
	for name, paid := range map[string]bool{"it pays the destination": true, "it pays another address": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lane := seedTwoBitcoinVersions(t)
			lane.armBelowTheRace(t)
			bundle := lane.runtime(t)
			live := func() { mustRunBitcoinTask(t, bundle, "canonical-bitcoin-live"); lane.ingest(t) }
			confirm := func() { mustRunBitcoinTask(t, bundle, "canonical-bitcoin-confirmation"); lane.ingest(t) }
			// An earlier payout's change and a deposit: the two coins.
			deposit := lane.outsidePayment(strings.Repeat("d", 64), 450_000, lane.treasury)
			for branch := range uint64(2) {
				lane.node.put(branch, versionRaceBlock, lane.txJSON[1])
				lane.node.put(branch, versionRaceBlock, deposit)
			}
			lane.node.head = versionRaceBlock + 1
			live()
			confirm()
			if err := lane.worker.SettleNext(t.Context()); err != nil {
				t.Fatalf("settle the earlier payout: %v", err)
			}
			lane.countFirst(t) // of a block the reorg takes, above where the taking one lands
			owned := lane.ledger(t)
			mined, txid, _ := lane.sendAnotherPayout(t)
			var destination string
			var lost int64
			if err := lane.db.Raw(`
				SELECT withdrawal.id, withdrawal.destination_address, version.recipient_sat + version.fee_sat
				  FROM withdrawals AS withdrawal JOIN bitcoin_transaction_intents AS version
				    ON version.withdrawal_id = withdrawal.id WHERE version.txid = ?`, txid).
				Row().Scan(&lane.withdrawalID, &destination, &lost); err != nil {
				t.Fatal(err)
			}
			taking := strings.Replace(mined, txid, spender, 1)
			if !paid {
				taking = strings.Replace(taking, destination, bitcoinMinerAddress, 1)
			}
			lane.node.put(0, versionRaceBlock+2, mined)
			lane.node.put(1, versionRaceBlock, taking)
			lane.node.head = versionRaceBlock + 3
			live()
			confirm()

			fail := func() error {
				_, err := ops.FailSpentPayout(t.Context(), lane.db, ops.FailSpentPayoutRequest{WithdrawalID: lane.withdrawalID,
					SpenderIsNotThisPayout: true, Operator: "owner@example.test", Reason: "the coins went elsewhere"})
				return err
			}
			settle := func() error {
				_, err := ops.SettleSpentPayout(t.Context(), lane.db, ops.SettleSpentPayoutRequest{
					WithdrawalID: lane.withdrawalID, SpenderIsThisPayout: true, Operator: "owner@example.test",
					Reason: "it paid the customer"})
				return err
			}
			refuses := func(when string, door func() error, code string) {
				t.Helper()
				var refusal *ops.SpentPayoutRefusal
				if err := door(); !errors.As(err, &refusal) || refusal.Code != code {
					t.Fatalf("%s: the door = %v, want %s", when, err, code)
				}
			}
			bundle = lane.haltedAndRaised(t, bundle, versionRaceBlock, 4)
			live()
			refuses("before the taking one confirms", fail, ops.SpentCoinsNotProven)
			refuses("before the taking one confirms", settle, ops.SpenderNotProvenPaid)
			lane.node.head += 2
			live()
			confirm()
			right, wrong, code, want := fail, settle, ops.SpenderNotProvenPaid, "failed tx="+txid
			if paid {
				right, wrong, code, want = settle, fail, ops.SpentPayoutPaid, "confirmed tx="+spender
			}
			refuses("the door for the other outcome", wrong, code)
			if err := right(); err != nil {
				t.Fatalf("the payout's door: %v", err)
			}
			if got := lane.payout(t); got != want+" account=active" {
				t.Fatalf("the payout ended as %q, want %q", got, want)
			}
			if got, want := lane.lost(t, owned)+", count "+lane.count(t), fmt.Sprintf("%d sat lost, count open", lost); got != want {
				t.Fatalf("the books: %s, want %s", got, want)
			}
		})
	}
}

// The treasury's first Count, at the last block scanned: what moves above it from outside is booked and named.
func (l versionsLane) countFirst(t *testing.T) {
	t.Helper()
	root := uuid.New()
	testutil.SeedCustodyRoot(t, l.db, root, l.blockchainID, l.treasury)
	confirmationworker.MustExec(t, l.db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
		VALUES (?, ?, ?, 0, 'm/86h/1h/0h/0/0')`, uuid.New(), l.treasury, root)
	if err := countAtTheHead(t, l.db, l.blockchainID, l.assetID, "0.00000001"); err != nil {
		t.Fatalf("count the treasury: %v", err)
	}
}

// A reorg from below a Count's block: what is new on the branch that wins is booked and an outflow named, at whatever
// height, and what the Count took in is not booked again.
func TestAReorgBelowACountBooksWhatTheCountNeverSaw(t *testing.T) {
	t.Parallel()
	const below = versionRaceBlock + 1
	coin, outflow, payment := strings.Repeat("d", 64), strings.Repeat("e", 64), strings.Repeat("a", 64)
	for name, branch := range map[string]struct {
		mine      func(lane versionsLane, outflowTx string)
		moved     int64
		incidents string
	}{
		"an outflow": {mine: func(lane versionsLane, outflowTx string) { lane.node.put(1, below, outflowTx) },
			moved: -900_000, incidents: "outside_outflow -0.009"},
		"an outflow beside an equal payment": {mine: func(lane versionsLane, outflowTx string) {
			lane.node.put(1, below, outflowTx)
			lane.node.put(1, below, lane.outsidePayment(payment, 900_000, lane.treasury))
		}, incidents: "outside_outflow -0.009"},
		"a payment the Count took in, a block higher": {mine: func(lane versionsLane, _ string) {
			lane.node.put(0, below, lane.outsidePayment(payment, 900_000, lane.treasury))
			lane.node.put(1, below+1, lane.outsidePayment(payment, 900_000, lane.treasury))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lane := seedTwoBitcoinVersions(t)
			lane.armBelowTheRace(t)
			lane.node.put(0, versionRaceBlock, lane.txJSON[1])
			lane.node.put(0, versionRaceBlock, lane.outsidePayment(coin, 900_000, lane.treasury))
			branch.mine(lane, fmt.Sprintf(`{"txid":%q,"vin":[{"txid":%q,"vout":0,"prevout":{"value":0.00900000,`+
				`"scriptPubKey":{"address":%q}}}],"vout":[{"value":0.00890000,"n":0,"scriptPubKey":{"address":%q}}]}`,
				outflow, coin, lane.treasury, bitcoinMinerAddress))
			bundle := lane.runtime(t)
			follow := func(head uint64) {
				lane.node.head = head
				mustRunBitcoinTask(t, bundle, "canonical-bitcoin-live")
				mustRunBitcoinTask(t, bundle, "canonical-bitcoin-confirmation")
				lane.ingest(t)
			}
			follow(below + 2)
			if err := lane.worker.SettleNext(t.Context()); err != nil {
				t.Fatalf("settle the payout: %v", err)
			}
			lane.countFirst(t)
			counted := lane.ledger(t)
			follow(below + 4)
			bundle = lane.haltedAndRaised(t, bundle, below, 5)
			follow(below + 8)
			var incidents string
			if err := lane.db.Raw(`SELECT COALESCE(string_agg(kind || ' ' || trim_scale(amount), ','), '')
				  FROM treasury_incidents`).Row().Scan(&incidents); err != nil {
				t.Fatal(err)
			}
			if moved := lane.ledger(t) - counted; moved != branch.moved || incidents != branch.incidents ||
				lane.count(t) != "open" {
				t.Fatalf("the ledger moved %d sat, incidents %q, count %s; want %d, %q, open", moved, incidents,
					lane.count(t), branch.moved, branch.incidents)
			}
		})
	}
}

const versionRaceBlock = 11

// A fork node whose blocks also carry the transactions put at (branch, position); of a withheld one it has only
// the header.
type versionsNode struct {
	*bitcoinForkNode
	extra    map[string][]string
	withheld uint64
}

func (n *versionsNode) branchOf(position uint64) uint64 {
	if n.salt > 0 && position >= n.forkFrom {
		return n.salt
	}
	return 0
}

func (n *versionsNode) put(branch, position uint64, tx string) {
	key := fmt.Sprintf("%d:%d", branch, position)
	n.extra[key] = append(n.extra[key], tx)
}

func (n *versionsNode) StreamBlock(ctx context.Context, hash string, read func(*httpclient.JSONStream) error) error {
	if n.withheld > 0 && n.nodeHash(n.withheld) == hash {
		return fmt.Errorf("block %d is not downloaded yet", n.withheld)
	}
	raw, err := n.Block(ctx, hash, 3)
	return bitcointest.Stream(raw, err, read)
}

func (n *versionsNode) Block(_ context.Context, hash string, _ int) (json.RawMessage, error) {
	for position := uint64(0); position <= n.head; position++ {
		if n.nodeHash(position) != hash {
			continue
		}
		parent := fmt.Sprintf("%064x", 0x0fff)
		if position > 0 {
			parent = n.nodeHash(position - 1)
		}
		branch := n.branchOf(position)
		txs := []string{fmt.Sprintf(`{"txid":%q,"vin":[{"coinbase":"03a01f0c","sequence":4294967295}],`+
			`"vout":[{"value":6.25000000,"n":0,"scriptPubKey":{"address":%q}}]}`,
			fmt.Sprintf("%064x", 0xc000+position+branch*0x100000), bitcoinMinerAddress)}
		txs = append(txs, n.extra[fmt.Sprintf("%d:%d", branch, position)]...)
		return json.RawMessage(fmt.Sprintf(
			`{"hash":%q,"height":%d,"time":%d,"previousblockhash":%q,"tx":[%s]}`,
			n.nodeHash(position), position, bitcoinGenesisTime+int64(position)*600, parent,
			strings.Join(txs, ","))), nil
	}
	return nil, fmt.Errorf("block not found: %s", hash)
}

type versionsSend struct {
	outcome bitcoinoutbound.SendOutcome
	err     error
	wires   [][]byte
}

func (s *versionsSend) SendRaw(_ context.Context, wire []byte) (bitcoinoutbound.SendOutcome, string, error) {
	s.wires = append(s.wires, wire)
	return s.outcome, "", s.err
}

func (s *versionsSend) TestMempoolAccept(context.Context, []byte) (string, error) { return "", nil }

type versionsFees struct{ rate int64 }

func (f *versionsFees) FeeRate(context.Context) (int64, error) { return f.rate, nil }

type versionsLane struct {
	db           *gorm.DB
	node         *versionsNode
	blockchainID uuid.UUID
	assetID      uuid.UUID
	withdrawalID uuid.UUID
	worker       *bitcoinoutbound.Worker
	send         *versionsSend
	treasury     string
	script       []byte
	provenance   [2]uuid.UUID
	// The version whose answer was lost, then the dearer one the node accepted; each as a verbosity-3 tx.
	txids, txJSON [2]string
}

func seedTwoBitcoinVersions(t *testing.T) versionsLane {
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
		VALUES (?, ?, 'Bitcoin versions reorg test', 'BTC', 'signet')`, blockchainID, chainID)
	if err := provisioning.Seed(t.Context(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "bip122",
		Reference:      bitcoinruntime.SignetReference,
		NativeDecimals: 8, RequiredConfirmations: bitcoinLaneConfirmations,
		ProvisioningReason: "bitcoin versions reorg test", VerificationSource: "test",
	}}, "bitcoin-versions-reorg-test"); err != nil {
		t.Fatalf("provision: %v", err)
	}
	confirmationworker.MustExec(t, db, `
		INSERT INTO chain_signer_bindings (
			blockchain_id, signer_profile, derivation_scheme, coin_type,
			main_address, main_derivation_path, activated_at, created_by, change_reason
		) VALUES (?, 'local', 'bip86', 1, ?, 'm/86h/1h/0h/0/0', now(), 'test', 'fixture')`,
		blockchainID, treasury)
	var assetID uuid.UUID
	if err := db.Raw(`SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'`,
		blockchainID).Row().Scan(&assetID); err != nil {
		t.Fatal(err)
	}
	confirmationworker.SeedLedgerAccount(t, db, blockchainID, assetID, "bitcoin-versions-reorg-test")

	node := &versionsNode{bitcoinForkNode: newBitcoinForkNode(), extra: map[string][]string{}}
	seedBitcoinCheckpoint(t, db, node.bitcoinForkNode, blockchainID)
	blockID, chainTxID := seedBitcoinProvenance(t, db, node.bitcoinForkNode, blockchainID)
	fundBitcoinTreasury(t, db, blockchainID, treasury, script, blockID, chainTxID)
	withdrawalID := seedBitcoinWithdrawal(t, db, blockchainID, assetID)

	store, err := bitcoinoutbound.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := bitcoinoutbound.NewTreasurySigner(
		key, treasury, models.BitcoinSignet, btcaddress.P2TR, &chaincfg.SigNetParams)
	if err != nil {
		t.Fatal(err)
	}
	send := &versionsSend{outcome: bitcoinoutbound.SendAmbiguous, err: errors.New("post to node: context deadline exceeded")}
	fees := &versionsFees{rate: 10}
	worker, err := bitcoinoutbound.NewWorker(store, send, fees, signer, bitcoinoutbound.WorkerConfig{
		Owner: "bitcoin-payouts", NetworkIDs: []uuid.UUID{blockchainID},
		LeaseDuration: 5 * time.Minute, CoinLeaseDuration: 10 * time.Minute,
		RetryDelay: time.Second, ProviderID: "bitcoin-core",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("sign and send the first version: %v", err)
	}
	// The retry is due and the estimate rose: the lane signs a dearer version, which the node accepts.
	confirmationworker.MustExec(t, db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp()
		 WHERE id = ? AND status = 'queued'`, withdrawalID)
	send.outcome, send.err, fees.rate = bitcoinoutbound.SendAccepted, nil, 40
	if err := worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("sign and send the second version: %v", err)
	}

	var versions []struct {
		TxID         string `gorm:"column:txid"`
		RecipientSat int64  `gorm:"column:recipient_sat"`
		ChangeSat    int64  `gorm:"column:change_sat"`
	}
	if err := db.Raw(`SELECT txid, recipient_sat, change_sat FROM bitcoin_transaction_intents
		 WHERE withdrawal_id = ? ORDER BY fee_rate_sat_per_vbyte`, withdrawalID).Scan(&versions).Error; err != nil {
		t.Fatal(err)
	}
	if len(versions) != 2 || versions[0].TxID == versions[1].TxID {
		t.Fatalf("the lane signed %+v, want two versions", versions)
	}
	var destination string
	if err := db.Raw(`SELECT destination_address FROM withdrawals WHERE id = ?`, withdrawalID).
		Row().Scan(&destination); err != nil {
		t.Fatal(err)
	}
	lane := versionsLane{
		db: db, node: node, blockchainID: blockchainID, assetID: assetID, withdrawalID: withdrawalID,
		worker: worker, send: send, treasury: treasury, script: script, provenance: [2]uuid.UUID{blockID, chainTxID},
	}
	for index, version := range versions {
		// Verbosity 3: every input carries its prevout, as Core >= 25 serves it.
		outputs := fmt.Sprintf(`{"value":%s,"n":0,"scriptPubKey":{"address":%q}}`,
			satoshisAsBTC(version.RecipientSat), destination)
		if version.ChangeSat > 0 {
			outputs += fmt.Sprintf(`,{"value":%s,"n":1,"scriptPubKey":{"address":%q}}`,
				satoshisAsBTC(version.ChangeSat), treasury)
		}
		lane.txids[index] = version.TxID
		lane.txJSON[index] = fmt.Sprintf(`{"txid":%q,"vin":[{"txid":%q,"vout":0,"prevout":{"value":%s,`+
			`"scriptPubKey":{"address":%q,"type":"witness_v1_taproot","hex":%q}}}],"vout":[%s]}`,
			version.TxID, bitcoinNonPalindromicTxID, satoshisAsBTC(900_000), treasury,
			hex.EncodeToString(script), outputs)
	}
	if got := lane.payout(t); got != "broadcast tx="+lane.txids[1]+" account=active" {
		t.Fatalf("after two sends the payout is %q", got)
	}
	return lane
}

func satoshisAsBTC(sat int64) string { return fmt.Sprintf("%d.%08d", sat/100_000_000, sat%100_000_000) }

// The live stream rests on the block below the race, as a scanner that followed the chain there would.
func (l versionsLane) armBelowTheRace(t *testing.T) {
	t.Helper()
	below := uint64(versionRaceBlock - 1)
	blockID := uuid.New()
	confirmationworker.MustExec(t, l.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, now(), 'canonical', now(), now())`,
		blockID, l.blockchainID, below, l.node.hashAt(below), l.node.hashAt(below-1))
	confirmationworker.MustExec(t, l.db, `
		UPDATE chain_sync_checkpoints
		   SET next_position = ?, last_block_id = ?, last_block_hash = ?,
		       observed_position = ?, observed_hash = ?, node_heads_observed_at = now(),
		       last_successful_scan_at = now(), scanner_stale = false, scanner_lag = 0,
		       version = version + 1, updated_at = now()
		 WHERE blockchain_id = ? AND stream = 'live:bitcoin:canonical:v1'`,
		below+1, blockID, l.node.hashAt(below), below, l.node.hashAt(below), l.blockchainID)
	l.node.head = versionRaceBlock
}

func (l versionsLane) runtime(t *testing.T) *bitcoinruntime.Bundle {
	t.Helper()
	bundle, err := bitcoinruntime.New(l.db, l.node, bitcoinruntime.Network{
		BlockchainID: l.blockchainID, Reference: bitcoinruntime.SignetReference,
	}, bitcoinLaneConfig("bitcoin-versions-runtime"))
	if err != nil {
		t.Fatalf("compose the Bitcoin runtime: %v", err)
	}
	if err := bundle.Provision(t.Context()); err != nil {
		t.Fatalf("provision the Bitcoin runtime: %v", err)
	}
	return bundle
}

func runBitcoinTask(t *testing.T, scheduled []tasks.Task, prefix string) error {
	t.Helper()
	for _, task := range scheduled {
		if strings.HasPrefix(task.Name, prefix) {
			return task.Do(context.Background())
		}
	}
	t.Fatalf("no %s task", prefix)
	return nil
}

func (l versionsLane) payout(t *testing.T) string {
	t.Helper()
	var row struct{ S string }
	if err := l.db.Raw(`
		SELECT w.status || ' tx=' || COALESCE(w.tx_hash, '-') ||
		       ' account=' || (SELECT string_agg(status, ',') FROM ledger_accounts
		                        WHERE blockchain_id = w.blockchain_id) AS s
		  FROM withdrawals AS w WHERE w.id = ?`, l.withdrawalID).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row.S
}

func (l versionsLane) halted(t *testing.T) string {
	t.Helper()
	var row struct{ S string }
	if err := l.db.Raw(`
		SELECT CASE WHEN halted_at IS NULL THEN '-' ELSE COALESCE(halt_reason, 'no reason') || ': ' ||
		       COALESCE(last_error, '') END AS s
		  FROM chain_sync_checkpoints
		 WHERE blockchain_id = ? AND stream = 'live:bitcoin:canonical:v1'`, l.blockchainID).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row.S
}

// A later payout with its own coin goes out: nothing is left frozen.
func (l versionsLane) paysAgain(t *testing.T) {
	t.Helper()
	confirmationworker.MustExec(t, l.db, `
		INSERT INTO bitcoin_utxos (id, blockchain_id, txid, vout, address, script_pubkey, amount_sat,
			observed_block_id, observed_position, chain_transaction_id, status)
		VALUES (?, ?, ?, 1, ?, ?, 900000, ?, ?, ?, 'available')`,
		uuid.New(), l.blockchainID, bitcoinNonPalindromicTxID, l.treasury, l.script,
		l.provenance[0], bitcoinProvenancePosition, l.provenance[1])
	later := seedBitcoinWithdrawal(t, l.db, l.blockchainID, l.assetID)
	if err := l.worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("send a later payout: %v", err)
	}
	var status string
	if err := l.db.Raw(`SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`, later).
		Row().Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "broadcast/1" {
		t.Fatalf("a later payout on the network is %s, want broadcast/1", status)
	}
}
