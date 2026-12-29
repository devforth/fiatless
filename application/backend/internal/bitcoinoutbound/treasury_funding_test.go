package bitcoinoutbound

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"

	chainbitcoin "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin"
	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The treasury's walk is complete and its gate open, as on a walked network.
func (f *outboundFixture) openTreasuryBranch(t *testing.T) {
	t.Helper()
	if f.walletMetaID == uuid.Nil {
		f.walletMetaID = uuid.New()
		testutil.SeedCustodyRoot(t, f.db, f.walletMetaID, f.blockchainID, f.treasury)
	}
	walletID, jobID := uuid.New(), uuid.New()
	mustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 0, 'm/86h/1h/0h/0/0', now(), now())`, walletID, f.treasury, f.walletMetaID)
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			INSERT INTO history_backfill_jobs (
				id, wallet_id, blockchain_id, deposit_wallet_id, provider, stream, generation,
				frozen_upper_boundary, opaque_cursor, allowlist_revision, status,
				attempt_count, delivery_count, max_attempts, completed_at, created_at
			) VALUES (?, ?, ?, NULL, 'esplora', 'bitcoin_address', 1, '{"position": 5}'::jsonb,
				'{}'::jsonb, 1, 'completed', 1, 1, 4, now(), now() - interval '1 hour')`,
			jobID, walletID, f.blockchainID).Error; err != nil {
			return err
		}
		return tx.Exec(`
			INSERT INTO history_backfill_job_assets (
				history_backfill_job_id, deposit_wallet_id, blockchain_id, chain_asset_id
			) VALUES (?, NULL, ?, ?)`, jobID, f.blockchainID, f.assetID).Error
	}); err != nil {
		t.Fatalf("seed the treasury's walk: %v", err)
	}
	mustExec(t, f.db, `
		UPDATE wallet_meta SET history_sync_status = 'completed', history_sync_completed_at = now()
		 WHERE id = ?`, f.walletMetaID)
	// Everything below position 100 is processed, so the cursor confirms what lands there.
	mustExec(t, f.db, `
		UPDATE chain_sync_checkpoints SET next_position = 100, observed_position = 99
		 WHERE blockchain_id = ?`, f.blockchainID)
	f.drainConfirmations(t)
	if got := f.scalar(t, `SELECT count(*)::text FROM treasury_funding_gates WHERE blockchain_id = ?`,
		f.blockchainID); got != "1" {
		t.Fatalf("gates = %s, want the treasury's native gate open", got)
	}
}

func (f *outboundFixture) drainConfirmations(t *testing.T) {
	t.Helper()
	processor, err := confirmationworker.NewProcessor(f.db, "treasury-funding-test")
	if err != nil {
		t.Fatal(err)
	}
	for pass := range 50 {
		err := processor.ProcessNext(context.Background(), f.blockchainID, chainbitcoin.Stream)
		if errors.Is(err, confirmationworker.ErrNoTransaction) {
			return
		}
		if err != nil {
			t.Fatalf("confirmation pass %d: %v", pass, err)
		}
	}
	t.Fatal("the confirmation worker never ran out of work")
}

type treasuryOutput struct {
	address string
	sats    int64
}

