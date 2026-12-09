package bitcoinutxo

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

func (f *ingestFixture) drain(t *testing.T, ingester *Ingester) {
	t.Helper()
	previous := cursorPositions{Next: -1, Replay: -1}
	for cycle := 0; cycle < 20; cycle++ {
		if _, err := ingester.RunOnce(context.Background()); err != nil {
			t.Fatalf("ingest cycle %d: %v", cycle, err)
		}
		current := f.cursor(t)
		if current == previous {
			return
		}
		previous = current
	}
	t.Fatal("the UTXO lane never settled")
}

func (f *ingestFixture) cursor(t *testing.T) cursorPositions {
	t.Helper()
	var row cursorPositions
	if err := f.db.Raw(`
		SELECT next_position, replay_position FROM bitcoin_utxo_ingestion_cursors
		 WHERE blockchain_id = ?`, f.blockchainID).Scan(&row).Error; err != nil {
		t.Fatalf("read the UTXO cursor: %v", err)
	}
	return row
}

type coinState struct {
	TxID      string  `gorm:"column:txid"`
	Vout      int     `gorm:"column:vout"`
	AmountSat int64   `gorm:"column:amount_sat"`
	Status    string  `gorm:"column:status"`
	SpentBy   *string `gorm:"column:spent_by_txid"`
}

func (f *ingestFixture) coins(t *testing.T) []coinState {
	t.Helper()
	var coins []coinState
	if err := f.db.Raw(`
		SELECT txid, vout, amount_sat, status, spent_by_txid
		  FROM bitcoin_utxos WHERE blockchain_id = ? ORDER BY txid, vout`,
		f.blockchainID).Scan(&coins).Error; err != nil {
		t.Fatalf("read the coin set: %v", err)
	}
	return coins
}

func (f *ingestFixture) at(
	t *testing.T, position int64, txByte, state string, effects map[string]string,
) (uuid.UUID, int64) {
	t.Helper()
	previous := f.nextPosition
	f.nextPosition = position
	id, written := f.transaction(t, txByte, state, effects)
	if written != position {
		t.Fatalf("wrote position %d, want %d", written, position)
	}
	if previous > f.nextPosition {
		f.nextPosition = previous
	}
	return id, written
}

func hashOf(txByte string) string { return strings.Repeat(txByte, 32) }

// coinState holds a pointer, so compare strings, not structs.
func describe(coin coinState) string {
	spent := "<none>"
	if coin.SpentBy != nil {
		spent = *coin.SpentBy
	}
	return fmt.Sprintf("%s:%d %d %s spent_by=%s",
		coin.TxID, coin.Vout, coin.AmountSat, coin.Status, spent)
}

// The first half drives the hole, so the second cannot pass on a no-op.
func TestImportedHistoryBelowTheHighWaterMarkIsMaterialised(t *testing.T) {
	f := newIngestFixture(t)
	ingester := f.ingester(t)

	f.at(t, 100, "aa", "confirmed", map[string]string{"out:0": ownedAddress + "|0.005"})
	f.drain(t, ingester)
	if cursor := f.cursor(t); cursor.Next != 101 || cursor.Replay != 101 {
		t.Fatalf("cursor = %+v, want both positions at 101", cursor)
	}

	f.at(t, 20, "bb", "confirmed", map[string]string{"out:0": ownedAddress + "|0.007"})

	f.drain(t, ingester)
	if coins := f.coins(t); len(coins) != 1 {
		t.Fatalf("coins = %d before the replay is registered, want only the live one; "+
			"if this is 2 the test can no longer prove the hole it guards", len(coins))
	}

	if err := ReplayFrom(f.db, f.blockchainID, 20); err != nil {
		t.Fatalf("register the replay: %v", err)
	}
	if cursor := f.cursor(t); cursor.Replay != 20 || cursor.Next != 101 {
		t.Fatalf("cursor = %+v, want the trailing position pulled back to 20 "+
			"with the high-water mark untouched", cursor)
	}
	f.drain(t, ingester)

	coins := f.coins(t)
	if len(coins) != 2 {
		t.Fatalf("coins = %d, want the live deposit and the imported one", len(coins))
	}
	var imported *coinState
	for index := range coins {
		if coins[index].TxID == hashOf("bb") {
			imported = &coins[index]
		}
	}
	if imported == nil {
		t.Fatal("the imported deposit produced no outpoint, so the wallet's history " +
			"is credited and unspendable")
	}
	if imported.Vout != 0 || imported.AmountSat != 700000 || imported.Status != "available" {
		t.Fatalf("imported coin = %+v, want vout 0, 700000 sat, available", *imported)
	}
	if cursor := f.cursor(t); cursor.Replay != cursor.Next {
		t.Fatalf("cursor = %+v, want the trailing position back at the high-water mark", cursor)
	}
}

