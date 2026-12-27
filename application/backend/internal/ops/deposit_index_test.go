package ops

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

const sharedSeedPath = "m/44'/60'/0'/0/0"

// An EVM network bound to treasury at sharedSeedPath, its custody root at lastIndex.
func seedSeedNetwork(t *testing.T, db *gorm.DB, name, reference, treasury string, lastIndex int) uuid.UUID {
	t.Helper()
	network, _ := seedEVMRecoveryNetwork(t, db, name, reference)
	testutil.MustExec(t, db, `
		INSERT INTO chain_signer_bindings (blockchain_id, signer_profile, derivation_scheme, coin_type, main_address,
		       main_derivation_path, activated_at, created_by, change_reason, created_at)
		VALUES (?, 'local', 'bip44', 60, ?, ?, now(), 'index-test', 'test', now())`, network, treasury, sharedSeedPath)
	testutil.MustExec(t, db, `INSERT INTO wallet_meta (id, blockchain_id, last_index) VALUES (?, ?, ?)`, uuid.New(),
		network, lastIndex)
	return network
}

func lastIndexes(t *testing.T, db *gorm.DB, networks ...uuid.UUID) string {
	t.Helper()
	var indexes []string
	for _, network := range networks {
		var index int64
		if err := db.Raw(`SELECT last_index FROM wallet_meta WHERE blockchain_id = ?`, network).Scan(&index).Error; err != nil {
			t.Fatal(err)
		}
		indexes = append(indexes, fmt.Sprint(index))
	}
	return strings.Join(indexes, "/")
}

// The door raises the network and each network on its seed and path, one audit row each, as the cut-over's script
// did; it never lowers, and a network on its own seed keeps its own counter.
func TestRaisingADepositIndexRaisesEveryNetworkOnItsSeed(t *testing.T) {
	db := testutilDB(t)
	ctx := context.Background()
	const treasury, own = "0xdb3D8F08b815FA39900935C33A337Ac6BfbbcAbA", "0x2D23690a2960674D90E421DC123ed6FF022d5102"
	sepolia := seedSeedNetwork(t, db, "Ethereum SEPOLIA", "11155111", treasury, 5)
	bsc := seedSeedNetwork(t, db, "BNB Smart Chain TESTNET", "97", treasury, 3)
	alone := seedSeedNetwork(t, db, "Base SEPOLIA", "84532", own, 2)

	const reason = "the old database handed out up to 7"
	raise := func(network uuid.UUID, index int64) (RaisedDepositIndex, error) {
		event := testutil.ConsoleAuditEvent(t, db, raiseIndexConsoleAction, "blockchain", network.String(),
			map[string]any{"reason": reason, "index": index})
		return asRuntime(t, db, func(runtime *gorm.DB) (RaisedDepositIndex, error) {
			return RaiseDepositIndex(ctx, runtime, RaiseDepositIndexRequest{NetworkID: network, Index: index,
				ConsoleDoor: ConsoleDoor{"operator:console", reason, event}})
		})
	}
	answer, err := raise(bsc, 7)
	if err != nil {
		t.Fatal(err)
	}
	if got := lastIndexes(t, db, sepolia, bsc, alone); got != "7/7/2" {
		t.Fatalf("the counters are %s, want 7/7/2: the seed's networks raised together, the other left alone", got)
	}
	var audits string
	if err := db.Raw(`
		SELECT string_agg(target_type || ' ' || target_id || ' ' || (before_state ->> 'last_index') || '>' ||
		       (after_state ->> 'last_index') || ' ' || actor_id, ',' ORDER BY (before_state ->> 'last_index')::int)
		  FROM audit_events WHERE action = 'deposit_index.raise' AND metadata ->> 'reason' = ?`, reason).
		Scan(&audits).Error; err != nil {
		t.Fatal(err)
	}
	if want := "blockchain " + bsc.String() + " 3>7 owner@example.test,blockchain " + sepolia.String() +
		" 5>7 owner@example.test"; audits != want {
		t.Fatalf("the audit rows are %s, want one per network raised: %s", audits, want)
	}
	var answered string
	if err := db.Raw(`SELECT target_id FROM audit_events WHERE id = ?`, answer.AuditEventID).Scan(&answered).
		Error; err != nil || answered != bsc.String() {
		t.Fatalf("the answer names the audit row of %q (%v), want the network asked for, %s", answered, err, bsc)
	}
	index, err := repositories.NewSQLWalletMetaRepository(db).IncrementLastIndex(ctx, sepolia, treasury)
	if err != nil || index != 8 {
		t.Fatalf("the next address on Sepolia takes index %d (%v), want 8", index, err)
	}

	for _, refused := range []struct {
		network uuid.UUID
		index   int64
		code    string
	}{
		{bsc, 8, DepositIndexNotAbove}, {bsc, 6, DepositIndexNotAbove}, {uuid.New(), 9, DepositIndexNoAddresses},
	} {
		_, err := raise(refused.network, refused.index)
		requireRefusal(t, err, refused.code)
		// BNB Smart Chain's own counter is at 7: the seed's is the one named.
		if refused.code == DepositIndexNotAbove && !strings.Contains(err.Error(),
			"there is nothing to raise: the next address is already above 8") {
			t.Fatalf("a raise to %d under a counter of 8 says %q", refused.index, err)
		}
	}
	for _, index := range []int64{0, math.MaxInt32 + 1} {
		if _, err := raise(bsc, index); !errors.Is(err, ErrInvalidConsoleDoor) {
			t.Fatalf("a raise to %d = %v, want an invalid request: no path holds that index", index, err)
		}
	}
	if got := lastIndexes(t, db, sepolia, bsc, alone); got != "8/7/2" {
		t.Fatalf("after the refused raises the counters are %s, want 8/7/2", got)
	}

	// During a recovery too: the accept jumps from the number the operator read in the old logs.
	testutil.OpenRecoveryHold(t, db)
	if _, err := raise(sepolia, 20); err != nil {
		t.Fatalf("a raise during a recovery: %v", err)
	}
	if got := lastIndexes(t, db, sepolia, bsc, alone); got != "20/20/2" {
		t.Fatalf("raised during a recovery the counters are %s, want 20/20/2", got)
	}
}

