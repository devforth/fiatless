package confirmationworker

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/dbclock"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops/opstest"
	"github.com/devforth/fiatless/application/backend/internal/solanaoutbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// The scanner's re-inclusion of an event its new block decided otherwise: the orphan is retired under its key and
// the block's own lamport delta of the fee payer, fee added back, takes the key; status is the other events'.
func chargeRent(t *testing.T, db *gorm.DB, txID uuid.UUID, lamports int64) {
	t.Helper()
	mustExec(t, db, `
		UPDATE chain_events SET status = 'orphaned', finality = 'provisional',
		       event_key = event_key || '#superseded:' || id::text, updated_at = now()
		 WHERE chain_transaction_id = ? AND event_kind = 'solana_native_transfer'`, txID)
	if lamports == 0 {
		return
	}
	eventID := uuid.New()
	mustExec(t, db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision,
			event_time, created_at, updated_at
		) SELECT ?, fee.blockchain_id, fee.block_id, fee.block_position, fee.block_hash, fee.chain_transaction_id,
		         'solana:' || fee.tx_id || ':lamports', fee.tx_id, 'solana_native_transfer', 'node', fee.status,
		         fee.finality, fee.allowlist_revision, now(), now(), now()
		    FROM chain_events AS fee WHERE fee.chain_transaction_id = ? AND fee.event_kind = 'solana_transaction_fee'`,
		eventID, txID)
	mustExec(t, db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind
		) SELECT gen_random_uuid(), event.blockchain_id, event.id, 'acct:' || side.index, side.index, native.id,
		         COALESCE(side.account, signer.main_address),
		         trim_scale(side.sign * ?::numeric / power(10::numeric, native.decimals)), (side.sign * ?::bigint)::text,
		         'balance_delta'
		    FROM (VALUES (0, -1, NULL), (1, 1, 'the account it opened')) AS side (index, sign, account)
		   CROSS JOIN chain_events AS event
		    JOIN chain_assets AS native ON native.blockchain_id = event.blockchain_id AND native.asset_key = 'native'
		    JOIN chain_signer_bindings AS signer ON signer.blockchain_id = event.blockchain_id
		   WHERE event.id = ?`, lamports, lamports, eventID)
}

// A settled Solana token payout whose attempt held the whole minimum and whose transaction paid paid of it.
func settleSolanaPayoutThatPaid(t *testing.T, paid int64) laneOrphan {
	t.Helper()
	fixture := seedSolanaNetwork(t, true)
	execution, err := fixture.store.Claim(context.Background(), "solana-worker",
		[]uuid.UUID{fixture.blockchainID}, time.Minute)
	if err != nil || execution == nil {
		t.Fatalf("claim the Solana withdrawal: %v", err)
	}
	prepared, err := fixture.store.PrepareSignedTransaction(context.Background(),
		execution.Lease, fixture.signer, solanaSigningRequest(100_200, 100_300, destinationRentLamports))
	if err != nil {
		t.Fatalf("sign the Solana withdrawal: %v", err)
	}
	if _, err := fixture.store.Broadcast(context.Background(), prepared,
		func(context.Context, string) (solanaoutbound.SendOutcome, string, error) {
			return solanaoutbound.SendAccepted, "sig", nil
		}); err != nil {
		t.Fatalf("broadcast the Solana withdrawal: %v", err)
	}
	transactionID := observeSolanaInclusion(t, fixture, prepared.TxHash, prepared.FeeLamports, true)
	if paid != destinationRentLamports {
		chargeRent(t, fixture.db, transactionID, paid)
	}
	if err := fixture.store.SettleNext(context.Background(), "solana-settler"); err != nil {
		t.Fatalf("settle the Solana withdrawal: %v", err)
	}
	assertWithdrawalSettled(t, fixture.db, fixture.withdrawalID, true)
	return laneOrphan{db: fixture.db, withdrawalID: fixture.withdrawalID, transactionID: transactionID}
}

