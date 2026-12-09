package evmoutbound_test

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"reflect"
	"strings"
	"testing"
	"time"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// A scanner can reach a transaction already as deep as its network's policy, and the confirmation worker then
// confirms it on its next tick, before the lane's 30-second link task: BSC's scanner trails its node, Ethereum's is
// back from downtime. getTransaction says what the payout paid, before the link task and after it, while no
// transaction.* event names the payout's transaction, and a customer's payment in the same blocks is announced once.
func TestAPayoutConfirmedOnTheTickItIsIngestedReadsItsLinkedAmount(t *testing.T) {
	t.Parallel()
	for _, network := range []struct {
		name string
		// How many blocks the node's head moves past the sends before the scanner reads them: the count or more.
		depth int64
	}{
		{"BSC trailing its node", testutil.DrainRequired},
		{"Ethereum back from downtime", testutil.DrainRequired + 3},
	} {
		t.Run(network.name, func(t *testing.T) {
			f := newDrainFixture(t, time.Second, "FOR NO KEY UPDATE")
			ctx := context.Background()
			payouts := f.payoutWorker(t)
			payout := f.queuePayout(t, "0.05")
			source := &drainSource{world: f.world, blocks: map[int64][]chainevm.Observation{}}
			scanner := f.canonicalScannerOver(t, source)
			if err := payouts.ProcessNext(ctx); err != nil {
				t.Fatalf("send the payout: %v", err)
			}
			payment := f.payCustomer(t, *f.nativeWallet.Address, big.NewInt(70_000_000_000_000_000))
			sent := f.sentHashes()
			if len(sent) != 2 {
				t.Fatalf("premise: %d sends, want the payout and a payment:\n%s", len(sent), f.payoutReport(t, payout.ID))
			}
			f.confirmOnIngest(t, scanner, network.depth)
			f.assertConfirmedOnce(t, f.payoutHash(t, payout.ID), f.asset.NativeAssetID, "-0.05", 0)
			f.assertConfirmedOnce(t, payment, f.asset.NativeAssetID, "0.07", 1)
			// The link task, a backstop now: it settles what confirmed.
			f.settleAll(t, payouts)

			if !f.payoutConfirmed(t, payout.ID) {
				t.Fatalf("the backstop did not settle the payout:\n%s", f.payoutReport(t, payout.ID))
			}
			for _, hash := range sent {
				id := f.transactionID(t, hash)
				if hash != payment {
					// Our own wallet sent it, so it pays no customer: its payout.* events say what it did.
					f.assertNotAnnounced(t, id)
					if reported, want := reportedAmounts(t, f, id), []map[string]string{{
						"asset_id": f.asset.NativeAssetID.String(), "amount": "-0.05"}}; !reflect.DeepEqual(reported, want) {
						t.Fatalf("the payout's getTransaction amounts %v after the backstop, want %v", reported, want)
					}
					continue
				}
				events := f.confirmedEvents(t, id)
				if len(events) != 1 {
					t.Fatalf("the payment has %d transaction.confirmed events after the backstop, want 1", len(events))
				}
				if ends := testutil.MerchantEndStates(t, f.db, "chain_transaction", id.String()); !reflect.DeepEqual(
					ends, []string{"transaction.confirmed/confirmed"}) {
					t.Fatalf("the payment: a merchant ends at %v", ends)
				}
				credit := repositoriestest.CustomerWallet(t, f.db, *f.nativeWallet.WalletID, f.asset.NativeAssetID, "0.07")
				var named []repositoriestest.NamedCredit
				if err := json.Unmarshal(events[0].Credits, &named); err != nil ||
					!reflect.DeepEqual(named, []repositoriestest.NamedCredit{credit}) {
					t.Fatalf("the payment's transaction.confirmed credits %s (err %v), want %+v", events[0].Credits, err, credit)
				}
				repositoriestest.AssertTransactionWallets(t, f.db, id, credit)
			}
			if ends := testutil.MerchantEndStates(t, f.db, "withdrawal", payout.ID.String()); !reflect.DeepEqual(
				ends, []string{"payout.confirmed/confirmed"}) {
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
			if want := []string{"payout.queued", "payout.broadcast",
				"payout.confirming", "payout.confirmed"}; !reflect.DeepEqual(lifecycle, want) {
				t.Fatalf("the payout's events %v, want %v", lifecycle, want)
			}
		})
	}
}

// An ERC-20 call that succeeded and moved nothing fails the payout: from the confirming step on, getTransaction never
// says it paid, and no transaction.* event names it, delivered or not.
func TestATokenPayoutThatMovedNothingIsNotReadAsPaid(t *testing.T) {
	t.Parallel()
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
			var account models.LedgerAccount
			if err := f.db.Where("chain_asset_id = ?", f.asset.TokenAssetID).First(&account).Error; err != nil {
				t.Fatal(err)
			}
			testutil.CreditOutboundAccount(t, f.db, account, testutil.MustParseExactAmount("5"))
			now, one := time.Now().UTC(), testutil.MustParseExactAmount("1")
			payout := models.Withdrawal{
				ExternalID: testutil.NewExternalID(),
				ID:         uuid.New(), BlockchainID: f.asset.BlockchainID, ChainAssetID: f.asset.TokenAssetID,
				Amount:             one,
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
			f.confirmOnIngest(t, scanner, testutil.DrainRequired)
			id := f.transactionID(t, hash)
			for _, moment := range []string{"before its lane settles it", "once it settled"} {
				if moment == "once it settled" {
					f.settleAll(t, payouts)
					if got := sweepScalarText(t, f.db, `SELECT status || '/' || COALESCE(failure_code, '')
						FROM withdrawals WHERE id = ?`, payout.ID); got != settled {
						t.Fatalf("premise: the payout settled %s, want %s", got, settled)
					}
				}
				f.assertNotAnnounced(t, id)
				if reported := reportedAmounts(t, f, id); !reflect.DeepEqual(reported, want) {
					t.Fatalf("%s: getTransaction amounts %v, want %v", moment, reported, want)
				}
			}
		})
	}
}