// A spend left for the cursor to confirm, as the live scanner stores one: treasury effects carry no wallet.
func (f *outboundFixture) landSpend(
	t *testing.T, txid string, inputs []consolidationCoin, outputs []treasuryOutput,
) uuid.UUID {
	t.Helper()
	f.spends++
	position := 60 + f.spends
	blockHash := strings.Repeat("e", 62) + strconv.FormatInt(int64(10+f.spends), 16)
	blockID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		VALUES (?, ?, ?, ?, ?, now(), 'canonical')`,
		blockID, f.blockchainID, position, blockHash, strings.Repeat("f", 64))
	var policyID uuid.UUID
	if err := f.db.Raw(`SELECT policy_id FROM confirmation_policy_heads WHERE blockchain_id = ?`,
		f.blockchainID).Row().Scan(&policyID); err != nil {
		t.Fatal(err)
	}
	var fee int64
	for _, input := range inputs {
		fee += input.sats
	}
	for _, output := range outputs {
		fee -= output.sats
	}
	fee = max(fee, 0) // a stranger's input pays the rest
	txRowID, eventID := uuid.New(), uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash,
			state, succeeded, fee, raw_fee, effective_policy_id, effective_policy_version,
			required_confirmation_count, current_confirmation_count, remaining_confirmation_count,
			progress_percent, confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'detected', true, ?::numeric, ?, ?, 1, 1, 0, 1, 0, now(), false, now(), now())`,
		txRowID, f.blockchainID, txid, blockID, position, blockHash, btcText(fee), strconv.FormatInt(fee, 10), policyID)
	mustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, event_key, tx_id, chain_transaction_id,
			event_kind, source, status, finality, allowlist_revision, event_time
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'bitcoin_transfer', 'node', 'canonical', 'provisional', 1, now())`,
		eventID, f.blockchainID, blockID, position, blockHash, txid, txid, txRowID)
	index := 0
	for _, input := range inputs {
		mustExec(t, f.db, `
			INSERT INTO chain_effects (
				id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?::numeric, ?, 'balance_delta')`,
			uuid.New(), f.blockchainID, eventID, "in:"+input.outpoint, index, f.assetID, input.address,
			"-"+btcText(input.sats), "-"+strconv.FormatInt(input.sats, 10))
		index++
	}
	for vout, output := range outputs {
		mustExec(t, f.db, `
			INSERT INTO chain_effects (
				id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?::numeric, ?, 'balance_delta')`,
			uuid.New(), f.blockchainID, eventID, "out:"+strconv.Itoa(vout), index, f.assetID, output.address,
			btcText(output.sats), strconv.FormatInt(output.sats, 10))
		index++
	}
	return txRowID
}

type treasuryIncidentRow struct {
	Kind   string `gorm:"column:kind"`
	Amount string `gorm:"column:amount"`
}

func (f *outboundFixture) treasuryIncidents(t *testing.T) []treasuryIncidentRow {
	t.Helper()
	var rows []treasuryIncidentRow
	if err := f.db.Raw(`
		SELECT kind, trim_scale(amount)::text AS amount FROM treasury_incidents WHERE blockchain_id = ?
		 ORDER BY detected_at`, f.blockchainID).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

func (f *outboundFixture) branchPostings(t *testing.T, transactionID uuid.UUID) string {
	t.Helper()
	return f.scalar(t, `
		SELECT count(*)::text FROM ledger_postings posting
		  JOIN chain_effects effect ON effect.id = posting.chain_effect_id
		  JOIN chain_events event ON event.id = effect.event_id
		 WHERE event.chain_transaction_id = ? AND effect.address = ?`, transactionID, f.treasury)
}

// The ledger's confirmed native balance: the fixture's 1 BTC adjustment and every posting since.
func (f *outboundFixture) ledgerBalance(t *testing.T) string {
	t.Helper()
	return f.scalar(t, `
		SELECT trim_scale(sum(CASE direction WHEN 'credit' THEN amount ELSE -amount END))::text
		  FROM ledger_postings WHERE chain_asset_id = ?`, f.assetID)
}

// Signed before any spend: the payout's coin is reserved by it.
func (f *outboundFixture) signPayout(t *testing.T, coinTxID string) PreparedTransaction {
	t.Helper()
	f.fund(t, coinTxID, 0, 900_000)
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(context.Background(), execution.Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("sign the payout: %v", err)
	}
	if got := f.scalar(t, `SELECT status FROM bitcoin_utxos WHERE txid = ?`, coinTxID); got != "reserved" {
		t.Fatalf("the payout's coin is %s, want reserved", got)
	}
	return prepared
}

// A payout's coin spent by a transaction we did not sign: the treasury (segwit or taproot, so the payout's txid
// cannot have been altered) was spent by another key holder. The spend posts like any outside debit, once: the
// payout can never land, and settlement takes only its own txid, so nothing debits it again. The parked payout's
// holds keep available below the chain until it is resolved. Our own signed spend is neither posted nor raised.
func TestABitcoinSpendOfAReservedCoinIsDebitedAndRaised(t *testing.T) {
	t.Parallel()
	for _, ours := range []bool{false, true} {
		name := map[bool]string{false: "a spend we did not sign", true: "our own signed payout"}[ours]
		t.Run(name, func(t *testing.T) {
			f := newOutboundFixture(t)
			f.openTreasuryBranch(t)
			coinTxID := nonPalindromicTxID
			prepared := f.signPayout(t, coinTxID)
			txid := strings.Repeat("7c", 32)
			if ours {
				txid = prepared.TxID
			}
			destination := f.scalar(t, `SELECT destination_address FROM withdrawals WHERE id = ?`, f.withdrawalID)
			spend := f.landSpend(t, txid,
				[]consolidationCoin{{outpoint: coinTxID + ":0", address: f.treasury, sats: 900_000}},
				[]treasuryOutput{{address: destination, sats: 500_000}, {address: f.treasury, sats: 398_000}})
			f.drainConfirmations(t)

			incidents := f.treasuryIncidents(t)
			if ours {
				if got := f.branchPostings(t, spend); got != "0" {
					t.Fatalf("our own payout posted %s treasury effects through the branch, want none", got)
				}
				if len(incidents) != 0 {
					t.Fatalf("our own payout raised %+v, want nothing", incidents)
				}
				return
			}
			if got := f.branchPostings(t, spend); got != "2" {
				t.Fatalf("the spend posted %s treasury effects, want its input and its change", got)
			}
			if got := f.ledgerBalance(t); got != "0.99498" {
				t.Fatalf("ledger = %s, want 1 - 0.009 + 0.00398, as on chain", got)
			}
			if len(incidents) != 1 || incidents[0].Kind != "reserved_input_spent" || incidents[0].Amount != "-0.00502" {
				t.Fatalf("incidents = %+v, want one reserved_input_spent of -0.00502", incidents)
			}
			if got := f.scalar(t, `SELECT count(*)::text FROM withdrawal_reservations
				 WHERE withdrawal_id = ? AND status = 'active'`, f.withdrawalID); got != "2" {
				t.Fatalf("the parked payout holds %s reservations, want its principal and fee still held", got)
			}
		})
	}
}

// Only the reserved coin was the payout's: the unreserved one it spent alongside is debited too, and so is the
// reserved one, because the ledger must not keep money that has left.
func TestAnOutsideSpendOfAReservedAndAnUnreservedCoinDebitsBoth(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.openTreasuryBranch(t)
	reserved := nonPalindromicTxID
	f.signPayout(t, reserved)
	unreserved := strings.Repeat("d4", 32)
	f.fund(t, unreserved, 1, 5_000_000)
	outside, _ := taprootAddress(t, testKey(9))
	spend := f.landSpend(t, strings.Repeat("6b", 32),
		[]consolidationCoin{
			{outpoint: reserved + ":0", address: f.treasury, sats: 900_000},
			{outpoint: unreserved + ":1", address: f.treasury, sats: 5_000_000},
		},
		[]treasuryOutput{{address: outside, sats: 5_890_000}})
	f.drainConfirmations(t)

	if got := f.branchPostings(t, spend); got != "2" {
		t.Fatalf("the spend posted %s treasury effects, want both inputs", got)
	}
	if got := f.ledgerBalance(t); got != "0.941" {
		t.Fatalf("ledger = %s, want 1 - 0.059, as on chain", got)
	}
	incidents := f.treasuryIncidents(t)
	if len(incidents) != 1 || incidents[0].Kind != "reserved_input_spent" || incidents[0].Amount != "-0.059" {
		t.Fatalf("incidents = %+v, want one reserved_input_spent of -0.059", incidents)
	}

	// The other output of the transaction that made the reserved coin was no payout's.
	f.fund(t, reserved, 1, 5_000_000)
	f.landSpend(t, strings.Repeat("6c", 32),
		[]consolidationCoin{{outpoint: reserved + ":1", address: f.treasury, sats: 5_000_000}},
		[]treasuryOutput{{address: outside, sats: 4_990_000}})
	f.drainConfirmations(t)
	if incidents = f.treasuryIncidents(t); len(incidents) != 2 || incidents[1].Kind != "outside_outflow" || incidents[1].Amount != "-0.05" {
		t.Fatalf("incidents = %+v, want the reserved coin's sibling as an outside_outflow of -0.05", incidents)
	}
}

// Confirmed before the gate opened: the catch-up posts it like the rest of the history, and raises nothing.
func TestABacklogSpendOfAReservedCoinPostsAtTheCatchUp(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	reserved := nonPalindromicTxID
	f.signPayout(t, reserved)
	outside, _ := taprootAddress(t, testKey(9))
	spend := f.landSpend(t, strings.Repeat("6b", 32),
		[]consolidationCoin{{outpoint: reserved + ":0", address: f.treasury, sats: 900_000}},
		[]treasuryOutput{{address: outside, sats: 890_000}})
	f.openTreasuryBranch(t)

	if got := f.branchPostings(t, spend); got != "1" {
		t.Fatalf("the backlog spend posted %s treasury effects, want its input", got)
	}
	if got := f.ledgerBalance(t); got != "0.991" {
		t.Fatalf("ledger = %s, want 1 - 0.009, as on chain", got)
	}
	if incidents := f.treasuryIncidents(t); len(incidents) != 0 {
		t.Fatalf("incidents = %+v, want none: the catch-up is history", incidents)
	}
}

// Someone else consolidates deposit coins our sweep reserved: the owned deposit debits and the treasury credit
// both post, so the ledger moves by the fee alone, and the spend of our reserved coins is raised.
func TestAnOutsideConsolidationOfCoinsOurSweepReservedNetsToItsFee(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
	f.fundDeposit(t, 22, strings.Repeat("b2", 32), 0, 600_000)
	f.openTreasuryBranch(t)
	settings := f.sweepSettings()
	worker := f.sweepWorker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10})
	if err := worker.OpenSweep(context.Background(), f.sweepNetwork(), settings); err != nil {
		t.Fatalf("open a sweep: %v", err)
	}
	if err := worker.SweepNext(context.Background(), settings); err != nil {
		t.Fatalf("run the consolidation: %v", err)
	}
	spend := f.landSpend(t, strings.Repeat("5e", 32), f.reservedCoins(t),
		[]treasuryOutput{{address: f.treasury, sats: 990_000}})
	f.drainConfirmations(t)

	delta := f.scalar(t, `
		SELECT COALESCE(trim_scale(sum(CASE posting.direction WHEN 'credit' THEN posting.amount
		                                                        ELSE -posting.amount END)), 0)::text
		  FROM ledger_postings posting
		  JOIN chain_effects effect ON effect.id = posting.chain_effect_id
		  JOIN chain_events event ON event.id = effect.event_id
		 WHERE event.chain_transaction_id = ?`, spend)
	if delta != "-0.0001" {
		t.Fatalf("the ledger moved %s for a 1,000,000 sat move with a 10,000 sat fee, want -0.0001", delta)
	}
	incidents := f.treasuryIncidents(t)
	if len(incidents) != 1 || incidents[0].Kind != "reserved_input_spent" || incidents[0].Amount != "0.0099" {
		t.Fatalf("incidents = %+v, want one reserved_input_spent of 0.0099", incidents)
	}
}

// A scanner back from downtime reaches a consolidation past the count, so the cursor confirms it before its lane
// links it: the confirming step links it, as the runtime role. getTransaction says the fee left at once, no
// transaction.* event names it, the treasury's credit is the link's, once, and the treasury branch raises nothing.
func TestAConsolidationTheCursorConfirmsBeforeItsLaneLinksItIsLinkedInThatStep(t *testing.T) {
	t.Parallel()
	for _, run := range []string{"broadcast", "signing"} {
		t.Run(run, func(t *testing.T) { confirmBeforeTheLaneLinks(t, run == "signing") })
	}
}

// resigned: its lane is at a dearer version when this one lands.
func confirmBeforeTheLaneLinks(t *testing.T, resigned bool) {
	f := newOutboundFixture(t)
	f.openTreasuryBranch(t)
	worker, settings, consolidation, feeSat := f.landConsolidation(t)
	if resigned {
		mustExec(t, f.db, `
			UPDATE bitcoin_sweep_runs
			   SET status = 'signing', next_attempt_at = NULL, lease_owner = 'lane', lease_acquired_at = clock_timestamp(),
			       lease_expires_at = clock_timestamp() + interval '1 hour', lease_fencing_token = lease_fencing_token + 1
			 WHERE blockchain_id = ?`, f.blockchainID)
	}
	f.confirmAsRuntime(t, consolidation)
	fee := []map[string]string{{"asset_id": f.assetID.String(), "amount": "-" + btcText(feeSat)}}
	if got := unannouncedAmounts(t, f.db, consolidation); !reflect.DeepEqual(got, fee) {
		t.Fatalf("getTransaction amounts = %v at confirmation, want the fee %v", got, fee)
	}
	if err := worker.LinkSweeps(context.Background(), settings); err != nil {
		t.Fatalf("the lane's link task, a backstop now: %v", err)
	}
	f.drainConfirmations(t)
	if got := f.branchPostings(t, consolidation); got != "1" {
		t.Fatalf("the consolidation's treasury credit posted %s times, want once, by its link", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM bitcoin_sweep_transaction_links
		 WHERE chain_transaction_id = ? AND is_treasury AND address = ?`, consolidation, f.treasury); got != "1" {
		t.Fatalf("%s treasury links, want the confirming step's one", got)
	}
	if incidents := f.treasuryIncidents(t); len(incidents) != 0 {
		t.Fatalf("the consolidation raised %+v, want nothing: it spends coins our own sweep reserved", incidents)
	}
	if got := unannouncedAmounts(t, f.db, consolidation); !reflect.DeepEqual(got, fee) {
		t.Fatalf("getTransaction amounts = %v after the backstop, want the fee %v", got, fee)
	}
}