// The orphaned payout's surviving events land again, as the scanner and the confirmation lane would, with the first
// inclusion's outcome or, otherwise, the other one.
func reinclude(t *testing.T, orphan laneOrphan, otherwise bool) {
	t.Helper()
	testutil.WithPostgresRole(t, orphan.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		processor, err := NewProcessor(runtime, "reorg-reinclusion")
		if err != nil {
			t.Fatal(err)
		}
		if err := runtime.Transaction(func(tx *gorm.DB) error {
			now, err := dbclock.Wall(tx)
			if err != nil {
				return err
			}
			// Detected first: a receipt's outcome changes only there.
			var succeeded []bool
			if err := tx.Raw(`
				UPDATE chain_transactions AS transaction
				   SET state = 'detected', reverted_at = NULL, confirmed_at = NULL,
				       succeeded = transaction.succeeded <> ?::boolean,
				       inclusion_block_id = inclusion.block_id, inclusion_position = inclusion.block_position,
				       inclusion_block_hash = inclusion.block_hash, scanner_stale = false, updated_at = ?
				  FROM (SELECT event.block_id, event.block_position, event.block_hash
				          FROM chain_events AS event WHERE event.chain_transaction_id = ? LIMIT 1) AS inclusion
				 WHERE transaction.id = ? AND transaction.state = 'reverted'
				RETURNING transaction.succeeded`,
				otherwise, now, orphan.transactionID, orphan.transactionID).Scan(&succeeded).Error; err != nil ||
				len(succeeded) != 1 {
				return fmt.Errorf("re-include the transaction: %d rows, %w", len(succeeded), err)
			}
			// A failure decodes to its fee alone.
			if err := tx.Exec(`
				UPDATE chain_events SET status = 'canonical', finality = 'finalized', updated_at = ?
				 WHERE chain_transaction_id = ? AND status = 'orphaned' AND event_key NOT LIKE '%#superseded:%'
				   AND (? OR event_kind LIKE '%fee')`,
				now, orphan.transactionID, succeeded[0]).Error; err != nil {
				return err
			}
			// A success decodes to its transfer; the failure it replaces recorded none.
			if otherwise && succeeded[0] {
				testutil.RecordPayoutTransfer(t, tx, orphan.transactionID)
			}
			if err := tx.Exec(`
				UPDATE chain_transactions
				   SET state = 'confirmed', confirmed_at = ?,
				       current_confirmation_count = required_confirmation_count, remaining_confirmation_count = 0,
				       progress_percent = 100, confirmation_calculated_at = ?, scanner_lag = 0, updated_at = ?
				 WHERE id = ?`, now, now, now, orphan.transactionID).Error; err != nil {
				return err
			}
			var transaction models.ChainTransaction
			if err := tx.First(&transaction, "id = ?", orphan.transactionID).Error; err != nil {
				return err
			}
			if err := raisePayoutLandedOtherwise(tx, orphan.transactionID); err != nil {
				return err
			}
			return processor.followSettledPayout(tx, &transaction, now)
		}); err != nil {
			t.Fatalf("land the payout again: %v", err)
		}
	})
}

// What the ledger has the treasury's SOL pay for the payout, net of every reversal: its books' side of custody.
func nativeCharged(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) string {
	t.Helper()
	var charged string
	if err := db.Raw(`
		SELECT trim_scale(COALESCE(sum(CASE posting.direction WHEN 'debit' THEN posting.amount
		                                                        ELSE -posting.amount END), 0))::text
		  FROM ledger_postings AS posting
		  JOIN chain_assets AS native ON native.id = posting.chain_asset_id AND native.standard = 'native'
		  JOIN withdrawals AS withdrawal ON withdrawal.id = ? AND withdrawal.blockchain_id = native.blockchain_id
		 WHERE posting.source_type <> 'operator_adjustment'`, withdrawalID).Row().Scan(&charged); err != nil {
		t.Fatal(err)
	}
	return charged
}

// Past finality, a settled token payout re-included where its account's address held other lamports charged other
// rent: the settled rent comes back off and what the re-inclusion charged posts, so books follow custody.
func TestASolanaReinclusionThatChargedOtherRentPostsWhatItCharged(t *testing.T) {
	t.Parallel()
	const fee = int64(5_000)
	for _, test := range []struct {
		name          string
		first, second int64
	}{
		{"all of it, then part", destinationRentLamports, destinationRentLamports - 890_880},
		{"all of it, then none", destinationRentLamports, 0},
		{"none, then all of it", 0, destinationRentLamports},
		{"part, then the same part", 1_000, 1_000},
	} {
		t.Run(test.name, func(t *testing.T) {
			orphan := settleSolanaPayoutThatPaid(t, test.first)
			lamports := func(amount int64) string { return decimal.NewFromInt(amount).Shift(-solanaDecimals).String() }
			if got := nativeCharged(t, orphan.db, orphan.withdrawalID); got != lamports(fee+test.first) {
				t.Fatalf("premise: the settlement charged %s, want %s", got, lamports(fee+test.first))
			}
			projectCanonicalOrphan(t, orphan.db, orphan.transactionID, "reorg-projector")
			if test.second != test.first {
				chargeRent(t, orphan.db, orphan.transactionID, test.second)
			}
			reinclude(t, orphan, false)
			if got := nativeCharged(t, orphan.db, orphan.withdrawalID); got != lamports(fee+test.second) {
				t.Errorf("the re-included payout charges the treasury %s, want its fee and the %s rent it paid",
					got, lamports(test.second))
			}
			projectCanonicalOrphan(t, orphan.db, orphan.transactionID, "reorg-projector")
			if got := nativeCharged(t, orphan.db, orphan.withdrawalID); got != lamports(fee+test.first) {
				t.Errorf("off chain again the payout charges the treasury %s, want the fee and the %s rent it settled",
					got, lamports(test.first))
			}
			reinclude(t, orphan, false)
			if got := nativeCharged(t, orphan.db, orphan.withdrawalID); got != lamports(fee+test.second) {
				t.Errorf("included a third time the payout charges the treasury %s, want its fee and the %s rent it paid",
					got, lamports(test.second))
			}
			if got := payoutState(t, orphan.db, orphan.withdrawalID); got != "confirmed/- off_chain=false confirmed=1 failed=0 incidents=-" {
				t.Errorf("the re-included payout is %q, want it confirmed as it settled", got)
			}
		})
	}
}

