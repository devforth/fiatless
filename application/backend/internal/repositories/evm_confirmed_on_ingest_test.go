package repositories_test

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/confirmationworker"
	"fiatless/internal/models"
	"fiatless/internal/ops"
	"fiatless/internal/outbound"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// A scanner can reach a transaction already as deep as its network's policy, and the confirmation worker then
// confirms it on its next tick, before the lanes' 30-second link task: BSC's scanner trails its node, Ethereum's is
// back from downtime. Each sweep leg's transaction.confirmed still says the install's funds moved nothing, the
// payout's says what it paid, once, each says what getTransaction does after the link task, and a customer's payment
// in the same blocks is credited as before.
func TestLegsAndAPayoutConfirmedOnTheTickTheyAreIngestedCarryTheirLinkedAmounts(t *testing.T) {
	for _, network := range []struct {
		name string
		// Zero keeps the fixture's count of twelve; otherwise a finalized tag this many blocks behind the head.
		finalizedBehind int64
	}{
		{"BSC trailing its node", 0},
		{"Ethereum back from downtime", 3},
	} {
		t.Run(network.name, func(t *testing.T) {
			f := newDrainFixture(t, time.Second, "FOR NO KEY UPDATE")
			ctx := context.Background()
			payouts := f.payoutWorker(t)
			payout := f.queuePayout(t, "0.05")
			source := &drainSource{
				world: f.world, blocks: map[int64][]chainevm.Observation{}, finalizedBehind: network.finalizedBehind}
			scanner := f.canonicalScannerOver(t, source)
			depth := int64(drainRequired)
			if network.finalizedBehind > 0 {
				f.requireFinalizedTag(t)
				depth = network.finalizedBehind + 1
				// The lanes read evidence at the tag: one step records it.
				f.confirmOnIngest(t, scanner, 1)
			}
			f.planAll(t)
			for range 4 {
				if err := f.sweeps.ReserveNext(ctx); err != nil {
					t.Fatal(err)
				}
			}
			// The native leg and the token wallet's gas top-up. The token leg waits for the top-up to settle, and
			// the payout for the treasury's address, which the top-up holds.
			for range 2 {
				if err := f.sweeps.ProcessNext(ctx); err != nil {
					t.Fatalf("send a leg: %v", err)
				}
			}
			legs := f.sentHashes()
			if len(legs) != 2 {
				t.Fatalf("premise: %d sends, want the native leg and the gas top-up:\n%s", len(legs), f.sweepReport(t))
			}
			f.confirmOnIngest(t, scanner, depth)
			for _, hash := range legs {
				f.assertConfirmedOnce(t, hash, f.asset.NativeAssetID, "0")
			}
			if mode := sweepScalarText(t, f.db, `SELECT confirmation_mode FROM chain_transactions WHERE tx_hash = ?`,
				legs[0]); (mode == "finalized_tag") != (network.finalizedBehind > 0) {
				t.Fatalf("premise: the legs confirmed under %s", mode)
			}

			// The link task, a backstop now: it settles what confirmed, which frees the token leg and the payout.
			f.settleAll(t, payouts)
			if err := f.sweeps.ProcessNext(ctx); err != nil {
				t.Fatalf("send the token leg: %v", err)
			}
			if err := payouts.ProcessNext(ctx); err != nil {
				t.Fatalf("send the payout: %v", err)
			}
			payment := f.payCustomer(t, *f.nativeWallet.Address, big.NewInt(70_000_000_000_000_000))
			sent := f.sentHashes()
			if len(sent) != 5 {
				t.Fatalf("premise: %d sends after the top-up settled, want the token leg, the payout and a payment:\n%s\n%s",
					len(sent), f.sweepReport(t), f.payoutReport(t, payout.ID))
			}
			f.confirmOnIngest(t, scanner, depth)
			payoutHash := f.payoutHash(t, payout.ID)
			for _, hash := range sent[2:] {
				switch hash {
				case payoutHash:
					f.assertConfirmedOnce(t, hash, f.asset.NativeAssetID, "-0.05")
				case payment:
					f.assertConfirmedOnce(t, hash, f.asset.NativeAssetID, "0.07")
				default:
					f.assertConfirmedOnce(t, hash, f.asset.TokenAssetID, "0")
				}
			}
			f.settleAll(t, payouts)

			if !f.sweepsSettled(t) || !f.payoutConfirmed(t, payout.ID) {
				t.Fatalf("the backstop did not settle everything:\n%s\n%s", f.sweepReport(t), f.payoutReport(t, payout.ID))
			}
			for _, hash := range sent {
				id := f.transactionID(t, hash)
				events := f.confirmedEvents(t, id)
				if len(events) != 1 {
					t.Fatalf("transaction %s has %d transaction.confirmed events after the backstop, want 1", hash, len(events))
				}
				if reported := reportedAmounts(t, f, id); !reflect.DeepEqual(events[0].Amounts, reported) {
					t.Fatalf("transaction %s: transaction.confirmed amounts %v, getTransaction %v",
						hash, events[0].Amounts, reported)
				}
				if ends := testutil.MerchantEndStates(t, f.db, "chain_transaction", id.String()); !reflect.DeepEqual(
					ends, []string{"transaction.confirmed/confirmed"}) {
					t.Fatalf("transaction %s: a merchant ends at %v", hash, ends)
				}
				if hash == payment {
					credit := customerWallet(t, f.db, *f.nativeWallet.WalletID, f.asset.NativeAssetID, "0.07")
					var named []namedWallet
					if err := json.Unmarshal(events[0].Wallets, &named); err != nil ||
						!reflect.DeepEqual(named, []namedWallet{credit}) {
						t.Fatalf("the payment's transaction.confirmed credits %s (err %v), want %+v",
							events[0].Wallets, err, credit)
					}
					assertTransactionWallets(t, f.db, id, credit)
					continue
				}
				if events[0].Wallets != nil {
					t.Fatalf("transaction %s credits customers %s, but our own wallets sent it", hash, events[0].Wallets)
				}
			}
			if ends := testutil.MerchantEndStates(t, f.db, "withdrawal", payout.ID.String()); !reflect.DeepEqual(
				ends, []string{"withdrawal.confirmed/confirmed"}) {
				t.Fatalf("the payout: a merchant ends at %v", ends)
			}
			// The payout's events in write order, each at least a millisecond after the one before.
			var written []struct {
				Type       string    `gorm:"column:event_type"`
				OccurredAt time.Time `gorm:"column:occurred_at"`
			}
			if err := f.db.Raw(`
				SELECT event_type, occurred_at FROM outbox_events
				 WHERE aggregate_type = 'withdrawal' AND aggregate_id = ? ORDER BY created_at, id`,
				payout.ID.String()).Scan(&written).Error; err != nil {
				t.Fatal(err)
			}
			var lifecycle []string
			for index, event := range written {
				lifecycle = append(lifecycle, event.Type)
				if index > 0 && event.OccurredAt.Sub(written[index-1].OccurredAt) < time.Millisecond {
					t.Fatalf("the payout's %s came %s after the event before it, want a millisecond at least",
						event.Type, event.OccurredAt.Sub(written[index-1].OccurredAt))
				}
			}
			if want := []string{"withdrawal.queued", "withdrawal.signing", "withdrawal.broadcast",
				"withdrawal.confirming", "withdrawal.confirmed"}; !reflect.DeepEqual(lifecycle, want) {
				t.Fatalf("the payout's events %v, want %v", lifecycle, want)
			}
		})
	}
}