// A payout whose send answer was lost confirms before its lane adopts it: getTransaction says what it paid once its
// lane adopts it, and no transaction.* event names it before or after.
func TestASendWhoseAnswerWasLostReadsAsPaidOnceItsLaneAdoptsIt(t *testing.T) {
	t.Parallel()
	f := newDrainFixture(t, time.Second, "FOR NO KEY UPDATE")
	ctx := context.Background()
	payouts := f.payoutWorker(t)
	payout := f.queuePayout(t, "0.05")
	scanner := f.canonicalScanner(t)
	f.world.lostAnswers = 1
	if err := payouts.ProcessNext(ctx); err != nil {
		t.Fatalf("send the payout: %v", err)
	}
	sent := f.sentHashes()
	if len(sent) != 1 {
		t.Fatalf("premise: %d sends, want one", len(sent))
	}
	status := func() string {
		return sweepScalarText(t, f.db, `SELECT status FROM withdrawals WHERE id = ?`, payout.ID)
	}
	if got := status(); got != "signing" {
		t.Fatalf("premise: the payout is %s after its send, want it awaiting reconciliation", got)
	}
	f.confirmOnIngest(t, scanner, testutil.DrainRequired)
	id := f.transactionID(t, sent[0])
	f.assertNotAnnounced(t, id)
	for range 4 {
		for _, step := range []func(context.Context) error{payouts.ReconcileNext, payouts.SettleNext} {
			if err := step(ctx); err != nil {
				t.Fatalf("the lane's backstops: %v", err)
			}
		}
		f.confirmAll(t)
	}
	if got := status(); got != "confirmed" {
		t.Fatalf("premise: the lane left the payout %s:\n%s", got, f.payoutReport(t, payout.ID))
	}
	if reported, want := reportedAmounts(t, f, id), []map[string]string{{
		"asset_id": f.asset.NativeAssetID.String(), "amount": "-0.05"}}; !reflect.DeepEqual(reported, want) {
		t.Fatalf("getTransaction amounts %v once the lane adopted the payout, want %v", reported, want)
	}
	f.assertNotAnnounced(t, id)
}

// No lane writes it, but a claim on a payout the install cannot see would announce nothing and come back every pass.
func TestAPayoutLinkedWhereTheInstallCannotSeeItIsNotClaimedLate(t *testing.T) {
	t.Parallel()
	f := newDrainFixture(t, time.Second, "FOR NO KEY UPDATE")
	ctx := context.Background()
	payouts := f.payoutWorker(t)
	payout := f.queuePayout(t, "0.05")
	scanner := f.canonicalScanner(t)
	f.world.lostAnswers = 1
	if err := payouts.ProcessNext(ctx); err != nil {
		t.Fatalf("send the payout: %v", err)
	}
	f.confirmOnIngest(t, scanner, testutil.DrainRequired)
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
	for _, table := range []string{"ledger_chain_transaction_roles"} {
		testutil.WithTriggersDisabled(t, f.db, table, func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `DELETE FROM `+table+` WHERE chain_transaction_id = ?`, id)
		})
	}
	f.confirmAll(t)
	if events := f.confirmedEvents(t, id); len(events) != 0 {
		t.Fatalf("transaction.confirmed %+v for a transaction the install cannot see", events)
	}
}

