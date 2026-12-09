package ops

import (
	"context"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

func (f *gapFixture) requested(t *testing.T) int64 {
	t.Helper()
	return f.count(t, `SELECT count(*) FROM deposit_wallet_requested_assets WHERE deposit_wallet_id = ? AND chain_asset_id = ?`,
		f.deposit, f.native)
}

// The fixture's wallet requested nothing: crediting its native gap requests the coin, as an accept would, so the
// native sweep that counts the credit also counts what later spends it there.
func TestACreditedGapRequestsItsAssetForTheAddress(t *testing.T) {
	f := seedDepositGap(t)
	if got := f.requested(t); got != 0 {
		t.Fatalf("premise: the wallet requests the coin %d times", got)
	}
	if _, credited, err := f.credit(t, f.request(t, f.incident, "3", "")); err != nil || !credited {
		t.Fatalf("credit: %v, %v", credited, err)
	}
	if got := f.requested(t); got != 1 {
		t.Fatalf("after the credit the wallet requests the coin %d times, want once", got)
	}
	if _, credited, err := f.credit(t, f.request(t, f.incident, "3", "")); err != nil || credited {
		t.Fatalf("a repeat: %v, %v; want the first credit back", credited, err)
	}
	if got := f.requested(t); got != 1 {
		t.Fatalf("after a repeat the wallet requests the coin %d times, want once", got)
	}
}

// An asset whose deposits are off cannot be requested: the gap is still credited, and nothing is requested.
func TestACreditOfAnAssetWhoseDepositsAreOffRequestsNothing(t *testing.T) {
	f := seedDepositGap(t)
	testutil.MustExec(t, f.db, `UPDATE chain_assets SET deposit_enabled = false WHERE id = ?`, f.native)
	if _, credited, err := f.credit(t, f.request(t, f.incident, "3", "")); err != nil || !credited {
		t.Fatalf("credit: %v, %v", credited, err)
	}
	if got := f.requested(t); got != 0 {
		t.Fatalf("the wallet requests a coin whose deposits are off %d times", got)
	}
}

// A write of the coin at the address is in flight (it holds the naming lock shared, as migration 105's trigger takes
// it): the credit waits for it before requesting, so a write after the credit names the wallet.
func TestACreditWaitsForAWriteOfItsAssetInFlightAtTheAddress(t *testing.T) {
	f := seedDepositGap(t)
	request := f.request(t, f.incident, "3", "")
	writer := f.db.Begin()
	defer writer.Rollback()
	testutil.MustExec(t, writer, `SELECT pg_advisory_xact_lock_shared(unrequested_arrival_naming_key(?, ?))`,
		f.deposit, f.native)
	type outcome struct {
		credited bool
		err      error
	}
	done := make(chan outcome, 1)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		defer writer.Rollback()
		go func() {
			_, credited, err := CreditDepositGap(context.Background(), runtime, request)
			done <- outcome{credited, err}
		}()
		for deadline := time.Now().Add(20 * time.Second); advisoryWaiters(t, f.db) == 0; time.Sleep(20 * time.Millisecond) {
			select {
			case early := <-done:
				t.Fatalf("the credit finished (%v, %v) without waiting for the write in flight", early.credited, early.err)
			default:
			}
			if time.Now().After(deadline) {
				t.Fatal("the credit neither waited nor finished")
			}
		}
		if err := writer.Commit().Error; err != nil {
			t.Fatal(err)
		}
		if result := <-done; result.err != nil || !result.credited {
			t.Fatalf("credit = %v, %v; want the gap credited after the write", result.credited, result.err)
		}
	})
	if got := f.requested(t); got != 1 {
		t.Fatalf("after the credit the wallet requests the coin %d times, want once", got)
	}
}