// A run its lane refuses to link stays its lane's to refuse: the confirming step links nothing and still confirms.
func TestAConsolidationItsLaneWouldRefuseIsNotLinkedByTheConfirmingStep(t *testing.T) {
	t.Parallel()
	for _, conflict := range []struct {
		name, refusal, sql string
	}{
		{"its coins are gone", "has no swept addresses", `
			UPDATE bitcoin_utxos SET reserved_by_reservation_id = NULL, status = 'available'
			 WHERE reserved_by_reservation_id = (SELECT reservation_id FROM bitcoin_sweep_runs WHERE blockchain_id = ?)`},
		{"a coin names the treasury", "appears among the swept addresses", `
			UPDATE bitcoin_utxos SET address = (SELECT treasury_address FROM bitcoin_sweep_runs WHERE blockchain_id = ?)
			 WHERE id = (SELECT coin.id FROM bitcoin_utxos AS coin JOIN bitcoin_sweep_runs AS run
			              ON run.reservation_id = coin.reserved_by_reservation_id ORDER BY coin.id LIMIT 1)`},
	} {
		t.Run(conflict.name, func(t *testing.T) {
			f := newOutboundFixture(t)
			f.openTreasuryBranch(t)
			worker, settings, consolidation, _ := f.landConsolidation(t)
			testutil.WithTriggersDisabled(t, f.db, "bitcoin_utxos", func(tx *gorm.DB) {
				mustExec(t, tx, conflict.sql, f.blockchainID)
			})
			f.confirmAsRuntime(t, consolidation)
			if got := f.scalar(t, `SELECT count(*)::text FROM bitcoin_sweep_transaction_links
				WHERE chain_transaction_id = ?`, consolidation); got != "0" {
				t.Fatalf("the confirming step wrote %s links for a run its lane refuses", got)
			}
			f.drainConfirmations(t)
			if got := f.branchPostings(t, consolidation); got != "0" {
				t.Fatalf("the treasury branch posted %s credits of a run its lane refuses, want none: it is ours", got)
			}
			err := worker.LinkSweeps(context.Background(), settings)
			if !errors.Is(err, ErrSweepConflict) || !strings.Contains(err.Error(), conflict.refusal) {
				t.Fatalf("the lane's link = %v, want its conflict %q", err, conflict.refusal)
			}
		})
	}
}

