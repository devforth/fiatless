package tronoutbound

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// R29-MONEY-11: a hold whose payout left the queue holds nothing, so the token's next payout asks the price at once
// instead of waiting out the hold's 10 minutes.
func TestAHoldWhosePayoutLeftTheQueueHoldsNothing(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	prices := pricedAt(210)
	token, node := f.usdtPayout(t, &prices)
	next := f.seedPayout(t, token.assetID, "7.5")
	f.runShipped(t, node, 1)
	if got, want := f.tokenHold(t, token.assetID), token.withdrawalID.String()+"/true"; got != want {
		t.Fatalf("premise: the token's hold is %s, want %s", got, want)
	}
	store, err := NewStore(f.db)
	if err != nil {
		t.Fatal(err)
	}
	// While its payout is claimed again, the hold still holds: one payout asks the price.
	mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`, token.withdrawalID)
	execution, err := store.Claim(context.Background(), "hold-test", f.networks(), time.Minute)
	if err != nil || execution.Lease.WithdrawalID != token.withdrawalID {
		t.Fatalf("premise: claimed %v, %v, want the payout that holds the token", execution, err)
	}
	if other, err := store.Claim(context.Background(), "hold-test-2", f.networks(), time.Minute); !errors.Is(err,
		ErrNoWork) {
		t.Fatalf("a second claim while the holding payout signs took %v, %v, want none", other, err)
	}
	// It leaves the queue: failed on its check, as a refused token fails it.
	if err := store.FailUnsignedClaim(context.Background(), execution.Lease, "signing_failed",
		"the holding payout fails"); err != nil {
		t.Fatal(err)
	}
	f.runShipped(t, node, 1)
	if got, want := f.text(t, payoutRow, next), "queued/0/-/"+outbound.FeeAboveLimitCode+"/0"; got != want {
		t.Fatalf("the token's next payout is %s, want it priced and waiting as %s", got, want)
	}
	if got, want := f.tokenHold(t, token.assetID), next.String()+"/true"; got != want {
		t.Fatalf("the token's hold is %s, want %s", got, want)
	}
}

// A payout dearer than a new holder's transfer waits alone: its check ends the token's hold, so the token's other
// payouts, which fit, go out instead of waiting the hold out.
func TestAPayoutDearerThanANewHoldersEndsItsTokensHold(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	prices := pricedAt(210)
	token, node := f.usdtPayout(t, &prices)
	destination := f.text(t, `SELECT destination_address FROM withdrawals WHERE id = ?`, token.withdrawalID)
	other := f.seedPayout(t, token.assetID, "7.5")
	f.shippedWorker(t, node, func(worker *Worker) {
		f.cycle(t, worker, 1)
		if got, want := f.tokenHold(t, token.assetID), token.withdrawalID.String()+"/true"; got != want {
			t.Fatalf("premise: the token's hold is %s, want %s", got, want)
		}
		// At 100 sun a new holder fits the 15 TRX default; this payout's own transfer does not.
		prices.EnergyPerUnit = 100
		node.energy = func(recipient string) Energy {
			if recipient == destination {
				return Energy{Used: 400_000}
			}
			return usdtIntoNewHolder
		}
		mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`,
			token.withdrawalID)
		f.cycle(t, worker, 1)
		if got, want := f.text(t, payoutRow, token.withdrawalID), "queued/0/-/"+outbound.FeeAboveLimitCode+"/0"; got !=
			want {
			t.Fatalf("the dear payout is %s, want %s", got, want)
		}
		if got := f.tokenHold(t, token.assetID); got != "-" {
			t.Fatalf("the token is still held (%s) after a new holder's transfer fit", got)
		}
		node.energy = usdtEnergy(destination)
		f.cycle(t, worker, 1)
		if got := f.text(t, `SELECT status FROM withdrawals WHERE id = ?`, other); got != "broadcast" {
			t.Fatalf("the token's other payout is %s, want broadcast", got)
		}
	})
}

// The console's held payout read (src/resources/withdrawals.ts HELD_SQL) runs as the console's role and names every queued
// payout of a held token, the ones the lane never wrote included.
func TestTheConsoleReadsAHeldTokensHoldForItsUnwrittenPayouts(t *testing.T) {
	t.Parallel()
	source, err := os.ReadFile(filepath.Join("..", "..", "..", "frontend", "admin-app", "src", "resources", "withdrawals.ts"))
	if err != nil {
		t.Fatal(err)
	}
	found := regexp.MustCompile("(?s)const HELD_SQL = `(.*?)`;").FindSubmatch(source)
	if found == nil {
		t.Fatal("resources/withdrawals.ts holds no HELD_SQL")
	}
	f := newAdoptionFixture(t)
	prices := pricedAt(210)
	token, node := f.usdtPayout(t, &prices)
	unwritten := f.seedPayout(t, token.assetID, "7.5")
	f.runShipped(t, node, 1)
	if got := f.text(t, payoutRow, unwritten); got != "queued/0/-/-/0" {
		t.Fatalf("premise: the held token's other payout is %s, want it unwritten", got)
	}
	ids := []string{token.withdrawalID.String(), unwritten.String(), f.withdrawalID.String()}
	held := func() []uuid.UUID {
		var marked []uuid.UUID
		testutil.WithPostgresRole(t, f.db, testutil.PostgresAdminRole, func(console *gorm.DB) {
			if err := console.Raw(string(found[1]), sqlfrag.TextArray(ids)).Scan(&marked).Error; err != nil {
				t.Fatalf("the console's held payout read as the console's role: %v", err)
			}
		})
		return marked
	}
	if got := held(); len(got) != 2 || !slices.Contains(got, token.withdrawalID) || !slices.Contains(got, unwritten) {
		t.Fatalf("the console names %v, want both payouts of the held token and not the TRX one", got)
	}
	mustExec(t, f.db, `UPDATE outbound_fee_limit_holds SET held_until = clock_timestamp() WHERE chain_asset_id = ?`,
		token.assetID)
	if got := held(); len(got) != 0 {
		t.Fatalf("the console names %v after the hold lapsed, want none", got)
	}

	// As the lane reads the hold: it holds while its payout signs, and nothing once that payout left the queue.
	mustExec(t, f.db, `UPDATE outbound_fee_limit_holds SET held_until = clock_timestamp() + interval '10 minutes'
		WHERE chain_asset_id = ?`, token.assetID)
	mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`, token.withdrawalID)
	store, err := NewStore(f.db)
	if err != nil {
		t.Fatal(err)
	}
	execution, err := store.Claim(context.Background(), "hold-test", f.networks(), time.Minute)
	if err != nil || execution.Lease.WithdrawalID != token.withdrawalID {
		t.Fatalf("premise: claimed %v, %v, want the payout that holds the token", execution, err)
	}
	if got := held(); len(got) != 1 || got[0] != unwritten {
		t.Fatalf("the console names %v while the hold's payout signs, want the unwritten one", got)
	}
	if err := store.FailUnsignedClaim(context.Background(), execution.Lease, "signing_failed",
		"the holding payout fails"); err != nil {
		t.Fatal(err)
	}
	if got := held(); len(got) != 0 {
		t.Fatalf("the console names %v once the hold's payout failed, want none: the lane claims them again", got)
	}
}
