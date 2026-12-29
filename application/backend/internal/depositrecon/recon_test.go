package depositrecon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A deposit the scanner never decoded (8 on chain, 5 in the ledger) is reported once two readings agree.
func TestADepositNoDecoderUnderstoodOpensAGapOnceTwoReadingsAgree(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 6)
	f.movement(t, 3, f.native, depositAddress, "5", true)
	f.movement(t, 3, f.token, depositAddress, "2.5", true)
	view := at(5, map[uuid.UUID]string{f.native: "8", f.token: "2.5"})

	f.mustRun(t, view)
	f.requireNoIncident(t, f.deposit, f.native)
	f.age(t, "2 minutes")
	f.mustRun(t, view)

	f.requireOpen(t, f.deposit, f.native, KindDepositGap, 5, "8", "5", "3")
	// The token was read too, and agrees.
	f.requireNoIncident(t, f.deposit, f.token)
	if view.readCalls != 2 || view.foreground {
		t.Fatalf("reader called %d times (foreground %v), want 2 behind the scanner", view.readCalls, view.foreground)
	}
}

// A reading at an older position than the last says nothing new: the pair keeps its order.
func TestAReadingOlderThanTheLastIsDropped(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 9)
	f.movement(t, 2, f.native, depositAddress, "5", true)

	f.mustRun(t, at(8, map[uuid.UUID]string{f.native: "8"}))
	f.age(t, "2 minutes")
	f.mustRun(t, at(6, map[uuid.UUID]string{f.native: "5"}))
	var position int64
	var balance string
	if err := f.db.Raw(`
		SELECT to_position, trim_scale(balance)::text FROM deposit_balance_readings
		 WHERE deposit_wallet_id = ? AND chain_asset_id = ?`, f.deposit, f.native).Row().Scan(&position, &balance); err != nil {
		t.Fatal(err)
	}
	if position != 8 || balance != "8" {
		t.Fatalf("the reading is %s at %d, want the newer 8 at 8 kept", balance, position)
	}
}

func TestReadingsThatDisagreeOpenNothingUntilAPairAgrees(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 6)
	f.movement(t, 3, f.native, depositAddress, "5", true)

	f.mustRun(t, at(5, map[uuid.UUID]string{f.native: "8", f.token: "0"}))
	f.age(t, "2 minutes")
	f.mustRun(t, at(5, map[uuid.UUID]string{f.native: "9", f.token: "0"}))
	f.requireNoIncident(t, f.deposit, f.native)

	// The later reading waits for a partner that agrees with it.
	f.age(t, "2 minutes")
	f.mustRun(t, at(6, map[uuid.UUID]string{f.native: "9", f.token: "0"}))
	f.requireOpen(t, f.deposit, f.native, KindDepositGap, 6, "9", "5", "4")
}

func TestAPairTheScannerHasNotPassedWaits(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 4)
	f.movement(t, 3, f.native, depositAddress, "5", true)
	// A window past the scanner, as a Tron or Bitcoin read gives.
	ahead := &chain{from: 3, to: 9, balances: map[uuid.UUID]string{f.native: "8"}}

	f.mustRun(t, ahead)
	f.age(t, "2 minutes")
	f.mustRun(t, ahead)
	f.requireNoIncident(t, f.deposit, f.native)

	f.scanThrough(t, 9)
	f.mustRun(t, ahead)
	f.requireOpen(t, f.deposit, f.native, KindDepositGap, 9, "8", "5", "3")
}

// A window cannot say whether its reads came before or after a movement inside it: 5 read twice beside a decoded 3
// is no evidence the ledger's 8 is too much.
func TestAMovementInsideTheWindowBreaksThePair(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 12)
	f.movement(t, 2, f.native, depositAddress, "5", true)
	f.movement(t, 6, f.native, depositAddress, "3", true)
	stale := &chain{from: 4, to: 10, balances: map[uuid.UUID]string{f.native: "5"}}

	f.mustRun(t, stale)
	f.age(t, "2 minutes")
	f.mustRun(t, stale)
	f.requireNoIncident(t, f.deposit, f.native)
}