// Two deposit coins swept into the treasury and landed as the live writer stores them: the deposit wallets own their
// inputs and the transaction is visible. Unconfirmed and unlinked.
func (f *outboundFixture) landConsolidation(t *testing.T) (*Worker, SweepSettings, uuid.UUID, int64) {
	t.Helper()
	f.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
	f.fundDeposit(t, 22, strings.Repeat("b2", 32), 0, 600_000)
	settings := f.sweepSettings()
	worker := f.sweepWorker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10})
	if err := worker.OpenSweep(context.Background(), f.sweepNetwork(), settings); err != nil {
		t.Fatalf("open a sweep: %v", err)
	}
	if err := worker.SweepNext(context.Background(), settings); err != nil {
		t.Fatalf("run the consolidation: %v", err)
	}
	coins := f.reservedCoins(t)
	var txid string
	var treasurySat, feeSat int64
	if err := f.db.Raw(`SELECT txid, treasury_sat, fee_sat FROM bitcoin_sweep_intents WHERE blockchain_id = ?`,
		f.blockchainID).Row().Scan(&txid, &treasurySat, &feeSat); err != nil {
		t.Fatal(err)
	}
	return worker, settings, f.landVersion(t, txid, coins, treasurySat), feeSat
}

// A version in a block as the live scanner stores it, with the scanner past it.
func (f *outboundFixture) landVersion(
	t *testing.T, txid string, coins []consolidationCoin, treasurySat int64,
) uuid.UUID {
	t.Helper()
	landed := f.landSpend(t, txid, coins, []treasuryOutput{{address: f.treasury, sats: treasurySat}})
	mustExec(t, f.db, `
		UPDATE chain_sync_checkpoints SET next_position = 100, observed_position = 99 WHERE blockchain_id = ?`,
		f.blockchainID)
	return landed
}