// A payout to one of the install's own customer addresses pays no customer, since the treasury sent it: no
// transaction.* event names it, adopted by its lane or not, and the customer address's credit posts at confirmation.
func TestAPayoutToACustomerAddressIsNoPayment(t *testing.T) {
	t.Parallel()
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
			f.confirmOnIngest(t, scanner, testutil.DrainRequired)
			id := f.transactionID(t, f.sentHashes()[0])
			if credits := f.scalar(t, `
				SELECT count(*) FROM ledger_postings AS posting
				  JOIN chain_effects AS effect ON effect.id = posting.chain_effect_id
				  JOIN chain_events AS event ON event.id = effect.event_id
				 WHERE event.chain_transaction_id = ? AND effect.wallet_id = ?`, id, *f.tokenWallet.WalletID); credits != 1 {
				t.Fatalf("the customer address's credit posted %d times at confirmation, want once", credits)
			}
			f.assertNotAnnounced(t, id)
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
			if reported := reportedAmounts(t, f, id); !reflect.DeepEqual(reported, want) {
				t.Fatalf("getTransaction amounts %v, want %v", reported, want)
			}
			f.assertNotAnnounced(t, id)
		})
	}
}

// An ERC-20 payout the chain leaves undecided, credited elsewhere (unclear) or skimmed in transit (short), reads as
// paid once its outcome is decided: by an operator's ruling, or as the short transfer settles beside its incident. No
// transaction.* event names it at any point.
func TestAnUndecidedPayoutReadsItsOutcomeOnceDecided(t *testing.T) {
	t.Parallel()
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
			elsewhere := testutil.EVMAddressTopic("0x" + strings.Repeat("7", 40))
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
			f.confirmOnIngest(t, scanner, testutil.DrainRequired)
			id := f.transactionID(t, hash)
			movement := sweepScalarText(t, f.db, `SELECT public.withdrawal_transfer_movement(?, ?)`, payout.ID, id)
			if movement != map[bool]string{false: "unclear", true: "short"}[variant.skim] {
				t.Fatalf("premise: the transfer's movement is %s", movement)
			}
			f.assertNotAnnounced(t, id)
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
			if reported := reportedAmounts(t, f, id); !reflect.DeepEqual(reported, want) {
				t.Fatalf("getTransaction amounts %v, want %v", reported, want)
			}
			f.assertNotAnnounced(t, id)
		})
	}
}

// A reorganisation reverts a payout's transaction, which pays no customer: no transaction.* event names it before the
// reorganisation, at its revert or once it confirms again, and getTransaction then says what it paid. Held until its
// lane adopts it, answered and settled, or reorganised out while only detected.
func TestAPayoutsTransactionStaysUnannouncedThroughAReorg(t *testing.T) {
	t.Parallel()
	for _, variant := range []struct {
		name                       string
		customer, answered, settle bool
		depth                      int64
		paid                       string
	}{
		{"held to a customer address, reorged before its lane adopts it", true, false, false, testutil.DrainRequired, "0"},
		{"answered to a customer address, reorged after it settled", true, true, true, testutil.DrainRequired, "0"},
		{"answered to an outside address, reorged after it settled", false, true, true, testutil.DrainRequired, "-0.05"},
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
			f.assertNotAnnounced(t, id)
			generation := `SELECT canonicality_generation FROM chain_transactions WHERE id = ?`
			before := f.scalar(t, generation, id)
			f.world.fork(tip)
			f.confirmOnIngest(t, scanner, 1)
			if after := f.scalar(t, generation, id); after <= before {
				t.Fatalf("premise: the fork left the payout's transaction at generation %d", after)
			}
			f.assertNotAnnounced(t, id)
			f.confirmOnIngest(t, scanner, testutil.DrainRequired)
			backstops()
			if !f.payoutConfirmed(t, payout.ID) {
				t.Fatalf("premise: the lane left the payout %s", f.payoutReport(t, payout.ID))
			}
			reported := reportedAmounts(t, f, id)
			if want := []map[string]string{{"asset_id": f.asset.NativeAssetID.String(), "amount": variant.paid}}; !reflect.DeepEqual(
				reported, want) {
				t.Fatalf("getTransaction amounts %v, want %v", reported, want)
			}
			f.assertNotAnnounced(t, id)
		})
	}
}