// Whichever copies are restored in whichever order, no address is given out twice: each accept's line lies above every
// one before it, and a counter above the line jumps.
func TestNoRestoreGivesOutADepositAddressAgain(t *testing.T) {
	const day = 24 * 60 * 60
	given := map[int64]string{}
	giveOut := func(database string, counter, addresses int64) int64 {
		t.Helper()
		for index := counter + 1; index <= counter+addresses; index++ {
			if before, twice := given[index]; twice {
				t.Fatalf("%s gives out index %d, which %s gave out", database, index, before)
			}
			given[index] = database
		}
		return counter + addresses
	}
	restore := func(copied, second int64) int64 {
		return restoredIndex(copied, restoredIndexEpoch.Add(time.Duration(second)*time.Second))
	}
	empty, old := int64(0), int64(900_000)
	giveOut("the lost database", empty, 950_000)
	first := giveOut("the old copy", restore(old, day), 1000)
	giveOut("the same copy again", restore(old, day+3600), 1000)
	giveOut("a newer copy", restore(first, day+7200), 1000)
	giveOut("a copy with no address, after the newer", restore(empty, day+10_800), 1000)
	giveOut("the older copy, after the newer, on the second the counter's own jump would name", restore(old, 899_999), 1000)
	raised := giveOut("a copy above the line", restore(3_000_000, 900_000+day), 1000)
	giveOut("a copy on the line", restore(raised, raised-restoredIndexJump), 1000)

	for name, tc := range map[string]struct{ highest, second, want int64 }{
		"no address yet":              {0, 7, 1_000_007},
		"below the line":              {1_000_006, 7, 1_000_007},
		"on the line":                 {1_000_007, 7, 2_000_007},
		"near the last index":         {math.MaxInt32 - 1, 7, math.MaxInt32},
		"a clock of the next century": {5, 4_000_000_000, math.MaxInt32},
	} {
		if got := restore(tc.highest, tc.second); got != tc.want {
			t.Errorf("%s: %d, want %d", name, got, tc.want)
		}
	}
}

// Networks on one seed take one index, above what any of them handed out; each network has its audit row, and
// recovery-status names the index before.
func TestTheAcceptMovesEverySeedsCounter(t *testing.T) {
	db := testutilDB(t)
	ctx := context.Background()
	const treasury, own = "0xdb3D8F08b815FA39900935C33A337Ac6BfbbcAbA", "0x2D23690a2960674D90E421DC123ed6FF022d5102"
	sepolia := seedSeedNetwork(t, db, "Ethereum SEPOLIA", "11155111", treasury, 5)
	bsc := seedSeedNetwork(t, db, "BNB Smart Chain TESTNET", "97", treasury, 90_000_000)
	last := seedSeedNetwork(t, db, "Base SEPOLIA", "84532", own, math.MaxInt32-10)
	testutil.OpenRecoveryHold(t, db)
	status, err := cliAs(t, db, "recovery-status")
	if err != nil {
		t.Fatal(err)
	}
	requireSaid(t, status, "Deposit addresses after recovery-accept (the database's clock reads 20",
		"  Ethereum SEPOLIA testnet ("+sepolia.String()+"): handed out above index 91000000 (up to 90000000 here)",
		"  BNB Smart Chain TESTNET testnet ("+bsc.String()+"): handed out above index 91000000 (up to 90000000 here)",
		"  Base SEPOLIA testnet ("+last.String()+"): handed out above index 2147483647 (up to 2147483637 here)",
		`If a "deposit address issued" line since the backup, in any instance's log, shows a higher index, raise it `+
			"to that one first: in the console, open the network, then Details.")
	accept := []string{"recovery-accept", "-operator", "alice", "-reason", "read"}
	for _, network := range []uuid.UUID{sepolia, bsc, last} {
		accept = append(accept, "-old-evm-nonce", network.String()+"=none")
	}
	out, err := cliAs(t, db, accept...)
	if err != nil {
		t.Fatalf("accept: %v\n%s", err, out)
	}
	requireSaid(t, out, "Ethereum SEPOLIA testnet: the next deposit address is handed out above index 91000000 (it was 5)")
	if got := lastIndexes(t, db, sepolia, bsc, last); got != "91000000/91000000/2147483647" {
		t.Fatalf("the counters are %s", got)
	}
	var audits string
	if err := db.Raw(`SELECT string_agg((before_state ->> 'last_index') || '>' || (after_state ->> 'last_index'), ','
		ORDER BY (before_state ->> 'last_index')::bigint) FROM audit_events WHERE action = 'deposit_index.raise'
		AND metadata ? 'recovery_id'`).Scan(&audits).Error; err != nil || audits !=
		"5>91000000,90000000>91000000,2147483637>2147483647" {
		t.Fatalf("the audit rows are %s, %v", audits, err)
	}
	counters := repositories.NewSQLWalletMetaRepository(db)
	for step, network := range []uuid.UUID{bsc, sepolia} {
		if index, err := counters.IncrementLastIndex(ctx, network, treasury); err != nil || index != 91_000_001+uint32(step) {
			t.Fatalf("address %d after the accept takes index %d (%v)", step+1, index, err)
		}
	}
}