// An ERC-20 call that succeeded and moved nothing fails the payout: from the confirming step on, neither
// transaction.confirmed nor getTransaction says it paid.
func TestATokenPayoutThatMovedNothingIsNotAnnouncedAsPaid(t *testing.T) {
	for _, variant := range []struct {
		name                 string
		delivered, laneFirst bool
	}{
		{"delivered, confirmed on the first visit", true, false},
		{"moved nothing, confirmed on the first visit", false, false},
		{"moved nothing, linked at detection", false, true},
	} {
		t.Run(variant.name, func(t *testing.T) {
			f := newDrainFixture(t, time.Second, "FOR NO KEY UPDATE")
			payouts := f.payoutWorker(t)
			f.world.credit(1, sweepTreasuryAddress, true, big.NewInt(5_000_000))
			var account models.ProjectAssetAccount
			if err := f.db.Where("chain_asset_id = ?", f.asset.TokenAssetID).First(&account).Error; err != nil {
				t.Fatal(err)
			}
			creditOutboundAccount(t, f.db, account, testutil.MustParseExactAmount("5"))
			now, one := time.Now().UTC(), testutil.MustParseExactAmount("1")
			payout := models.Withdrawal{
				ID: uuid.New(), BlockchainID: f.asset.BlockchainID, ChainAssetID: f.asset.TokenAssetID,
				AllowlistRevision: drainRevision, Source: "treasury", Amount: one, RawAmount: one.String(),
				DestinationType:    models.WithdrawalDestinationAddress,
				DestinationAddress: common.HexToAddress("0x52908400098527886e0f7030069857d2e4169ee7").Hex(),
				FeePolicy:          models.WithdrawalFeePolicyNormal, Status: models.WithdrawalStatusQueued,
				MaxAttempts: 10, NextAttemptAt: &now, RequestedBy: "drain-test",
			}
			if err := f.db.Omit(clause.Associations).Create(&payout).Error; err != nil {
				t.Fatalf("queue the token payout: %v", err)
			}
			source := &drainSource{world: f.world, blocks: map[int64][]chainevm.Observation{}}
			scanner := f.canonicalScannerOver(t, source)
			if err := payouts.ProcessNext(context.Background()); err != nil {
				t.Fatalf("send the token payout: %v", err)
			}
			hash := f.payoutHash(t, payout.ID)
			want, settled := []map[string]string{}, "failed/protocol_execution_failed"
			if variant.delivered {
				want, settled = []map[string]string{{"asset_id": f.asset.TokenAssetID.String(), "amount": "-1"}}, "confirmed/"
			} else {
				source.logless = hash
			}
			if variant.laneFirst {
				f.confirmOnIngest(t, scanner, 1)
				f.settleAll(t, payouts)
			}
			f.confirmOnIngest(t, scanner, drainRequired)
			id := f.transactionID(t, hash)
			for _, moment := range []string{"before its lane settles it", "once it settled"} {
				if moment == "once it settled" {
					f.settleAll(t, payouts)
					if got := sweepScalarText(t, f.db, `SELECT status || '/' || COALESCE(failure_code, '')
						FROM withdrawals WHERE id = ?`, payout.ID); got != settled {
						t.Fatalf("premise: the payout settled %s, want %s", got, settled)
					}
				}
				events := f.confirmedEvents(t, id)
				if len(events) != 1 || !reflect.DeepEqual(events[0].Amounts, want) {
					t.Fatalf("%s: transaction.confirmed %+v, want one carrying %v", moment, events, want)
				}
				if reported := reportedAmounts(t, f, id); !reflect.DeepEqual(reported, want) {
					t.Fatalf("%s: getTransaction amounts %v, want %v", moment, reported, want)
				}
			}
		})
	}
}