// A treasury payout of asset to destination; a token payout first gives the treasury tokens on chain and in the ledger.
func (f *drainFixture) queuePayoutTo(t *testing.T, asset uuid.UUID, amount, destination string) models.Withdrawal {
	t.Helper()
	if asset == f.asset.TokenAssetID {
		f.world.credit(1, sweepTreasuryAddress, true, big.NewInt(5_000_000))
		var account models.LedgerAccount
		if err := f.db.Where("chain_asset_id = ?", asset).First(&account).Error; err != nil {
			t.Fatal(err)
		}
		testutil.CreditOutboundAccount(t, f.db, account, testutil.MustParseExactAmount("5"))
	}
	now, exact := time.Now().UTC(), testutil.MustParseExactAmount(amount)
	payout := models.Withdrawal{
		ExternalID: testutil.NewExternalID(),
		ID:         uuid.New(), BlockchainID: f.asset.BlockchainID, ChainAssetID: asset,
		Amount:          exact,
		DestinationType: models.WithdrawalDestinationAddress, DestinationAddress: common.HexToAddress(destination).Hex(),
		FeePolicy: models.WithdrawalFeePolicyNormal, Status: models.WithdrawalStatusQueued,
		MaxAttempts: 10, NextAttemptAt: &now, RequestedBy: "drain-test",
	}
	if err := f.db.Omit(clause.Associations).Create(&payout).Error; err != nil {
		t.Fatalf("queue the payout: %v", err)
	}
	return payout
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
		for range 256 {
			err := processor.ProcessNext(context.Background(), f.asset.BlockchainID, chainevm.Stream)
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
	Credits    json.RawMessage `json:"credits"`
	Generation int64           `json:"generation"`
}

func (f *drainFixture) confirmedEvents(t *testing.T, transactionID uuid.UUID) []confirmedEvent {
	t.Helper()
	var payloads []string
	if err := f.db.Raw(`
		SELECT payload::text FROM outbox_events
		 WHERE aggregate_type = 'chain_transaction' AND aggregate_id = ? AND event_type = 'transaction.confirmed'
		 ORDER BY occurred_at, id`, transactionID.String()).Scan(&payloads).Error; err != nil {
		t.Fatal(err)
	}
	events := make([]confirmedEvent, 0, len(payloads))
	for _, payload := range payloads {
		var event confirmedEvent
		if err := json.Unmarshal([]byte(payload), &event); err != nil {
			t.Fatalf("decode transaction.confirmed %s: %v", payload, err)
		}
		events = append(events, event)
	}
	return events
}

// A transaction that pays no customer, as a payout's: no transaction.* event names it.
func (f *drainFixture) assertNotAnnounced(t *testing.T, transactionID uuid.UUID) {
	t.Helper()
	if told := f.scalar(t, `SELECT count(*) FROM outbox_events WHERE aggregate_type = 'chain_transaction'
		AND aggregate_id = ?`, transactionID.String()); told != 0 {
		t.Fatalf("transaction %s has %d transaction.* events, want none: it pays no customer", transactionID, told)
	}
}

// Confirmed on the worker's first visit, getTransaction reading one amount of one asset, with announced
// transaction.confirmed events.
func (f *drainFixture) assertConfirmedOnce(t *testing.T, hash string, asset uuid.UUID, amount string, announced int) {
	t.Helper()
	id := f.transactionID(t, hash)
	if state := sweepScalarText(t, f.db, `SELECT state FROM chain_transactions WHERE id = ?`, id); state != "confirmed" {
		t.Fatalf("premise: transaction %s is %s, want confirmed on the confirmation worker's first visit", hash, state)
	}
	if events := f.confirmedEvents(t, id); len(events) != announced {
		t.Fatalf("transaction %s sent %d transaction.confirmed events, want %d", hash, len(events), announced)
	}
	if reported, want := reportedAmounts(t, f, id), []map[string]string{{"asset_id": asset.String(), "amount": amount}}; !reflect.DeepEqual(reported, want) {
		t.Fatalf("transaction %s: getTransaction amounts %v, want %v", hash, reported, want)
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
	record, err := repositoriestest.NewExternalStore(t, f.db, f.asset.BlockchainID).GetTransaction(t.Context(), transactionID)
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