// The ledger counts a movement once it confirms, whether a history walk observed it, the live scanner wrote it, or
// it arrived late on a transaction already confirmed.
func TestAnUnconfirmedMovementAtOrBelowThePositionWaits(t *testing.T) {
	for _, shape := range []string{"walked", "live", "late"} {
		f := seed(t)
		f.scanThrough(t, 6)
		f.movement(t, 2, f.native, depositAddress, "5", true)
		pending := f.movement(t, 3, f.native, depositAddress, "3", shape == "late")
		switch shape {
		case "live":
			f.live(t, pending)
		case "late":
			testutil.MustExec(t, f.db, `
				UPDATE chain_events SET status = 'observed', finality = 'provisional' WHERE chain_transaction_id = ?`,
				pending)
		}
		view := at(5, map[uuid.UUID]string{f.native: "8"})

		f.mustRun(t, view)
		f.age(t, "2 minutes")
		f.mustRun(t, view)
		f.requireNoIncident(t, f.deposit, f.native)

		f.confirm(t, pending)
		f.mustRun(t, view)
		f.requireNoIncident(t, f.deposit, f.native)
		if !f.compared(t, f.deposit, f.native) {
			t.Fatalf("%s: the pair was not compared once the movement confirmed", shape)
		}
	}
}

// The ledger is read at the reading's block: a deposit decoded past it is no part of what the chain held there.
func TestTheLedgerIsReadAtTheReadingsBlock(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 9)
	f.movement(t, 2, f.native, depositAddress, "5", true)
	f.movement(t, 8, f.native, depositAddress, "3", true)
	view := at(5, map[uuid.UUID]string{f.native: "5"})

	f.mustRun(t, view)
	f.age(t, "2 minutes")
	f.mustRun(t, view)
	f.requireNoIncident(t, f.deposit, f.native)
	if !f.compared(t, f.deposit, f.native) {
		t.Fatal("the pair was not compared")
	}
}

// A movement past the block a wallet was read at, recorded before the reading, as the EVM scanner records blocks past
// the finalized one it is read at: the wallet is read again 15 minutes on, not a day.
func TestAMovementPastTheReadingsBlockMakesTheWalletDueSooner(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 9)
	f.movement(t, 2, f.native, depositAddress, "5", true)
	f.movement(t, 8, f.native, depositAddress, "1", true)
	f.age(t, "1 hour")
	reads := func() []uuid.UUID {
		t.Helper()
		view := at(5, map[uuid.UUID]string{f.native: "5"})
		f.mustRun(t, view)
		return view.reads
	}
	reads()
	f.age(t, "2 minutes")
	reads()
	if !f.compared(t, f.deposit, f.native) {
		t.Fatal("the pair was not compared")
	}
	if got := reads(); len(got) != 0 {
		t.Fatalf("read %v right after the comparison", got)
	}
	f.age(t, "16 minutes")
	if got := reads(); !slices.Equal(got, []uuid.UUID{f.deposit}) {
		t.Fatalf("a wallet with a movement past its reading's block was not read again 16 minutes on: %v", got)
	}
}

// A history walk adds movements below positions already read: a wallet walked again is compared only once complete.
func TestAWalletWhoseHistoryIsWalkedAgainWaits(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 4)
	f.movement(t, 2, f.native, depositAddress, "5", true)
	// A pair the scanner has not passed yet, read while the history was complete.
	view := &chain{from: 3, to: 9, balances: map[uuid.UUID]string{f.native: "8"}}
	f.mustRun(t, view)
	f.age(t, "2 minutes")
	f.mustRun(t, view)
	testutil.MustExec(t, f.db, `
		UPDATE deposit_wallets SET history_sync_status = 'running', history_sync_completed_at = NULL WHERE id = ?`,
		f.deposit)
	f.scanThrough(t, 9)
	f.mustRun(t, view)
	f.requireNoIncident(t, f.deposit, f.native)
	if f.compared(t, f.deposit, f.native) {
		t.Fatal("a pair was compared while its wallet's history was being walked")
	}

	f.movement(t, 3, f.native, depositAddress, "3", true)
	testutil.MustExec(t, f.db, `
		UPDATE deposit_wallets SET history_sync_status = 'completed', history_sync_completed_at = now() WHERE id = ?`,
		f.deposit)
	f.mustRun(t, view)
	f.requireNoIncident(t, f.deposit, f.native)
	if !f.compared(t, f.deposit, f.native) {
		t.Fatal("the pair was not compared once the walk completed")
	}
}

func TestAReadingOffTheCanonicalChainBreaksThePair(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 6)
	f.movement(t, 2, f.native, depositAddress, "5", true)
	orphaned := &chain{from: 5, to: 5, hash: "0x" + "ab", balances: map[uuid.UUID]string{f.native: "8"}}

	f.mustRun(t, orphaned)
	f.age(t, "2 minutes")
	f.mustRun(t, orphaned)
	f.requireNoIncident(t, f.deposit, f.native)
}