// A send whose answer was lost confirms before its lane adopts it: a leg's confirmation repeats once linked, a
// payout's is sent then, and each last one says what getTransaction does.
func TestASendWhoseAnswerWasLostIsAnnouncedAsItsLaneAdoptsIt(t *testing.T) {
	for _, target := range []string{"sweep leg", "payout"} {
		t.Run(target, func(t *testing.T) {
			f := newDrainFixture(t, time.Second, "FOR NO KEY UPDATE")
			ctx := context.Background()
			payouts := f.payoutWorker(t)
			payout := f.queuePayout(t, "0.05")
			scanner := f.canonicalScanner(t)
			f.world.lostAnswers = 1
			if target == "sweep leg" {
				f.planAll(t)
				for range 4 {
					if err := f.sweeps.ReserveNext(ctx); err != nil {
						t.Fatal(err)
					}
				}
				t.Logf("the send: %v", f.sweeps.ProcessNext(ctx))
			} else if err := payouts.ProcessNext(ctx); err != nil {
				t.Fatalf("send the payout: %v", err)
			}
			sent := f.sentHashes()
			if len(sent) != 1 {
				t.Fatalf("premise: %d sends, want one", len(sent))
			}
			status := func() string {
				if target == "payout" {
					return sweepScalarText(t, f.db, `SELECT status FROM withdrawals WHERE id = ?`, payout.ID)
				}
				return sweepScalarText(t, f.db, `
					SELECT execution.status FROM evm_sweep_signed_transaction_intents AS intent
					  JOIN evm_sweep_leg_executions AS execution ON execution.id = intent.evm_sweep_leg_execution_id
					 WHERE intent.tx_hash = ?`, sent[0])
			}
			if got := status(); got != map[string]string{"sweep leg": "reconciliation_required", "payout": "signing"}[target] {
				t.Fatalf("premise: the %s is %s after its send, want it awaiting reconciliation", target, got)
			}
			f.confirmOnIngest(t, scanner, drainRequired)
			id := f.transactionID(t, sent[0])
			first := f.confirmedEvents(t, id)
			for range 4 {
				for _, step := range []func(context.Context) error{
					f.sweeps.ReconcileNext, payouts.ReconcileNext, f.sweeps.SettleNext, payouts.SettleNext,
				} {
					if err := step(ctx); err != nil {
						t.Fatalf("the lanes' backstops: %v", err)
					}
				}
				f.confirmAll(t)
			}
			if got := status(); got != map[string]string{"sweep leg": "settled", "payout": "confirmed"}[target] {
				t.Fatalf("premise: the lane left the %s %s:\n%s\n%s", target, got, f.sweepReport(t),
					f.payoutReport(t, payout.ID))
			}
			reported := reportedAmounts(t, f, id)
			events := f.confirmedEvents(t, id)
			if target == "sweep leg" {
				if len(first) != 1 || reflect.DeepEqual(first[0].Amounts, reported) {
					t.Fatalf("premise: at confirmation the leg sent %+v, want one with its deposit side alone, not %v",
						first, reported)
				}
				if len(events) != 2 || events[1].Generation != events[0].Generation ||
					!reflect.DeepEqual(events[1].Amounts, reported) {
					t.Fatalf("transaction.confirmed %+v, want the first and one repeat of its generation carrying %v",
						events, reported)
				}
			} else if len(first) != 0 || len(events) != 1 || !reflect.DeepEqual(events[0].Amounts, reported) {
				t.Fatalf("transaction.confirmed %+v at confirmation, then %+v; want none, then one carrying %v",
					first, events, reported)
			}
			if ends := testutil.MerchantEndStates(t, f.db, "chain_transaction", id.String()); !reflect.DeepEqual(
				ends, []string{"transaction.confirmed/confirmed"}) {
				t.Fatalf("a merchant ends at %v", ends)
			}
		})
	}
}

// No lane writes it, but a claim on a payout the install cannot see would announce nothing and come back every pass.
func TestAPayoutLinkedWhereTheInstallCannotSeeItIsNotClaimedLate(t *testing.T) {
	f := newDrainFixture(t, time.Second, "FOR NO KEY UPDATE")
	ctx := context.Background()
	payouts := f.payoutWorker(t)
	payout := f.queuePayout(t, "0.05")
	scanner := f.canonicalScanner(t)
	f.world.lostAnswers = 1
	if err := payouts.ProcessNext(ctx); err != nil {
		t.Fatalf("send the payout: %v", err)
	}
	f.confirmOnIngest(t, scanner, drainRequired)
	for range 4 {
		for _, step := range []func(context.Context) error{payouts.ReconcileNext, payouts.SettleNext} {
			if err := step(ctx); err != nil {
				t.Fatalf("the lane's backstops: %v", err)
			}
		}
	}
	if got := sweepScalarText(t, f.db, `SELECT status FROM withdrawals WHERE id = ?`, payout.ID); got != "confirmed" {
		t.Fatalf("premise: the lane left the payout %s", got)
	}
	id := f.transactionID(t, f.sentHashes()[0])
	for _, table := range []string{"project_chain_transaction_roles", "project_chain_transactions"} {
		testutil.WithTriggersDisabled(t, f.db, table, func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `DELETE FROM `+table+` WHERE chain_transaction_id = ?`, id)
		})
	}
	f.confirmAll(t)
	if events := f.confirmedEvents(t, id); len(events) != 0 {
		t.Fatalf("transaction.confirmed %+v for a transaction the install cannot see", events)
	}
}

