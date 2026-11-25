package bitcoinoutbound

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"fiatless/internal/bitcoinutxo"
	chainbitcoin "fiatless/internal/chainsync/bitcoin"
	"fiatless/internal/confirmationworker"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// raw_amount must equal the NUMERIC's own text, so no trailing zeros; shopspring trims them.
func btcText(sats int64) string {
	return decimal.NewFromInt(sats).Shift(-8).String()
}

type consolidationCoin struct {
	outpoint string
	address  string
	sats     int64
}

// Insert `detected`, then confirm: the generation only increments on that transition, and materialisation needs it.
func (f *outboundFixture) observeConsolidation(
	t *testing.T, txid string, coins []consolidationCoin, treasurySat, feeSat int64,
) {
	t.Helper()
	f.spends++
	position := 40 + f.spends
	blockHash := fmt.Sprintf("0x%s%02x", strings.Repeat("d", 62), f.spends)
	blockID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'finalized', now(), now())`,
		blockID, f.blockchainID, position, blockHash, "0x"+strings.Repeat("88", 32))

	var policyID uuid.UUID
	if err := f.db.Raw(`
		SELECT policy_id FROM confirmation_policy_heads WHERE blockchain_id = ?
	`, f.blockchainID).Row().Scan(&policyID); err != nil {
		t.Fatalf("load the confirmation policy head: %v", err)
	}

	txRowID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, succeeded, fee, raw_fee,
			effective_policy_id, effective_policy_version,
			confirmation_mode, required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'detected', true,
			(?::numeric / 100000000), ?,
			?, 1, 'count', 1, 0, 1, 0,
			now(), false, now(), now())`,
		txRowID, f.blockchainID, txid, blockID, position, blockHash,
		feeSat, strconv.FormatInt(feeSat, 10), policyID)
	mustExec(t, f.db, `
		UPDATE chain_transactions
		   SET state = 'confirmed', current_confirmation_count = 1,
		       remaining_confirmation_count = 0, progress_percent = 100,
		       confirmed_at = now(), updated_at = now()
		 WHERE id = ?`, txRowID)

	eventID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, event_key,
			tx_id, chain_transaction_id, event_kind, source, status, finality,
			allowlist_revision, event_time, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'bitcoin_transfer', 'node', 'canonical',
			'finalized', 1, now(), now(), now())`,
		eventID, f.blockchainID, blockID, position, blockHash, txid, txid, txRowID)

	index := 0
	for _, coin := range coins {
		// wallet_id makes a debit attributable; the treasury output leaves it NULL on purpose.
		var walletID uuid.UUID
		if err := f.db.Raw(`SELECT id FROM wallets WHERE address = ?`,
			coin.address).Row().Scan(&walletID); err != nil {
			t.Fatalf("resolve the deposit wallet for %s: %v", coin.address, err)
		}
		mustExec(t, f.db, `
			INSERT INTO chain_effects (
				id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
				address, wallet_id, amount, raw_amount, kind
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?::numeric, ?, 'balance_delta')`,
			uuid.New(), f.blockchainID, eventID, "in:"+coin.outpoint, index,
			f.assetID, coin.address, walletID, "-"+btcText(coin.sats),
			"-"+strconv.FormatInt(coin.sats, 10))
		index++
	}
	mustExec(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			address, amount, raw_amount, kind
		) VALUES (?, ?, ?, 'out:0', ?, ?, ?, ?::numeric, ?, 'balance_delta')`,
		uuid.New(), f.blockchainID, eventID, index, f.assetID, f.treasury,
		btcText(treasurySat), strconv.FormatInt(treasurySat, 10))

	ingester, err := bitcoinutxo.NewIngester(
		f.db, f.blockchainID, &chaincfg.SigNetParams, bitcoinutxo.IngestConfig{})
	if err != nil {
		t.Fatalf("build the ingester: %v", err)
	}
	if _, err := ingester.RunOnce(context.Background()); err != nil {
		t.Fatalf("ingest the consolidation: %v", err)
	}
}