func TestTheLedgerAboveTheChainIsItsOwnIncident(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 6)
	f.movement(t, 2, f.native, depositAddress, "5", true)
	view := at(5, map[uuid.UUID]string{f.native: "2"})

	f.mustRun(t, view)
	f.age(t, "2 minutes")
	f.mustRun(t, view)
	f.requireOpen(t, f.deposit, f.native, KindLedgerAboveChain, 5, "2", "5", "-3")
}

// An effect that names no wallet is on chain and in no ledger, as a dismissed payment is: 5 received so is a gap of 5.
func TestAPaymentNamingNoWalletIsADepositGap(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 6)
	f.movement(t, 2, f.native, depositAddress, "5", true)
	f.movement(t, 3, f.native, depositAddress, "2", true)
	testutil.WithTriggersDisabled(t, f.db, "chain_effects", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE chain_effects SET wallet_id = NULL WHERE amount = 5`)
	})
	view := at(5, map[uuid.UUID]string{f.native: "7"})

	f.mustRun(t, view)
	f.age(t, "2 minutes")
	f.mustRun(t, view)
	gap := f.requireOpen(t, f.deposit, f.native, KindDepositGap, 5, "7", "2", "5")
	// The credit door reads the ledger the comparison read.
	var now struct {
		Ledger string `gorm:"column:ledger"`
	}
	if err := f.db.Raw(`SELECT trim_scale(at_gap.ledger::numeric)::text AS ledger FROM (`+LedgerAtGapSQL+`) AS at_gap`,
		gap.ID).Scan(&now).Error; err != nil || now.Ledger != "2" {
		t.Fatalf("the credit door reads a ledger of %q (%v), want the comparison's 2", now.Ledger, err)
	}
}

// One incident per wallet and asset while open: it follows the gap, resolves when the two agree, gives way to the
// other kind, and the alarm resolves too.
func TestAnIncidentFollowsTheGapAndResolvesWhenTheChainAgrees(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 15)
	f.movement(t, 2, f.native, depositAddress, "5", true)
	cycle := func(position int64, balance string) {
		t.Helper()
		f.age(t, "2 minutes")
		f.mustRun(t, at(position, map[uuid.UUID]string{f.native: balance}))
	}
	cycle(4, "8")
	cycle(5, "8")
	first := f.requireOpen(t, f.deposit, f.native, KindDepositGap, 5, "8", "5", "3")
	// A day later another undecoded deposit sits beside the first.
	f.age(t, "25 hours")
	cycle(6, "10")
	cycle(7, "10")
	if again := f.requireOpen(t, f.deposit, f.native, KindDepositGap, 7, "10", "5", "5"); again.ID != first.ID {
		t.Fatalf("the gap moved to incident %s, want %s followed", again.ID, first.ID)
	}
	// A history walk records the 5 no decoder had: the two agree, and the gap resolves by itself.
	f.movement(t, 3, f.native, depositAddress, "5", true)
	f.age(t, "25 hours")
	cycle(8, "10")
	if rows := f.incidents(t, f.deposit, f.native); len(rows) != 1 || rows[0].Status != "resolved" {
		t.Fatalf("incidents = %+v, want the gap resolved once the ledger caught up", rows)
	}
	f.age(t, "25 hours")
	cycle(9, "12")
	cycle(10, "12")
	second := f.requireOpen(t, f.deposit, f.native, KindDepositGap, 10, "12", "10", "2")
	if second.ID == first.ID {
		t.Fatal("a resolved incident reopened")
	}
	// The ledger then counts more than the chain holds: the gap gives way to the alarm.
	f.age(t, "25 hours")
	cycle(11, "9")
	cycle(12, "9")
	above := f.requireOpen(t, f.deposit, f.native, KindLedgerAboveChain, 12, "9", "10", "-1")
	f.age(t, "25 hours")
	cycle(13, "10")
	cycle(14, "10")
	rows := f.incidents(t, f.deposit, f.native)
	if len(rows) != 3 || rows[0].ID != first.ID || rows[1].ID != second.ID || rows[2].ID != above.ID ||
		rows[0].Status != "resolved" || rows[1].Status != "resolved" || rows[2].Status != "resolved" {
		t.Fatalf("incidents = %+v, want both gaps and the alarm resolved", rows)
	}
}

// A wallet is due when never read, a cycle after a reading that waits for its partner, 15 minutes after one the chain
// moved at since, and a day after any other. A wallet still walking its history is not read.
func TestWalletsAreReadOnTheirScheduleAndNeverWhileTheirHistoryIsIncomplete(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 9)
	f.movement(t, 2, f.native, depositAddress, "5", true)
	pending := f.addDepositWallet(t, "0x1111111111111111111111111111111111111111", "running")
	reads := func(position int64, balance string) []uuid.UUID {
		t.Helper()
		view := at(position, map[uuid.UUID]string{f.native: balance})
		f.mustRun(t, view)
		return view.reads
	}

	if got := reads(5, "5"); !slices.Equal(got, []uuid.UUID{f.deposit}) {
		t.Fatalf("first cycle read %v, want only the wallet whose history is complete", got)
	}
	if got := reads(5, "5"); len(got) != 0 {
		t.Fatalf("the partner was read %v within a cycle of the first reading", got)
	}
	f.age(t, "2 minutes")
	if got := reads(5, "5"); !slices.Equal(got, []uuid.UUID{f.deposit}) {
		t.Fatalf("partner cycle read %v", got)
	}
	f.requireNoIncident(t, f.deposit, f.native)

	f.age(t, "20 minutes")
	if got := reads(5, "5"); len(got) != 0 {
		t.Fatalf("a compared wallet nothing moved at was read again: %v", got)
	}
	if err := f.runReader(t, func(context.Context, []Wallet) ([]Reading, error) {
		return nil, errors.New("the node was asked")
	}); err != nil {
		t.Fatalf("a turn with no wallet due: %v", err)
	}
	f.movement(t, 7, f.native, depositAddress, "1", true)
	if got := reads(7, "6"); !slices.Equal(got, []uuid.UUID{f.deposit}) {
		t.Fatalf("a wallet that moved since its reading was not read again: %v", got)
	}
	f.age(t, "2 minutes")
	reads(7, "6")
	f.requireNoIncident(t, f.deposit, f.native)

	f.movement(t, 8, f.native, depositAddress, "1", true)
	if got := reads(8, "7"); len(got) != 0 {
		t.Fatalf("a moved wallet was read again %v within 15 minutes of its reading", got)
	}
	f.age(t, "16 minutes")
	if got := reads(8, "7"); !slices.Equal(got, []uuid.UUID{f.deposit}) {
		t.Fatalf("a moved wallet was not read 16 minutes after its reading: %v", got)
	}
	f.age(t, "2 minutes")
	reads(8, "7")

	f.age(t, "23 hours")
	if got := reads(8, "7"); len(got) != 0 {
		t.Fatalf("read %v before the day was out", got)
	}
	f.age(t, "2 hours")
	if got := reads(8, "7"); !slices.Equal(got, []uuid.UUID{f.deposit}) {
		t.Fatalf("a wallet was not read again after a day: %v", got)
	}
	f.requireNoIncident(t, f.deposit, f.native)
	if got := reads(8, "7"); slices.Contains(got, pending) {
		t.Fatal("the wallet still walking its history was read")
	}
}

// A wallet the node refuses waits 15 minutes before its retry, and the others are read and compared meanwhile.
func TestAWalletTheNodeRefusesHoldsBackNoOther(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 6)
	other := f.addDepositWallet(t, "0x2222222222222222222222222222222222222222", "completed")
	view := at(5, map[uuid.UUID]string{f.native: "1"})
	view.failFor = map[uuid.UUID]bool{f.deposit: true}

	if err := f.run(t, view); err == nil {
		t.Fatal("the refused read was not reported")
	}
	f.age(t, "2 minutes")
	f.mustRun(t, view)
	f.requireOpen(t, other, f.native, KindDepositGap, 5, "1", "0", "1")
	var read int64
	if err := f.db.Raw(`SELECT count(*) FROM deposit_balance_readings WHERE deposit_wallet_id = ?`, f.deposit).
		Row().Scan(&read); err != nil || read != 0 {
		t.Fatalf("the refused wallet has %d readings (%v), want none", read, err)
	}
	if got := count(view.reads, f.deposit); got != 1 {
		t.Fatalf("the refused wallet was read %d times within 15 minutes of the refusal, want once", got)
	}
	f.age(t, "14 minutes")
	if err := f.run(t, view); err == nil || count(view.reads, f.deposit) != 2 {
		t.Fatalf("the refused wallet was not retried 16 minutes after the refusal: %v, reads %v", err, view.reads)
	}
}

// A refused wallet takes only the reads every other due wallet leaves: with the cycle's budget (twelve wallets
// here) one short, the refused one waits even when it has been due the longest.
func TestARefusedWalletIsRetriedOnlyBehindEveryOtherDueWallet(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 6)
	refused := f.addDepositWalletWithID(t, uuid.MustParse("00000000-0000-4000-8000-000000000001"),
		"0x1111111111111111111111111111111111111111", "completed")
	for i := range 11 {
		f.addDepositWallet(t, fmt.Sprintf("0x%040x", 0x3000+i), "completed")
	}
	view := at(5, nil)
	view.failFor = map[uuid.UUID]bool{refused: true}
	cycle := func() []uuid.UUID {
		t.Helper()
		before := len(view.reads)
		_ = f.run(t, view)
		return view.reads[before:]
	}
	// Thirteen wallets: twelve are read, the refused one first by its id; then the one left over and the partners.
	if got := cycle(); len(got) != 12 || got[0] != refused {
		t.Fatalf("first cycle read %v, want twelve with the refused wallet first", got)
	}
	f.age(t, "2 minutes")
	cycle()
	f.age(t, "2 minutes")
	cycle()
	// Two days on, the refused wallet has been due the longest, and the twelve others are due their daily read.
	f.age(t, "2 days")
	if got := cycle(); len(got) != 12 || slices.Contains(got, refused) {
		t.Fatalf("with the budget one short the cycle read %v, want the twelve others and not the refused wallet", got)
	}
	f.age(t, "2 minutes")
	if got := cycle(); !slices.Equal(got, []uuid.UUID{refused}) {
		t.Fatalf("with room in the budget the cycle read %v, want the refused wallet retried", got)
	}
}

func count(ids []uuid.UUID, id uuid.UUID) (n int) {
	for _, each := range ids {
		if each == id {
			n++
		}
	}
	return n
}

// A count policy confirms a deposit some blocks past its own: the pair waits until the scanner holds it that deep.
func TestAPairWaitsUntilThePolicyConfirmsItsBlock(t *testing.T) {
	f := seedConfirming(t, 3)
	f.scanThrough(t, 6)
	f.movement(t, 2, f.native, depositAddress, "5", true)
	view := at(5, map[uuid.UUID]string{f.native: "8"})

	f.mustRun(t, view)
	f.age(t, "2 minutes")
	f.mustRun(t, view)
	f.requireNoIncident(t, f.deposit, f.native)

	f.scanThrough(t, 7)
	f.mustRun(t, view)
	f.requireOpen(t, f.deposit, f.native, KindDepositGap, 5, "8", "5", "3")
}

// A history walk records a movement below the block a wallet was read at, after the reading: it is read again soon.
func TestAMovementRecordedSinceTheReadingIsReadAgainSoon(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 9)
	f.movement(t, 2, f.native, depositAddress, "5", true)
	reads := func(balance string) []uuid.UUID {
		t.Helper()
		view := at(8, map[uuid.UUID]string{f.native: balance})
		f.mustRun(t, view)
		return view.reads
	}
	reads("5")
	f.age(t, "2 minutes")
	reads("5")
	f.age(t, "20 minutes")
	if got := reads("5"); len(got) != 0 {
		t.Fatalf("a compared wallet nothing moved at was read again: %v", got)
	}

	f.movement(t, 3, f.native, depositAddress, "1", true)
	if got := reads("6"); !slices.Equal(got, []uuid.UUID{f.deposit}) {
		t.Fatalf("a wallet with a movement recorded since its reading was not read again: %v", got)
	}
}

// A pair still waiting after a day is read again: a movement that never confirms cannot hold the wallet for long.
func TestAPairStillWaitingAfterADayIsReadAgain(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 6)
	f.movement(t, 2, f.native, depositAddress, "5", true)
	f.movement(t, 3, f.native, depositAddress, "3", false)
	f.movement(t, 3, f.token, depositAddress, "1", false)
	view := at(5, map[uuid.UUID]string{f.native: "8", f.token: "1"})
	f.mustRun(t, view)
	f.age(t, "2 minutes")
	f.mustRun(t, view)

	f.age(t, "23 hours")
	if f.mustRun(t, view); len(view.reads) != 2 {
		t.Fatalf("a waiting pair was read again within the day: %v", view.reads)
	}
	f.age(t, "2 hours")
	if f.mustRun(t, view); len(view.reads) != 3 {
		t.Fatalf("a pair waiting a day was not read again: %v", view.reads)
	}
}

// Every active asset of the network is read at every address, one with its deposits off too; a token no longer active
// is not.
func TestEveryActiveAssetIsReadAtEveryAddress(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 6)
	off := f.addToken(t, "active")
	testutil.MustExec(t, f.db, `UPDATE chain_assets SET deposit_enabled = false WHERE id = ?`, off)
	quarantined := f.addToken(t, "quarantined")
	view := at(5, nil)
	f.mustRun(t, view)
	want := []uuid.UUID{f.token, off}
	slices.SortFunc(want, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	if want = append([]uuid.UUID{f.native}, want...); !slices.Equal(view.assets, want) {
		t.Fatalf("read assets %v, want the native, %s and %s (deposits off); not %s (quarantined)", view.assets,
			f.token, off, quarantined)
	}
}

// A reader that read nothing this cycle, as an EVM reader does while its scanner catches up, charges no wallet with
// a failure: alone it is a wait, and a reason wrapped around it is reported.
func TestAReaderThatReadNothingChargesNoWallet(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 6)
	for _, readErr := range []error{ErrNotRead, fmt.Errorf("%w: the node is down", ErrNotRead)} {
		err := f.runReader(t, func(context.Context, []Wallet) ([]Reading, error) { return nil, readErr })
		if reported := readErr != ErrNotRead; (err != nil) != reported || (reported && !errors.Is(err, ErrNotRead)) {
			t.Fatalf("a reader answering %v made the cycle return %v", readErr, err)
		}
		var failing int64
		if err := f.db.Raw(`SELECT count(*) FROM deposit_balance_read_failures WHERE failed_at IS NOT NULL`).
			Row().Scan(&failing); err != nil || failing != 0 {
			t.Fatalf("%d wallets charged with a failed read (%v) after %v, want none", failing, err, readErr)
		}
	}
	view := at(5, nil)
	if f.mustRun(t, view); !slices.Equal(view.reads, []uuid.UUID{f.deposit}) {
		t.Fatalf("the next cycle read %v, want the wallet nothing read at once", view.reads)
	}
}

// A wallet the reader's run never reached stays due and uncharged, and the cycle is clean: the next one reads it
// first. A failure beside it is still reported.
func TestAWalletTheRunNeverReachedStaysDueUncharged(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 6)
	f.addDepositWallet(t, "0x2222222222222222222222222222222222222222", "completed")
	view := at(5, nil)
	var reached, unreached uuid.UUID
	err := f.runReader(t, func(ctx context.Context, wallets []Wallet) ([]Reading, error) {
		reached, unreached = wallets[0].DepositWalletID, wallets[1].DepositWalletID
		readings, err := view.read(ctx, wallets[:1])
		return readings, &NotReached{Wallets: []uuid.UUID{unreached}, Err: err}
	})
	if err != nil {
		t.Fatalf("a cycle that kept what it read returned %v, want it clean", err)
	}
	var recorded []uuid.UUID
	if err := f.db.Raw(`SELECT DISTINCT deposit_wallet_id FROM deposit_balance_readings`).Scan(&recorded).Error; err != nil ||
		!slices.Equal(recorded, []uuid.UUID{reached}) {
		t.Fatalf("readings recorded for %v (%v), want the wallet read", recorded, err)
	}
	var charged int64
	if err := f.db.Raw(`SELECT count(*) FROM deposit_balance_read_failures WHERE failed_at IS NOT NULL`).
		Row().Scan(&charged); err != nil || charged != 0 {
		t.Fatalf("%d wallets charged with a failed read (%v), want none", charged, err)
	}
	next := at(5, nil)
	if f.mustRun(t, next); !slices.Equal(next.reads, []uuid.UUID{unreached}) {
		t.Fatalf("the next cycle read %v, want the wallet not reached", next.reads)
	}

	refused := errors.New("the node refused a wallet")
	f.age(t, "2 minutes")
	if err := f.runReader(t, func(context.Context, []Wallet) ([]Reading, error) {
		return nil, &NotReached{Wallets: []uuid.UUID{reached}, Err: refused}
	}); !errors.Is(err, refused) {
		t.Fatalf("a cut cycle beside a failure returned %v, want the failure", err)
	}
}

// A reading that is no balance is dropped and named, its wallet counts as unread, and the others are recorded.
func TestAnInvalidReadingIsDroppedAndItsWalletCountsAsUnread(t *testing.T) {
	negative, err := ledger.ParseExactAmount("-1")
	if err != nil {
		t.Fatal(err)
	}
	for name, bad := range map[string]Reading{
		"a negative balance": {From: 5, To: 5, Balance: negative},
		"a window backwards": {From: 6, To: 5},
		"a negative block":   {From: -1, To: 5},
	} {
		f := seed(t)
		f.scanThrough(t, 6)
		other := f.addDepositWallet(t, "0x2222222222222222222222222222222222222222", "completed")
		view := at(5, nil)
		err := f.runReader(t, func(ctx context.Context, wallets []Wallet) ([]Reading, error) {
			readings, err := view.read(ctx, wallets)
			for i := range readings {
				if readings[i].DepositWalletID == f.deposit && readings[i].ChainAssetID == f.native {
					readings[i].From, readings[i].To, readings[i].Balance = bad.From, bad.To, bad.Balance
				}
			}
			return readings, err
		})
		if err == nil || !strings.Contains(err.Error(), "an invalid reading of wallet "+f.deposit.String()) {
			t.Fatalf("%s: the cycle returned %v, want the invalid reading named", name, err)
		}
		var recorded []string
		if err := f.db.Raw(`SELECT deposit_wallet_id::text || '/' || chain_asset_id::text FROM deposit_balance_readings`).
			Scan(&recorded).Error; err != nil || len(recorded) != 3 ||
			slices.Contains(recorded, f.deposit.String()+"/"+f.native.String()) ||
			!slices.Contains(recorded, other.String()+"/"+f.native.String()) {
			t.Fatalf("%s: recorded readings %v (%v), want every one but the invalid", name, recorded, err)
		}
		var failing []uuid.UUID
		if err := f.db.Raw(`SELECT deposit_wallet_id FROM deposit_balance_read_failures WHERE failed_at IS NOT NULL`).
			Scan(&failing).Error; err != nil || !slices.Equal(failing, []uuid.UUID{f.deposit}) {
			t.Fatalf("%s: wallets charged with a failed read %v (%v), want the one read wrong", name, failing, err)
		}
	}
}

// Readings only move forward: one a node placed far past the scanner would hold the wallet's comparison there. It is
// refused by name, and the next honest one applies.
func TestAReadingFarPastTheScannerIsRefusedAndTheNextHonestOneApplies(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 6)
	ahead, honest := at(1006, map[uuid.UUID]string{f.native: "8"}), at(5, map[uuid.UUID]string{f.native: "8"})
	leading := func(c *chain, lead int64) Reader {
		return func(ctx context.Context, wallets []Wallet) ([]Reading, error) {
			readings, err := c.read(ctx, wallets)
			for i := range readings {
				readings[i].MaxLead = lead
			}
			return readings, err
		}
	}
	if err := f.runReader(t, leading(ahead, 20)); !errors.Is(err, ErrReadingAheadOfScanner) ||
		!strings.Contains(err.Error(), "read at 1006, the scanner's last is 6") {
		t.Fatalf("a reading 1,000 past the scanner = %v, want it refused by name", err)
	}
	f.age(t, "16 minutes")
	if err := f.runReader(t, leading(honest, 20)); err != nil {
		t.Fatalf("the honest reading: %v", err)
	}
	var position string
	if err := f.db.Raw(`SELECT string_agg(to_position::text, ',') FROM deposit_balance_readings
		WHERE deposit_wallet_id = ? AND chain_asset_id = ?`, f.deposit, f.native).Row().Scan(&position); err != nil {
		t.Fatal(err)
	}
	if position != "5" {
		t.Fatalf("the wallet's reading stands at %s, want the honest 5", position)
	}
	// Within the lead, or from a reader that bounds none, a reading past the scanner is a reading.
	f.age(t, "16 minutes")
	if err := f.runReader(t, leading(at(26, map[uuid.UUID]string{f.native: "8"}), 20)); err != nil {
		t.Fatalf("a reading at the lead's edge: %v", err)
	}
}

// A reading already stored past its reader's bound, which no chain reached, is replaced by the next honest one, and the
// pair starts anew, whatever balance it held; one within the bound is not, and neither is any from a reader that bounds none.
func TestAStoredReadingFarPastTheScannerGivesWayToAnHonestOne(t *testing.T) {
	const lead = 20
	for name, testCase := range map[string]struct {
		stored, lead int64
		want         string
	}{
		"past the bound": {6 + lead + 1, lead, "5/8/-"},
		"at the bound":   {6 + lead, lead, "26/8/7"},
		"no bound":       {1 << 40, 0, "1099511627776/8/7"},
	} {
		t.Run(name, func(t *testing.T) {
			f := seed(t)
			f.scanThrough(t, 6)
			testutil.MustExec(t, f.db, `
				INSERT INTO deposit_balance_readings (deposit_wallet_id, chain_asset_id, blockchain_id, from_position,
				       to_position, balance, earlier_from_position, earlier_to_position, earlier_balance, read_at)
				VALUES (?, ?, ?, 0, ?, 8, 0, 7, 8, now() - interval '25 hours')`, f.deposit, f.native, f.network,
				testCase.stored)
			honest := at(5, map[uuid.UUID]string{f.native: "8"})
			err := f.runReader(t, func(ctx context.Context, wallets []Wallet) ([]Reading, error) {
				readings, err := honest.read(ctx, wallets)
				for i := range readings {
					readings[i].MaxLead = testCase.lead
				}
				return readings, err
			})
			if err != nil {
				t.Fatal(err)
			}
			var stands string
			if err := f.db.Raw(`
				SELECT to_position || '/' || trim_scale(balance) || '/' || COALESCE(earlier_to_position::text, '-')
				  FROM deposit_balance_readings WHERE deposit_wallet_id = ? AND chain_asset_id = ?`,
				f.deposit, f.native).Row().Scan(&stands); err != nil {
				t.Fatal(err)
			}
			if stands != testCase.want {
				t.Fatalf("the reading stands at %s, want %s", stands, testCase.want)
			}
		})
	}
}

// The comparison takes the wallet's lock before it reads the ledger: a credit the door holds uncommitted is compared
// once it commits, never left out.
func TestAComparisonWaitsForALedgerChangeHeldUnderTheWalletLock(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 6)
	f.movement(t, 2, f.native, depositAddress, "5", true)
	view := at(5, map[uuid.UUID]string{f.native: "8"})
	f.mustRun(t, view)
	f.age(t, "2 minutes")

	held := f.db.Begin()
	defer held.Rollback()
	if err := LockWallet(held, f.deposit); err != nil {
		t.Fatal(err)
	}
	f.movementIn(t, held, 3, f.native, depositAddress, "3", true)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		// Released before the role is reset, which waits for the comparison's connection.
		defer held.Rollback()
		done := make(chan error, 1)
		go func() { done <- Run(context.Background(), runtime, f.network, view.read) }()
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			var waiting int64
			// pg_locks shows another role's wait; pg_stat_activity hides it from the schema owner.
			if err := f.db.Raw(`
				SELECT count(*) FROM pg_locks
				 WHERE locktype = 'advisory' AND NOT granted
				   AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).
				Row().Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			if waiting > 0 {
				break
			}
			select {
			case err := <-done:
				t.Fatalf("the comparison did not wait for the wallet's lock: %v", err)
			default:
			}
			if time.Now().After(deadline) {
				t.Fatal("the comparison never reached the wallet's lock")
			}
		}
		if err := held.Commit().Error; err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatalf("reconcile: %v", err)
		}
	})
	f.requireNoIncident(t, f.deposit, f.native)
	if !f.compared(t, f.deposit, f.native) {
		t.Fatal("the pair was not compared once the lock was released")
	}
}