// A payout to one of the install's own customer addresses: while its lane has not adopted it, its customer side alone
// would read as money in, so its confirmation waits, and the customer address's credit posts at confirmation anyway.
func TestAPayoutToACustomerAddressIsAnnouncedOnceItsLaneAdoptsIt(t *testing.T) {
	for _, variant := range []struct {
		name            string
		token, answered bool
	}{
		{"native, answer lost", false, false},
		{"ERC-20, answer lost", true, false},
		{"native, answered", false, true},
	} {
		t.Run(variant.name, func(t *testing.T) {
			f := newDrainFixture(t, time.Second, "FOR NO KEY UPDATE")
			ctx := context.Background()
			payouts := f.payoutWorker(t)
			asset, amount := f.asset.NativeAssetID, "0.05"
			if variant.token {
				asset, amount = f.asset.TokenAssetID, "1"
			}
			payout := f.queuePayoutTo(t, asset, amount, *f.tokenWallet.Address)
			scanner := f.canonicalScanner(t)
			if !variant.answered {
				f.world.lostAnswers = 1
			}
			if err := payouts.ProcessNext(ctx); err != nil {
				t.Fatalf("send the payout: %v", err)
			}
			f.confirmOnIngest(t, scanner, drainRequired)
			id := f.transactionID(t, f.sentHashes()[0])
			if credits := f.scalar(t, `
				SELECT count(*) FROM project_asset_postings AS posting
				  JOIN chain_effects AS effect ON effect.id = posting.chain_effect_id
				  JOIN chain_events AS event ON event.id = effect.event_id
				 WHERE event.chain_transaction_id = ? AND effect.wallet_id = ?`, id, *f.tokenWallet.WalletID); credits != 1 {
				t.Fatalf("the customer address's credit posted %d times at confirmation, want once", credits)
			}
			if first := f.confirmedEvents(t, id); len(first) != map[bool]int{false: 0, true: 1}[variant.answered] {
				t.Fatalf("transaction.confirmed %+v at confirmation, want one only for a payout its lane adopted", first)
			}
			for range 4 {
				for _, step := range []func(context.Context) error{payouts.ReconcileNext, payouts.SettleNext} {
					if err := step(ctx); err != nil {
						t.Fatalf("the lane's backstops: %v", err)
					}
				}
				f.confirmAll(t)
			}
			if !f.payoutConfirmed(t, payout.ID) {
				t.Fatalf("premise: the lane left the payout %s", f.payoutReport(t, payout.ID))
			}
			want := []map[string]string{{"asset_id": asset.String(), "amount": "0"}}
			if events := f.confirmedEvents(t, id); len(events) != 1 || !reflect.DeepEqual(events[0].Amounts, want) {
				t.Fatalf("transaction.confirmed %+v, want one carrying %v", events, want)
			}
			if reported := reportedAmounts(t, f, id); !reflect.DeepEqual(reported, want) {
				t.Fatalf("getTransaction amounts %v, want %v", reported, want)
			}
			if ends := testutil.MerchantEndStates(t, f.db, "chain_transaction", id.String()); !reflect.DeepEqual(
				ends, []string{"transaction.confirmed/confirmed"}) {
				t.Fatalf("a merchant ends at %v", ends)
			}
		})
	}
}

// A lane that fails a payout it never linked although its bytes landed, as an older release's schema let it, ends the
// hold: the late pass names the landing as failed_payout_landed and announces the customer address's credit, as
// getTransaction does.
func TestAPayoutFailedUnlinkedAfterItLandedIsNamedAndItsCreditAnnounced(t *testing.T) {
	f := newDrainFixture(t, time.Second, "FOR NO KEY UPDATE")
	payouts := f.payoutWorker(t)
	payout := f.queuePayoutTo(t, f.asset.NativeAssetID, "0.05", *f.tokenWallet.Address)
	scanner := f.canonicalScanner(t)
	f.world.lostAnswers = 1
	if err := payouts.ProcessNext(context.Background()); err != nil {
		t.Fatalf("send the payout: %v", err)
	}
	f.confirmOnIngest(t, scanner, drainRequired)
	id := f.transactionID(t, f.sentHashes()[0])
	if events := f.confirmedEvents(t, id); len(events) != 0 {
		t.Fatalf("premise: transaction.confirmed %+v while the payout's lane has not adopted it", events)
	}
	fence := f.scalar(t, `SELECT lease_fencing_token FROM withdrawals WHERE id = ? AND status = 'signing'`, payout.ID)
	// The lifecycle guard now keeps an EVM payout with a live nonce signing; the older release's move, past it.
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`ALTER TABLE withdrawals DISABLE TRIGGER withdrawals_identity_lifecycle_guard`).
			Error; err != nil {
			return err
		}
		if err := outbound.FailExhausted(tx, payout.ID, fence, "drain-test"); err != nil {
			return err
		}
		// Fires the queued outbox write: ALTER TABLE refuses a table with pending trigger events.
		if err := tx.Exec(`SET CONSTRAINTS ALL IMMEDIATE`).Error; err != nil {
			return err
		}
		return tx.Exec(`ALTER TABLE withdrawals ENABLE TRIGGER withdrawals_identity_lifecycle_guard`).Error
	}); err != nil {
		t.Fatalf("fail the payout: %v", err)
	}
	f.confirmAll(t)
	want := []map[string]string{{"asset_id": f.asset.NativeAssetID.String(), "amount": "0.05"}}
	if events := f.confirmedEvents(t, id); len(events) != 1 || !reflect.DeepEqual(events[0].Amounts, want) {
		t.Fatalf("transaction.confirmed %+v, want one carrying %v", events, want)
	}
	if reported := reportedAmounts(t, f, id); !reflect.DeepEqual(reported, want) {
		t.Fatalf("getTransaction amounts %v, want %v", reported, want)
	}
	if named := f.scalar(t, `SELECT count(*) FROM treasury_incidents
		WHERE chain_transaction_id = ? AND kind = 'failed_payout_landed'`, id); named != 1 {
		t.Fatalf("%d failed_payout_landed incidents, want one", named)
	}
}