// The cursor's confirmation, as the runtime role.
func (f *outboundFixture) confirmAsRuntime(t *testing.T, transactionID uuid.UUID) {
	t.Helper()
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		processor, err := confirmationworker.NewProcessor(runtime, "bitcoin-confirmations")
		if err != nil {
			t.Fatal(err)
		}
		if err := processor.ProcessNext(context.Background(), f.blockchainID, chainbitcoin.Stream); err != nil {
			t.Fatalf("confirm the consolidation as the runtime: %v", err)
		}
	})
	if got := f.scalar(t, `SELECT state FROM chain_transactions WHERE id = ?`, transactionID); got != "confirmed" {
		t.Fatalf("the consolidation is %s, want confirmed by the cursor", got)
	}
}

// getTransaction's amounts of a transaction no transaction.* event names, as a consolidation pays no customer.
func unannouncedAmounts(t *testing.T, db *gorm.DB, transactionID uuid.UUID) []map[string]string {
	t.Helper()
	var told int64
	if err := db.Raw(`SELECT count(*) FROM outbox_events WHERE aggregate_type = 'chain_transaction' AND aggregate_id = ?`,
		transactionID.String()).Scan(&told).Error; err != nil || told != 0 {
		t.Fatalf("the transaction has %d transaction.* events (err %v), want none", told, err)
	}
	store, err := repositories.NewSQLExternalAPIStore(db, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	record, err := store.GetTransaction(t.Context(), transactionID)
	if err != nil {
		t.Fatalf("getTransaction: %v", err)
	}
	amounts := []map[string]string{}
	for _, amount := range record.Amounts {
		amounts = append(amounts, map[string]string{"asset_id": amount.ChainAssetID.String(), "amount": amount.Amount.String()})
	}
	return amounts
}

// Linked after it landed, and with the chain's hash spelled differently from its intent: only the link excludes it.
func TestAConsolidationIsNeverTheTreasuryBranchsEvenWhenItsHashIsSpelledDifferently(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
	f.fundDeposit(t, 22, strings.Repeat("b2", 32), 0, 600_000)
	f.openTreasuryBranch(t)

	settings := f.sweepSettings()
	worker := f.sweepWorker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10})
	if err := worker.OpenSweep(context.Background(), f.sweepNetwork(), settings); err != nil {
		t.Fatalf("open a sweep: %v", err)
	}
	if err := worker.SweepNext(context.Background(), settings); err != nil {
		t.Fatalf("run the consolidation: %v", err)
	}
	coins := f.reservedCoins(t)
	var txid string
	var treasurySat, feeSat int64
	if err := f.db.Raw(`SELECT txid, treasury_sat, fee_sat FROM bitcoin_sweep_intents WHERE blockchain_id = ?`,
		f.blockchainID).Row().Scan(&txid, &treasurySat, &feeSat); err != nil {
		t.Fatal(err)
	}
	f.observeConsolidation(t, txid, coins, treasurySat, feeSat)
	if err := worker.LinkSweeps(context.Background(), settings); err != nil {
		t.Fatalf("link the consolidation: %v", err)
	}
	var transactionID uuid.UUID
	if err := f.db.Raw(`SELECT id FROM chain_transactions WHERE tx_hash = ?`, txid).Row().Scan(&transactionID); err != nil {
		t.Fatal(err)
	}
	testutil.WithTriggersDisabled(t, f.db, "chain_transactions", func(tx *gorm.DB) {
		if err := tx.Exec(`UPDATE chain_transactions SET tx_hash = upper(tx_hash) WHERE id = ?`,
			transactionID).Error; err != nil {
			t.Fatalf("respell the consolidation's hash: %v", err)
		}
	})
	f.drainConfirmations(t)

	if got := f.branchPostings(t, transactionID); got != "1" {
		t.Fatalf("the treasury's credit posted %s times, want once, by its link", got)
	}
	if incidents := f.treasuryIncidents(t); len(incidents) != 0 {
		t.Fatalf("the consolidation raised %+v: its inputs are coins our sweep reserved, and it is ours", incidents)
	}
}