// The payer's wallets row, where a hold overrun's incident is named.
func seedTreasuryWalletOf(t *testing.T, db *gorm.DB, transactionID uuid.UUID, derivationPath string) {
	t.Helper()
	metaID := uuid.New()
	mustExec(t, db, `
		INSERT INTO wallet_meta (id, blockchain_id)
		SELECT ?, blockchain_id FROM chain_transactions WHERE id = ?`, metaID, transactionID)
	mustExec(t, db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		SELECT ?, sender_address, ?, 0, ?, now(), now() FROM chain_transactions WHERE id = ?`,
		uuid.New(), metaID, derivationPath, transactionID)
}

func transactionIncidents(t *testing.T, db *gorm.DB, transactionID uuid.UUID) string {
	t.Helper()
	var incidents string
	if err := db.Raw(`
		SELECT COALESCE(string_agg(kind || ':' || trim_scale(amount)::text, ',' ORDER BY kind), '-')
		  FROM treasury_incidents WHERE chain_transaction_id = ?`, transactionID).Row().Scan(&incidents); err != nil {
		t.Fatal(err)
	}
	return incidents
}

// Re-included past its hold (the Rent sysvar rose), the rent posts as charged beside the incident naming the
// overrun, as settlement names it; a later re-inclusion keeps the incident the first one raised.
func TestASolanaReinclusionThatChargedRentPastItsHoldNamesTheOverrun(t *testing.T) {
	t.Parallel()
	const fee = int64(5_000)
	lamports := func(amount int64) string { return decimal.NewFromInt(amount).Shift(-solanaDecimals).String() }
	for _, test := range []struct {
		name          string
		first, second int64
		third         int64
	}{
		{"all of it, then past the hold", destinationRentLamports, destinationRentLamports + 1_000, 0},
		{"none, then past the hold", 0, destinationRentLamports + 1_000, 0},
		{"part, then past the hold", 1_000, destinationRentLamports + 1_000, 0},
		{"past the hold, then further past it", destinationRentLamports, destinationRentLamports + 1_000,
			destinationRentLamports + 2_000},
	} {
		t.Run(test.name, func(t *testing.T) {
			orphan := settleSolanaPayoutThatPaid(t, test.first)
			seedTreasuryWalletOf(t, orphan.db, orphan.transactionID, "m/44h/501h/0h")
			last := test.second
			for _, rent := range []int64{test.second, test.third} {
				if rent == 0 {
					break
				}
				projectCanonicalOrphan(t, orphan.db, orphan.transactionID, "reorg-projector")
				chargeRent(t, orphan.db, orphan.transactionID, rent)
				reinclude(t, orphan, false)
				last = rent
			}
			if got := nativeCharged(t, orphan.db, orphan.withdrawalID); got != lamports(fee+last) {
				t.Errorf("the re-included payout charges the treasury %s, want its fee and the rent it paid, %s",
					got, lamports(fee+last))
			}
			if got := transactionIncidents(t, orphan.db, orphan.transactionID); got != "rent_hold_overrun:-0.000001" {
				t.Errorf("incidents %s, want the first re-inclusion's 1,000-lamport overrun named", got)
			}
		})
	}
}

// Reorganised out before it settled, the payout settles once, at the rent its re-inclusion charged.
func TestAnUnsettledSolanaPayoutReincludedAtOtherRentSettlesThatRentOnce(t *testing.T) {
	t.Parallel()
	part := destinationRentLamports - 890_880
	fixture := seedSolanaNetwork(t, true)
	execution, err := fixture.store.Claim(context.Background(), "solana-worker",
		[]uuid.UUID{fixture.blockchainID}, time.Minute)
	if err != nil || execution == nil {
		t.Fatalf("claim the Solana withdrawal: %v", err)
	}
	prepared, err := fixture.store.PrepareSignedTransaction(context.Background(),
		execution.Lease, fixture.signer, solanaSigningRequest(100_200, 100_300, destinationRentLamports))
	if err != nil {
		t.Fatalf("sign the Solana withdrawal: %v", err)
	}
	if _, err := fixture.store.Broadcast(context.Background(), prepared,
		func(context.Context, string) (solanaoutbound.SendOutcome, string, error) {
			return solanaoutbound.SendAccepted, "sig", nil
		}); err != nil {
		t.Fatalf("broadcast the Solana withdrawal: %v", err)
	}
	orphan := laneOrphan{db: fixture.db, withdrawalID: fixture.withdrawalID,
		transactionID: observeSolanaInclusion(t, fixture, prepared.TxHash, prepared.FeeLamports, true)}
	projectCanonicalOrphan(t, orphan.db, orphan.transactionID, "reorg-projector")
	chargeRent(t, orphan.db, orphan.transactionID, part)
	reinclude(t, orphan, false)
	if err := fixture.store.SettleNext(context.Background(), "solana-settler"); err != nil {
		t.Fatalf("settle the re-included Solana withdrawal: %v", err)
	}
	if got, want := nativeCharged(t, orphan.db, orphan.withdrawalID),
		decimal.NewFromInt(5_000+part).Shift(-solanaDecimals).String(); got != want {
		t.Errorf("the payout charges the treasury %s, want %s: its fee and the re-inclusion's rent, once", got, want)
	}
}

// A failed re-inclusion charged no rent: the settled rent comes back off.
func TestASolanaPayoutReincludedAsAFailureKeepsOnlyItsFee(t *testing.T) {
	t.Parallel()
	orphan := settleSolanaPayoutThatPaid(t, destinationRentLamports)
	projectCanonicalOrphan(t, orphan.db, orphan.transactionID, "reorg-projector")
	chargeRent(t, orphan.db, orphan.transactionID, 0)
	reinclude(t, orphan, true)
	if got := nativeCharged(t, orphan.db, orphan.withdrawalID); got != "0.000005" {
		t.Errorf("the payout that failed on re-inclusion charges the treasury %s, want its fee alone", got)
	}
	if got := payoutState(t, orphan.db, orphan.withdrawalID); got != "confirmed/- off_chain=false confirmed=1 failed=0 incidents=-" {
		t.Errorf("the payout is %q, want it confirmed as it settled", got)
	}
	// The door gives back the amount alone: the rent is back already.
	if failed, err := opstest.Fail(t, orphan.db, orphan.withdrawalID); err != nil || failed.Status != "failed" {
		t.Fatalf("the door on the payout that failed on re-inclusion = %+v, %v; want it failed", failed, err)
	}
	if got := nativeCharged(t, orphan.db, orphan.withdrawalID); got != "0.000005" {
		t.Errorf("after the door the payout charges the treasury %s, want its fee alone", got)
	}
}

// Only a payout that held rent re-derives it: a SOL payout's lamport delta is its principal.
func TestASolanaPayoutThatHeldNoRentReincludesAsItSettled(t *testing.T) {
	t.Parallel()
	for _, spl := range []bool{false, true} {
		orphan := seedSettledSolanaLane(t, spl, 0)
		settled := nativeCharged(t, orphan.db, orphan.withdrawalID)
		projectCanonicalOrphan(t, orphan.db, orphan.transactionID, "reorg-projector")
		reinclude(t, orphan, false)
		if got := nativeCharged(t, orphan.db, orphan.withdrawalID); got != settled {
			t.Errorf("token %t: the re-included payout charges the treasury %s, want the %s it settled", spl, got, settled)
		}
	}
}

// A second reorg takes the re-derived rent back with the rest, and its re-inclusion derives the rent again.
func TestASolanaPayoutReincludedTwiceChargesTheRentOfItsLastInclusion(t *testing.T) {
	t.Parallel()
	part := destinationRentLamports - 890_880
	orphan := settleSolanaPayoutThatPaid(t, destinationRentLamports)
	projectCanonicalOrphan(t, orphan.db, orphan.transactionID, "reorg-projector")
	chargeRent(t, orphan.db, orphan.transactionID, part)
	reinclude(t, orphan, false)
	projectCanonicalOrphan(t, orphan.db, orphan.transactionID, "reorg-projector")
	reinclude(t, orphan, false)
	if got, want := nativeCharged(t, orphan.db, orphan.withdrawalID),
		decimal.NewFromInt(5_000+part).Shift(-solanaDecimals).String(); got != want {
		t.Errorf("the payout re-included twice charges the treasury %s, want %s", got, want)
	}
	if got := payoutState(t, orphan.db, orphan.withdrawalID); got != "confirmed/- off_chain=false confirmed=1 failed=0 incidents=-" {
		t.Errorf("the payout re-included twice is %q, want it confirmed as it settled", got)
	}
}