// An ERC-20 payout the chain leaves undecided, credited elsewhere (unclear) or skimmed in transit (short), is announced
// once its outcome is decided: by an operator's ruling, or as the short transfer settles beside its incident.
func TestAnUndecidedPayoutIsAnnouncedOnceItsOutcomeIsDecided(t *testing.T) {
	for _, variant := range []struct {
		name, ruling, settled string
		skim                  bool
		paid                  bool
	}{
		{"unclear, ruled undelivered", "failed", "failed", false, false},
		{"unclear, ruled delivered", "delivered", "confirmed", false, true},
		{"short", "", "confirmed", true, true},
	} {
		t.Run(variant.name, func(t *testing.T) {
			f := newDrainFixture(t, time.Second, "FOR NO KEY UPDATE")
			ctx := context.Background()
			payouts := f.payoutWorker(t)
			payout := f.queuePayoutTo(t, f.asset.TokenAssetID, "1", "0x52908400098527886e0f7030069857d2e4169ee7")
			source := &drainSource{world: f.world, blocks: map[int64][]chainevm.Observation{}}
			scanner := f.canonicalScannerOver(t, source)
			if err := payouts.ProcessNext(ctx); err != nil {
				t.Fatalf("send the payout: %v", err)
			}
			hash := f.payoutHash(t, payout.ID)
			elsewhere := evmConvergenceAddressTopic("0x" + strings.Repeat("7", 40))
			source.edit = func(observation *chainevm.Observation) {
				if observation.TxHash != hash || len(observation.Logs) != 1 {
					return
				}
				transfer, diverted := observation.Logs[0], observation.Logs[0]
				diverted.Topics = []string{transfer.Topics[0], transfer.Topics[1], elsewhere}
				if !variant.skim {
					observation.Logs = []chainevm.LogObservation{diverted}
					return
				}
				transfer.Data, diverted.Data = erc20SweepUint256(big.NewInt(900_000)), erc20SweepUint256(big.NewInt(100_000))
				diverted.LogIndex += 1000
				observation.Logs = []chainevm.LogObservation{transfer, diverted}
			}
			f.confirmOnIngest(t, scanner, drainRequired)
			id := f.transactionID(t, hash)
			movement := sweepScalarText(t, f.db, `SELECT public.withdrawal_transfer_movement(?, ?)`, payout.ID, id)
			if movement != map[bool]string{false: "unclear", true: "short"}[variant.skim] {
				t.Fatalf("premise: the transfer's movement is %s", movement)
			}
			if first := f.confirmedEvents(t, id); len(first) != 0 {
				t.Fatalf("transaction.confirmed %+v before the payout's outcome is decided, want none", first)
			}
			if variant.ruling != "" {
				if err := payouts.SettleNext(ctx); err == nil {
					t.Fatalf("premise: the unclear payout settled unruled: %s", f.payoutReport(t, payout.ID))
				}
				f.confirmAll(t)
				testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(db *gorm.DB) {
					if _, err := ops.RuleSettlement(ctx, db, ops.RuleSettlementRequest{
						WithdrawalID: payout.ID, Outcome: variant.ruling, Operator: "drain-test@example.test",
						Reason: "the token's own ledger shows where it went",
					}); err != nil {
						t.Fatalf("rule the payout: %v", err)
					}
				})
			}
			f.settleAll(t, payouts)
			if got := sweepScalarText(t, f.db, `SELECT status FROM withdrawals WHERE id = ?`, payout.ID); got != variant.settled {
				t.Fatalf("premise: the payout settled %s, want %s", got, variant.settled)
			}
			want := []map[string]string{}
			if variant.paid {
				want = []map[string]string{{"asset_id": f.asset.TokenAssetID.String(), "amount": "-1"}}
			}
			if events := f.confirmedEvents(t, id); len(events) != 1 || !reflect.DeepEqual(events[0].Amounts, want) {
				t.Fatalf("transaction.confirmed %+v, want one carrying %v", events, want)
			}
			if reported := reportedAmounts(t, f, id); !reflect.DeepEqual(reported, want) {
				t.Fatalf("getTransaction amounts %v, want %v", reported, want)
			}
		})
	}
}