// Esplora pages newest first, so the spend is imported before the creation it consumes.
func TestACoinSpentBeforeTheCutoverIsNotHeld(t *testing.T) {
	f := newIngestFixture(t)
	ingester := f.ingester(t)

	f.at(t, 100, "aa", "confirmed", map[string]string{"out:0": ownedAddress + "|0.005"})
	f.drain(t, ingester)

	f.at(t, 60, "cc", "confirmed", map[string]string{
		fmt.Sprintf("in:%s:0", hashOf("bb")): ownedAddress + "|-0.007",
	})
	if err := ReplayFrom(f.db, f.blockchainID, 60); err != nil {
		t.Fatalf("register the first replay: %v", err)
	}
	f.drain(t, ingester)

	f.at(t, 30, "bb", "confirmed", map[string]string{"out:0": ownedAddress + "|0.007"})
	if err := ReplayFrom(f.db, f.blockchainID, 30); err != nil {
		t.Fatalf("register the second replay: %v", err)
	}
	f.drain(t, ingester)

	var imported *coinState
	for _, coin := range f.coins(t) {
		if coin.TxID == hashOf("bb") {
			copied := coin
			imported = &copied
		}
	}
	if imported == nil {
		t.Fatal("the pre-cutover deposit produced no outpoint at all")
	}
	if imported.Status != "spent" {
		t.Fatalf("imported coin status = %q, want \"spent\": this wallet's coin was "+
			"taken by %s before the cutover, and holding it available offers the "+
			"signer money that no longer exists", imported.Status, hashOf("cc"))
	}
	if imported.SpentBy == nil || *imported.SpentBy != hashOf("cc") {
		t.Fatalf("spent_by_txid = %v, want %s", imported.SpentBy, hashOf("cc"))
	}
}

func TestReplayWaitsForImportedHistoryToConfirm(t *testing.T) {
	f := newIngestFixture(t)
	ingester := f.ingester(t)

	f.at(t, 100, "aa", "confirmed", map[string]string{"out:0": ownedAddress + "|0.005"})
	f.drain(t, ingester)

	f.at(t, 30, "bb", "confirmed", map[string]string{"out:0": ownedAddress + "|0.007"})
	f.at(t, 40, "dd", "detected", map[string]string{"out:0": ownedAddress + "|0.009"})
	if err := ReplayFrom(f.db, f.blockchainID, 30); err != nil {
		t.Fatalf("register the replay: %v", err)
	}
	f.drain(t, ingester)

	cursor := f.cursor(t)
	if cursor.Replay != 40 {
		t.Fatalf("replay_position = %d, want it parked at the unconfirmed import at 40",
			cursor.Replay)
	}
	if cursor.Next != 101 {
		t.Fatalf("next_position = %d, want the high-water mark held at 101 while "+
			"history is still owed", cursor.Next)
	}
	for _, coin := range f.coins(t) {
		if coin.TxID == hashOf("dd") {
			t.Fatal("an unconfirmed imported transaction minted a coin; canonical " +
				"confirmation is what makes a coin safe to reserve")
		}
	}
}

