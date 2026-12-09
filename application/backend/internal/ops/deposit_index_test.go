package ops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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

	raise := func(network uuid.UUID, index int64) (string, error) {
		var out bytes.Buffer
		var err error
		testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			err = Run(ctx, runtime, Dependencies{}, &out, []string{"raise-deposit-index", "-network", network.String(),
				"-index", fmt.Sprint(index), "-operator", "alice", "-reason", "the old database handed out up to 7"})
		})
		return out.String(), err
	}
	out, err := raise(bsc, 7)
	if err != nil || !strings.Contains(out, "Ethereum SEPOLIA testnet ("+sepolia.String()+"), raised from 5") ||
		!strings.Contains(out, "BNB Smart Chain TESTNET testnet ("+bsc.String()+"), raised from 3") {
		t.Fatalf("raise = %v\n%s", err, out)
	}
	if got := lastIndexes(t, db, sepolia, bsc, alone); got != "7/7/2" {
		t.Fatalf("the counters are %s, want 7/7/2: the seed's networks raised together, the other left alone", got)
	}
	var audits []string
	if err := db.Raw(`
		SELECT actor_type || ' ' || actor_id || ' ' || target_type || ' ' || target_id || ' ' ||
		       before_state::text || ' ' || after_state::text || ' ' || metadata::text
		  FROM audit_events WHERE action = 'deposit_index.raise' ORDER BY target_id`).Scan(&audits).Error; err != nil {
		t.Fatal(err)
	}
	want := map[uuid.UUID]string{sepolia: `{"last_index": 5}`, bsc: `{"last_index": 3}`}
	if len(audits) != 2 {
		t.Fatalf("%d audit rows %v, want one per network raised", len(audits), audits)
	}
	for network, before := range want {
		row := "admin_user cli:alice blockchain " + network.String() + " " + before + ` {"last_index": 7} ` +
			`{"reason": "the old database handed out up to 7"}`
		if !strings.Contains(strings.Join(audits, "\n"), row) {
			t.Fatalf("no audit row %q among\n%s", row, strings.Join(audits, "\n"))
		}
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
		var refusal *DepositIndexRefusal
		if !errors.As(err, &refusal) || refusal.Code != refused.code {
			t.Fatalf("raise %s to %d = %v, want %s", refused.network, refused.index, err, refused.code)
		}
	}
	if got := lastIndexes(t, db, sepolia, bsc, alone); got != "8/7/2" {
		t.Fatalf("after the refused raises the counters are %s, want 8/7/2", got)
	}

	// A recovery has its own door, whose floor the accept counts.
	if _, err := BeginRecovery(ctx, db, BeginRecoveryRequest{RecoveryPoint: time.Now().Add(-time.Minute),
		Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
	_, err = raise(sepolia, 20)
	var refusal *DepositIndexRefusal
	if !errors.As(err, &refusal) || refusal.Code != DepositIndexInRecovery {
		t.Fatalf("a raise during a recovery = %v, want %s", err, DepositIndexInRecovery)
	}
}

// A floor of one network is a floor of each network on its seed and path: the accept finds none missing there.
func TestARecoveryFloorHoldsForEveryNetworkOnItsSeed(t *testing.T) {
	f := newRecoveryFixtureOn(t, evmRecovery)
	ctx := context.Background()
	sharing := seedSeedNetwork(t, f.db, "BNB Smart Chain TESTNET", "97", evmRecovery.treasury, 5)
	if _, err := BeginRecovery(ctx, f.db, BeginRecoveryRequest{RecoveryPoint: time.Now().Add(-time.Minute),
		Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
	floor := func(index int64) (RecoveryIndexFloor, error) {
		return asRuntime(t, f.db, func(runtime *gorm.DB) (RecoveryIndexFloor, error) {
			return SetRecoveryIndexFloor(ctx, runtime, SetRecoveryIndexFloorRequest{
				BlockchainID: f.network, Index: index, Operator: "alice", Reason: "the logs"})
		})
	}
	// The network itself handed out 3, the one on its seed 5.
	_, err := floor(4)
	requireRecoveryRefusal(t, err, RecoveryFloorBelow)
	set, err := floor(9)
	if err != nil || set.RestoredLastIndex != 5 || len(set.Sharing) != 1 || set.Sharing[0] != sharing {
		t.Fatalf("floor = %+v, %v", set, err)
	}
	if got := f.scalar(t, `SELECT string_agg(restored_last_index || '/' || index_floor || '/' ||
		(SELECT last_index FROM wallet_meta AS meta WHERE meta.blockchain_id = floor.blockchain_id), ',')
		FROM recovery_index_floors AS floor WHERE floor.blockchain_id IN (?, ?)`, f.network, sharing); got !=
		"5/9/9,5/9/9" {
		t.Fatalf("the floors are %s, want each network's 5/9/9", got)
	}
	var status bytes.Buffer
	if err := PrintRecoveryStatus(ctx, f.db, &status); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(status.String(), "no floor yet") {
		t.Fatalf("the status still asks for a floor:\n%s", status.String())
	}
}
