package repositories_test

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"reflect"
	"strings"
	"testing"
	"time"

	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/confirmationworker"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"gorm.io/gorm"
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
		for {
			err := processor.ProcessNext(context.Background(), f.asset.BlockchainID, confirmationTestStream)
			if errors.Is(err, confirmationworker.ErrNoTransaction) {
				return
			}
			if err != nil {
				t.Fatalf("confirm: %v", err)
			}
		}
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
	Amounts []map[string]string `json:"amounts"`
	Wallets json.RawMessage     `json:"wallets"`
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