// Older writers spelled the generation as a JSON string, and earlier still put the project in the key; a release whose
// late payout claim ran out of time never announced. None keeps the late payout claim busy once the upgrade's
// migration queued what it could still announce: the drain returns at once, or after announcing the transaction once
// in today's key.
func TestAnEarlierVersionsConfirmationDoesNotSpinTheLatePayoutClaim(t *testing.T) {
	for _, variant := range []struct {
		name, rewrite string
		announced     int64
	}{
		{"generation as a string", `UPDATE outbox_events
			SET payload = jsonb_set(payload, '{canonicality_generation}', to_jsonb(payload->>'canonicality_generation'))
			              || '{"fixture": true}'`, 0},
		{"key with the project", `UPDATE outbox_events
			SET deduplication_key = deduplication_key || ':' || gen_random_uuid()::text`, 1},
		{"never announced", `DELETE FROM outbox_events`, 1},
	} {
		t.Run(variant.name, func(t *testing.T) {
			f := newDrainFixture(t, time.Second, "FOR NO KEY UPDATE")
			payouts := f.payoutWorker(t)
			payout := f.queuePayout(t, "0.05")
			scanner := f.canonicalScanner(t)
			if err := payouts.ProcessNext(context.Background()); err != nil {
				t.Fatal(err)
			}
			// Linked at detection, as the lane's link task does long before a finalized tag.
			f.confirmOnIngest(t, scanner, 1)
			f.settleAll(t, payouts)
			f.confirmOnIngest(t, scanner, drainRequired)
			f.settleAll(t, payouts)
			id := f.transactionID(t, f.payoutHash(t, payout.ID))
			if events := f.confirmedEvents(t, id); len(events) != 1 || !f.payoutConfirmed(t, payout.ID) {
				t.Fatalf("premise: %+v, %s", events, f.payoutReport(t, payout.ID))
			}
			testutil.WithTriggersDisabled(t, f.db, "outbox_events", func(tx *gorm.DB) {
				testutil.MustExec(t, tx, variant.rewrite+`
					 WHERE aggregate_type = 'chain_transaction' AND aggregate_id = ? AND event_type = 'transaction.confirmed'`,
					id.String())
			})
			// The upgrade past that release: its migration queues what the late payout claim could still announce.
			testutil.MustExec(t, f.db, latePayoutBackfill(t))
			before := f.scalar(t, `SELECT count(*) FROM outbox_events`)
			// The EVM schedule's budget of 128 claims; a spin spends it long before the timeout.
			testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				processor, err := confirmationworker.NewProcessor(runtime, "drain-runtime-confirmations")
				if err != nil {
					t.Fatal(err)
				}
				processor.AnnounceEveryPayout()
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				result, err := confirmationworker.Drain(ctx, processor, f.asset.BlockchainID, confirmationTestStream, 128)
				if err != nil || result.Disposition != confirmationworker.DrainCaughtUp ||
					int64(result.Processed) != variant.announced {
					t.Fatalf("an idle network's drain: %+v (err %v), want caught_up after %d claims",
						result, err, variant.announced)
				}
			})
			if written := f.scalar(t, `SELECT count(*) FROM outbox_events`) - before; written != variant.announced {
				t.Fatalf("the drain wrote %d events, want %d", written, variant.announced)
			}
			if variant.announced == 0 {
				return
			}
			if reported, events := reportedAmounts(t, f, id), f.confirmedEvents(t, id); !reflect.DeepEqual(
				events[len(events)-1].Amounts, reported) {
				t.Fatalf("the last transaction.confirmed says %v, getTransaction %v", events[len(events)-1].Amounts, reported)
			}
		})
	}
}

// The late payout migration's backfill statement, by the file's name whatever its version.
func latePayoutBackfill(t *testing.T) string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(testutil.MigrationsDir(t),
		"*_a_payouts_announcement_waits_in_the_late_work_queue.up.sql"))
	if err != nil || len(files) != 1 {
		t.Fatalf("the late payout migration: %v (%v)", files, err)
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	_, backfill, found := strings.Cut(string(raw), "-- What the late payout claim could still announce")
	backfill, _, cut := strings.Cut(backfill, "\nCOMMIT;")
	if !found || !cut || !strings.Contains(backfill, "INSERT INTO public.late_work_transactions") {
		t.Fatalf("the late payout backfill not found:\n%s", backfill)
	}
	return backfill[strings.Index(backfill, "INSERT INTO"):]
}