// Every wallet due at once, as on a first start or after the reconciliation stood still for a day, costs a cycle only
// its budget's reads, even before the planner has statistics on them: well inside the task's minute.
func TestEveryWalletDueAtOnceCostsACycleOnlyItsBudget(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 6)
	f.addQuietWallets(t, 7999)
	view := at(5, nil)
	var err error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		// A statement deadline, so a slow query fails by name and leaves the role's connection usable.
		if err = runtime.Exec(`SET statement_timeout = '10s'`).Error; err == nil {
			err = Run(context.Background(), runtime, f.network, view.read)
		}
	})
	// 8,000 wallets: twice the daily share of a minute (6), and 10.
	if err != nil || len(view.reads) != 22 {
		t.Fatalf("a cycle with 8,000 wallets due read %d of them: %v; want the 22 of its budget within 10 seconds",
			len(view.reads), err)
	}
}

// A free plan's run pays only a few balance reads, so a slower cycle would find a gap as many times later.
func TestTheBalanceChecksRunEveryMinute(t *testing.T) {
	task := Task(nil, uuid.New(), nil)
	if task.CycleDelay == nil || *task.CycleDelay != time.Minute || task.Timeout != time.Minute || !task.Optional {
		t.Fatalf("the balance checks' task is %+v, want optional, every minute, for at most a minute", task)
	}
}