func TestReplayIsIdempotent(t *testing.T) {
	f := newIngestFixture(t)
	ingester := f.ingester(t)

	f.at(t, 100, "aa", "confirmed", map[string]string{"out:0": ownedAddress + "|0.005"})
	f.at(t, 30, "bb", "confirmed", map[string]string{"out:0": ownedAddress + "|0.007"})
	f.at(t, 60, "cc", "confirmed", map[string]string{
		fmt.Sprintf("in:%s:0", hashOf("bb")): ownedAddress + "|-0.007",
	})
	f.drain(t, ingester)

	before := f.coins(t)
	for repeat := 0; repeat < 3; repeat++ {
		if err := ReplayFrom(f.db, f.blockchainID, 0); err != nil {
			t.Fatalf("register replay %d: %v", repeat, err)
		}
		f.drain(t, ingester)
	}
	after := f.coins(t)
	if len(before) != len(after) {
		t.Fatalf("coins %d -> %d across replays, want the set unchanged", len(before), len(after))
	}
	for index := range before {
		if describe(before[index]) != describe(after[index]) {
			t.Fatalf("coin %d changed across replays: %s -> %s",
				index, describe(before[index]), describe(after[index]))
		}
	}
	if cursor := f.cursor(t); cursor.Next != 101 {
		t.Fatalf("next_position = %d, want the high-water mark never rewound by a replay",
			cursor.Next)
	}
}

func TestReplayFromNeverLeadsTheHighWaterMark(t *testing.T) {
	f := newIngestFixture(t)
	ingester := f.ingester(t)

	f.at(t, 100, "aa", "confirmed", map[string]string{"out:0": ownedAddress + "|0.005"})
	f.drain(t, ingester)

	if err := ReplayFrom(f.db, f.blockchainID, 500); err != nil {
		t.Fatalf("register a replay above the high-water mark: %v", err)
	}
	if cursor := f.cursor(t); cursor.Replay != 101 {
		t.Fatalf("replay_position = %d, want it left at 101: a position the lane has "+
			"not reached yet is not history it owes", cursor.Replay)
	}
	if err := ReplayFrom(f.db, f.blockchainID, 50); err != nil {
		t.Fatalf("register the deeper replay: %v", err)
	}
	if err := ReplayFrom(f.db, f.blockchainID, 80); err != nil {
		t.Fatalf("register the shallower replay: %v", err)
	}
	if cursor := f.cursor(t); cursor.Replay != 50 {
		t.Fatalf("replay_position = %d, want the deepest of the two at 50", cursor.Replay)
	}
}

func TestReplayFromRefusesAnUnusableRequest(t *testing.T) {
	f := newIngestFixture(t)
	for name, call := range map[string]func() error{
		"no transaction":  func() error { return ReplayFrom(nil, f.blockchainID, 1) },
		"no network":      func() error { return ReplayFrom(f.db, uuid.Nil, 1) },
		"negative height": func() error { return ReplayFrom(f.db, f.blockchainID, -1) },
	} {
		err := call()
		if err == nil || !strings.Contains(err.Error(),
			"bitcoin UTXO replay requires a transaction, a blockchain ID and a non-negative position") {
			t.Fatalf("%s: ReplayFrom err = %v, want the argument refusal", name, err)
		}
	}
}

func TestTheDatabaseRefusesATrailingCursorAboveTheHighWaterMark(t *testing.T) {
	f := newIngestFixture(t)
	err := f.db.Exec(`
		INSERT INTO bitcoin_utxo_ingestion_cursors (blockchain_id, next_position, replay_position)
		VALUES (?, 10, 11)`, f.blockchainID).Error
	if err == nil {
		t.Fatal("PostgreSQL accepted a trailing cursor above the high-water mark")
	}
	testutil.RequireRefusal(t, err, "23514", "ck_bitcoin_utxo_cursors_replay",
		"insert a trailing cursor above the high-water mark")
}