// A reorganisation reverts a payout's transaction: the revert takes back what that transaction was announced as, and
// nothing when it was not announced, and once it confirms again its last transaction.confirmed says what getTransaction
// does. Held until its lane adopts it, answered and settled, or reorganised out while only detected.
func TestARevertTakesBackWhatThePayoutsTransactionWasAnnouncedAs(t *testing.T) {
	for _, variant := range []struct {
		name                       string
		customer, answered, settle bool
		depth                      int64
		paid                       string
	}{
		{"held to a customer address, reorged before its lane adopts it", true, false, false, drainRequired, "0"},
		{"answered to a customer address, reorged after it settled", true, true, true, drainRequired, "0"},
		{"answered to an outside address, reorged after it settled", false, true, true, drainRequired, "-0.05"},
		{"answered to an outside address, reorged while detected", false, true, false, 1, "-0.05"},
	} {
		t.Run(variant.name, func(t *testing.T) {
			f := newDrainFixture(t, time.Second, "FOR NO KEY UPDATE")
			ctx := context.Background()
			payouts := f.payoutWorker(t)
			destination := "0x52908400098527886e0f7030069857d2e4169ee7"
			if variant.customer {
				destination = *f.tokenWallet.Address
			}
			payout := f.queuePayoutTo(t, f.asset.NativeAssetID, "0.05", destination)
			scanner := f.canonicalScanner(t)
			tip := f.world.Head()
			if !variant.answered {
				f.world.lostAnswers = 1
			}
			if err := payouts.ProcessNext(ctx); err != nil {
				t.Fatalf("send the payout: %v", err)
			}
			backstops := func() {
				for range 4 {
					for _, step := range []func(context.Context) error{payouts.ReconcileNext, payouts.SettleNext} {
						if err := step(ctx); err != nil {
							t.Fatalf("the lane's backstops: %v", err)
						}
					}
					f.confirmAll(t)
				}
			}
			f.confirmOnIngest(t, scanner, variant.depth)
			if variant.settle {
				backstops()
			}
			id := f.transactionID(t, f.sentHashes()[0])
			taken := confirmedEvent{Amounts: []map[string]string{}}
			if announced := f.confirmedEvents(t, id); len(announced) > 0 {
				taken = announced[len(announced)-1]
			}
			f.world.fork(tip)
			f.confirmOnIngest(t, scanner, 1)
			reverted := f.transactionEvents(t, id, "transaction.reverted")
			if len(reverted) != 1 || !reflect.DeepEqual(reverted[0].Amounts, taken.Amounts) ||
				string(reverted[0].Wallets) != string(taken.Wallets) {
				t.Fatalf("transaction.reverted %+v, want one taking back %+v", reverted, taken)
			}
			f.confirmOnIngest(t, scanner, drainRequired)
			backstops()
			if !f.payoutConfirmed(t, payout.ID) {
				t.Fatalf("premise: the lane left the payout %s", f.payoutReport(t, payout.ID))
			}
			reported := reportedAmounts(t, f, id)
			if want := []map[string]string{{"asset_id": f.asset.NativeAssetID.String(), "amount": variant.paid}}; !reflect.DeepEqual(
				reported, want) {
				t.Fatalf("premise: getTransaction amounts %v, want %v", reported, want)
			}
			events := f.confirmedEvents(t, id)
			generation := f.scalar(t, `SELECT canonicality_generation FROM chain_transactions WHERE id = ?`, id)
			if len(events) == 0 || events[len(events)-1].Generation != generation ||
				!reflect.DeepEqual(events[len(events)-1].Amounts, reported) {
				t.Fatalf("transaction.confirmed %+v, want the newest of generation %d carrying %v", events, generation, reported)
			}
			if ends := testutil.MerchantEndStates(t, f.db, "chain_transaction", id.String()); !reflect.DeepEqual(
				ends, []string{"transaction.confirmed/confirmed"}) {
				t.Fatalf("a merchant ends at %v", ends)
			}
		})
	}
}

// A treasury payout of asset to destination; a token payout first gives the treasury tokens on chain and in the ledger.
func (f *drainFixture) queuePayoutTo(t *testing.T, asset uuid.UUID, amount, destination string) models.Withdrawal {
	t.Helper()
	if asset == f.asset.TokenAssetID {
		f.world.credit(1, sweepTreasuryAddress, true, big.NewInt(5_000_000))
		var account models.ProjectAssetAccount
		if err := f.db.Where("chain_asset_id = ?", asset).First(&account).Error; err != nil {
			t.Fatal(err)
		}
		creditOutboundAccount(t, f.db, account, testutil.MustParseExactAmount("5"))
	}
	now, exact := time.Now().UTC(), testutil.MustParseExactAmount(amount)
	payout := models.Withdrawal{
		ID: uuid.New(), BlockchainID: f.asset.BlockchainID, ChainAssetID: asset,
		AllowlistRevision: drainRevision, Source: "treasury", Amount: exact, RawAmount: exact.String(),
		DestinationType: models.WithdrawalDestinationAddress, DestinationAddress: common.HexToAddress(destination).Hex(),
		FeePolicy: models.WithdrawalFeePolicyNormal, Status: models.WithdrawalStatusQueued,
		MaxAttempts: 10, NextAttemptAt: &now, RequestedBy: "drain-test",
	}
	if err := f.db.Omit(clause.Associations).Create(&payout).Error; err != nil {
		t.Fatalf("queue the payout: %v", err)
	}
	return payout
}