func (f *outboundFixture) reservedCoins(t *testing.T) []consolidationCoin {
	t.Helper()
	rows, err := f.db.Raw(`
		SELECT txid, vout, address, amount_sat
		  FROM bitcoin_utxos
		 WHERE blockchain_id = ? AND status = 'reserved'
		 ORDER BY amount_sat DESC, id`, f.blockchainID).Rows()
	if err != nil {
		t.Fatalf("read the reserved coins: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var coins []consolidationCoin
	for rows.Next() {
		var (
			txid, address string
			vout          int
			sats          int64
		)
		if err := rows.Scan(&txid, &vout, &address, &sats); err != nil {
			t.Fatalf("scan a reserved coin: %v", err)
		}
		coins = append(coins, consolidationCoin{
			outpoint: fmt.Sprintf("%s:%d", txid, vout), address: address, sats: sats,
		})
	}
	if len(coins) == 0 {
		t.Fatal("the run reserved no coins; there is no consolidation to observe")
	}
	return coins
}

func TestAConsolidationMaterialisesItsDebitsAndOneTreasuryCredit(t *testing.T) {
	t.Parallel()
	fixture := newOutboundFixture(t)
	fixture.fundDeposit(t, 21, "0x"+strings.Repeat("a1", 32), 0, 400_000)
	fixture.fundDeposit(t, 22, "0x"+strings.Repeat("b2", 32), 0, 600_000)

	settings := fixture.sweepSettings()
	node := &stubNode{outcome: SendAccepted}
	worker := fixture.sweepWorker(t, node, &stubFees{rate: 10})
	if err := worker.OpenSweep(context.Background(), fixture.sweepNetwork(), settings); err != nil {
		t.Fatalf("open a sweep: %v", err)
	}
	if err := worker.SweepNext(context.Background(), settings); err != nil {
		t.Fatalf("run the consolidation: %v", err)
	}
	// Read before the chain takes them: ingestion moves these coins to `spent`.
	coins := fixture.reservedCoins(t)

	var (
		txid                               string
		inputTotalSat, treasurySat, feeSat int64
	)
	if err := fixture.db.Raw(`
		SELECT txid, input_total_sat, treasury_sat, fee_sat
		  FROM bitcoin_sweep_intents WHERE blockchain_id = ?
	`, fixture.blockchainID).Row().Scan(
		&txid, &inputTotalSat, &treasurySat, &feeSat); err != nil {
		t.Fatalf("read the consolidation intent: %v", err)
	}
	if inputTotalSat != treasurySat+feeSat {
		t.Fatalf("the intent itself does not balance: %d in, %d to the treasury, "+
			"%d fee", inputTotalSat, treasurySat, feeSat)
	}
	fixture.observeConsolidation(t, txid, coins, treasurySat, feeSat)

	if err := worker.LinkSweeps(context.Background(), settings); err != nil {
		t.Fatalf("link the consolidation: %v", err)
	}

	processor, err := confirmationworker.NewProcessor(fixture.db, "sweep-materialisation")
	if err != nil {
		t.Fatalf("compose the confirmation processor: %v", err)
	}
	if err := processor.ProcessNext(
		context.Background(), fixture.blockchainID, chainbitcoin.Stream); err != nil {
		t.Fatalf("materialise the consolidation: %v", err)
	}

	assertConsolidationPostings(t, fixture, txid, coins, treasurySat, feeSat)

	// Two passes: the branch must also stop re-claiming the transaction, or the worker starves.
	for pass := 0; pass < 2; pass++ {
		if err := processor.ProcessNext(
			context.Background(), fixture.blockchainID, chainbitcoin.Stream,
		); err != nil && !errors.Is(err, confirmationworker.ErrNoTransaction) {
			t.Fatalf("replay pass %d: %v", pass, err)
		}
	}
	assertConsolidationPostings(t, fixture, txid, coins, treasurySat, feeSat)
}

func assertConsolidationPostings(
	t *testing.T, fixture *outboundFixture, txid string,
	coins []consolidationCoin, treasurySat, feeSat int64,
) {
	t.Helper()

	for _, coin := range coins {
		got := fixture.scalar(t, `
			SELECT count(*)::text
			  FROM project_asset_postings posting
			  JOIN chain_effects effect ON effect.id = posting.chain_effect_id
			 WHERE effect.address = ? AND effect.effect_key = ?
			   AND posting.direction = 'debit'
			   AND (posting.raw_amount::numeric * 100000000)::bigint = ?`,
			coin.address, "in:"+coin.outpoint, coin.sats)
		if got != "1" {
			t.Fatalf("coin %s at %s has %s debit postings, want exactly 1",
				coin.outpoint, coin.address, got)
		}
	}

	credits := fixture.scalar(t, `
		SELECT count(*)::text
		  FROM project_asset_postings posting
		  JOIN chain_effects effect ON effect.id = posting.chain_effect_id
		  JOIN chain_events event ON event.id = effect.event_id
		 WHERE event.tx_id = ? AND posting.direction = 'credit'`, txid)
	if credits != "1" {
		t.Fatalf("the consolidation produced %s treasury credits, want exactly 1; "+
			"none means the sweep removed its whole principal from the ledger, and "+
			"more than one means it was credited twice", credits)
	}
	creditAmount := fixture.scalar(t, `
		SELECT (posting.raw_amount::numeric * 100000000)::bigint::text
		  FROM project_asset_postings posting
		  JOIN chain_effects effect ON effect.id = posting.chain_effect_id
		  JOIN chain_events event ON event.id = effect.event_id
		 WHERE event.tx_id = ? AND posting.direction = 'credit'`, txid)
	if creditAmount != strconv.FormatInt(treasurySat, 10) {
		t.Fatalf("treasury credit = %s sat, want the output's %d", creditAmount, treasurySat)
	}

	// Conservation, which no constraint enforces: debits = treasury credit + fee.
	debited := fixture.scalar(t, `
		SELECT COALESCE(sum((posting.raw_amount::numeric * 100000000)::bigint), 0)::text
		  FROM project_asset_postings posting
		  JOIN chain_effects effect ON effect.id = posting.chain_effect_id
		  JOIN chain_events event ON event.id = effect.event_id
		 WHERE event.tx_id = ? AND posting.direction = 'debit'`, txid)
	debitedSat, err := strconv.ParseInt(debited, 10, 64)
	if err != nil {
		t.Fatalf("read the debited total: %v", err)
	}
	if debitedSat != treasurySat+feeSat {
		t.Fatalf("debits total %d sat but the treasury received %d and the miner took "+
			"%d (%d): the consolidation's postings do not conserve, and nothing in "+
			"the schema would have refused them",
			debitedSat, treasurySat, feeSat, treasurySat+feeSat)
	}
}