// Ethereum's choice: confirmed once the node's finalized tag reaches the block.
func (f *drainFixture) requireFinalizedTag(t *testing.T) {
	t.Helper()
	policyID := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO confirmation_policies (
			id, blockchain_id, version, mode, required_confirmation_count, target_phase,
			created_by, change_reason, activated_at, created_at)
		VALUES (?, ?, 2, 'finalized_tag', NULL, 'finalized', 'drain-test', 'Ethereum finalized tag', now(), now())`,
		policyID, f.asset.BlockchainID)
	testutil.MustExec(t, f.db, `
		UPDATE confirmation_policy_heads
		   SET policy_id = ?, policy_version = 2, activated_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE blockchain_id = ?`, policyID, f.asset.BlockchainID)
	f.policyID = policyID
}

// The node's head moves depth blocks on, the scanner catches up to it, then the confirmation worker runs.
func (f *drainFixture) confirmOnIngest(t *testing.T, scanner *scan.Scanner[chainevm.Observation], depth int64) {
	t.Helper()
	f.world.advanceHead(f.world.Head() + depth)
	for {
		result, err := scanner.RunOnce(context.Background())
		if err != nil {
			t.Fatalf("catch the scanner up: %v", err)
		}
		if result.Outcome == scan.OutcomeNoWork {
			break
		}
	}
	f.confirmAll(t)
}

// The confirmation worker as production runs it, as the runtime role.
func (f *drainFixture) confirmAll(t *testing.T) {
	t.Helper()
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		processor, err := confirmationworker.NewProcessor(runtime, "drain-runtime-confirmations")
		if err != nil {
			t.Fatal(err)
		}
		processor.AnnounceEveryPayout()
		for range 256 {
			err := processor.ProcessNext(context.Background(), f.asset.BlockchainID, confirmationTestStream)
			if errors.Is(err, confirmationworker.ErrNoTransaction) {
				return
			}
			if err != nil {
				t.Fatalf("confirm: %v", err)
			}
		}
		t.Fatal("the confirmation worker never ran out of work: a claim it cannot finish comes back")
	})
}

// The link task's ticks, the confirmation worker's between them: link, settle what confirmed, post a late link.
func (f *drainFixture) settleAll(t *testing.T, payouts interface{ SettleNext(context.Context) error }) {
	t.Helper()
	for range 4 {
		if err := f.sweeps.SettleNext(context.Background()); err != nil {
			t.Fatalf("settle a leg: %v", err)
		}
		if err := payouts.SettleNext(context.Background()); err != nil {
			t.Fatalf("settle the payout: %v", err)
		}
		f.confirmAll(t)
	}
}

// A stranger's native transfer to a customer address, sent through the node; returns its hash.
func (f *drainFixture) payCustomer(t *testing.T, to string, wei *big.Int) string {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	recipient := common.HexToAddress(to)
	signed, err := types.SignNewTx(key, types.LatestSignerForChainID(big.NewInt(drainChainID)), &types.LegacyTx{
		To: &recipient, Value: wei, Gas: drainNativeGas, GasPrice: big.NewInt(drainGasPrice),
	})
	if err != nil {
		t.Fatal(err)
	}
	wire, err := signed.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	hash, err := f.world.SendRawTransaction(context.Background(), wire)
	if err != nil {
		t.Fatalf("send the payment: %v", err)
	}
	return strings.ToLower(hash.Hex())
}

func (f *drainFixture) sentHashes() []string {
	var hashes []string
	for _, sent := range f.world.Sent() {
		hashes = append(hashes, strings.ToLower(sent.Hash().Hex()))
	}
	return hashes
}

type confirmedEvent struct {
	Amounts    []map[string]string `json:"amounts"`
	Wallets    json.RawMessage     `json:"wallets"`
	Generation int64               `json:"canonicality_generation"`
}

func (f *drainFixture) confirmedEvents(t *testing.T, transactionID uuid.UUID) []confirmedEvent {
	t.Helper()
	return f.transactionEvents(t, transactionID, "transaction.confirmed")
}

// Absent amounts read as getTransaction's empty list.
func (f *drainFixture) transactionEvents(t *testing.T, transactionID uuid.UUID, eventType string) []confirmedEvent {
	t.Helper()
	var payloads []string
	if err := f.db.Raw(`
		SELECT payload::text FROM outbox_events
		 WHERE aggregate_type = 'chain_transaction' AND aggregate_id = ? AND event_type = ?
		 ORDER BY occurred_at, id`, transactionID.String(), eventType).Scan(&payloads).Error; err != nil {
		t.Fatal(err)
	}
	events := make([]confirmedEvent, 0, len(payloads))
	for _, payload := range payloads {
		event := confirmedEvent{Amounts: []map[string]string{}}
		if err := json.Unmarshal([]byte(payload), &event); err != nil {
			t.Fatalf("decode %s %s: %v", eventType, payload, err)
		}
		events = append(events, event)
	}
	return events
}

// Confirmed, with exactly one transaction.confirmed, which carries one amount of one asset.
func (f *drainFixture) assertConfirmedOnce(t *testing.T, hash string, asset uuid.UUID, amount string) {
	t.Helper()
	id := f.transactionID(t, hash)
	if state := sweepScalarText(t, f.db, `SELECT state FROM chain_transactions WHERE id = ?`, id); state != "confirmed" {
		t.Fatalf("premise: transaction %s is %s, want confirmed on the confirmation worker's first visit", hash, state)
	}
	events := f.confirmedEvents(t, id)
	if len(events) != 1 {
		t.Fatalf("transaction %s sent %d transaction.confirmed events, want 1", hash, len(events))
	}
	want := []map[string]string{{"asset_id": asset.String(), "amount": amount}}
	if !reflect.DeepEqual(events[0].Amounts, want) {
		t.Fatalf("transaction %s: transaction.confirmed amounts %v, want %v", hash, events[0].Amounts, want)
	}
}

func (f *drainFixture) transactionID(t *testing.T, hash string) uuid.UUID {
	t.Helper()
	var row struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	if err := f.db.Raw(`SELECT id FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`,
		f.asset.BlockchainID, hash).Scan(&row).Error; err != nil || row.ID == uuid.Nil {
		t.Fatalf("the scanner stored no transaction %s (err %v)", hash, err)
	}
	return row.ID
}

func (f *drainFixture) payoutHash(t *testing.T, id uuid.UUID) string {
	t.Helper()
	return strings.ToLower(sweepScalarText(t, f.db, `SELECT tx_hash FROM withdrawals WHERE id = ?`, id))
}

func reportedAmounts(t *testing.T, f *drainFixture, transactionID uuid.UUID) []map[string]string {
	t.Helper()
	record, err := newExternalStore(t, f.db, f.asset.BlockchainID).GetTransaction(t.Context(), transactionID)
	if err != nil {
		t.Fatalf("getTransaction: %v", err)
	}
	amounts := []map[string]string{}
	for _, amount := range record.Amounts {
		amounts = append(amounts, map[string]string{
			"asset_id": amount.ChainAssetID.String(), "amount": amount.Amount.String(),
		})
	}
	return amounts
}
