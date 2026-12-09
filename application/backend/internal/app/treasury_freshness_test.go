package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/app/chains"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

const freshTreasury = "TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU7"

// Answers each call with the next verdict, recording the floor it was asked at.
type scriptedFreshness struct {
	verdicts []error
	floors   []int64
}

func (s *scriptedFreshness) Fresh(_ context.Context, address string, floor int64) error {
	if address != freshTreasury {
		return fmt.Errorf("asked about %s", address)
	}
	s.floors = append(s.floors, floor)
	verdict := s.verdicts[0]
	s.verdicts = s.verdicts[1:]
	return verdict
}

// A Tron network bound to freshTreasury whose scanner stands at block 1.
func boundScannedNetwork(t *testing.T, db *gorm.DB) uuid.UUID {
	t.Helper()
	coin, chain, network := uuid.New(), uuid.New(), uuid.New()
	suffix := network.String()[:8]
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Tronix', 'TRX')`, coin, "trx-"+suffix)
	testutil.MustExec(t, db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Tron', 'TRX', ?, true)`, chain, "tron-"+suffix, coin)
	testutil.MustExec(t, db, `INSERT INTO blockchains (id, chain_id, name, symbol, network) VALUES (?, ?, 'Tron', 'TRX', ?)`,
		network, chain, string(models.TronTestnetNile))
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: network, Namespace: "tron", Reference: "0x" + suffix, NativeDecimals: 6, RequiredConfirmations: 1,
		ProvisioningReason: "treasury freshness test", VerificationSource: "test",
	}}, "treasury-freshness-test"); err != nil {
		t.Fatal(err)
	}
	testutil.MustExec(t, db, `
		INSERT INTO chain_signer_bindings (blockchain_id, signer_profile, derivation_scheme, coin_type, main_address,
			main_derivation_path, activated_at, created_by, change_reason, created_at)
		VALUES (?, 'local', 'bip44', 195, ?, 'm/44''/195''/0''/0/0', now(), 'application:first-start', 'initial', now())`,
		network, freshTreasury)
	for position := 1; position <= 3; position++ {
		testutil.MustExec(t, db, `
			INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
			VALUES (?, ?, ?, ?, ?, now(), 'canonical')`, uuid.New(), network, position,
			fmt.Sprintf("%s%056d", suffix, position), fmt.Sprintf("%s%056d", suffix, position-1))
	}
	testutil.MustExec(t, db, `
		INSERT INTO chain_sync_checkpoints (id, blockchain_id, stream, allowlist_revision, version, next_position,
			last_block_id, last_block_hash, observed_position, observed_hash, node_heads_observed_at,
			last_successful_scan_at, scanner_stale, scanner_lag, created_at, updated_at)
		SELECT gen_random_uuid(), ?, 'live:tron:canonical:v1', 1, 1, 2, id, block_hash, 1, block_hash, now(), now(),
		       false, 0, now(), now()
		  FROM chain_blocks WHERE blockchain_id = ? AND position = 1`, network, network)
	return network
}

func freshnessRow(t *testing.T, db *gorm.DB, network uuid.UUID) string {
	t.Helper()
	var row []string
	if err := db.Raw(`
		SELECT main_address || ' floor=' || floor_position || ' used=' || COALESCE(used_before::text, '-') || ' ' ||
		       COALESCE(finding, '-') FROM treasury_freshness WHERE blockchain_id = ?`, network).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	return strings.Join(row, ",")
}

// A treasury is read once a binding, at the scanner's position when the binding was first seen: a node that cannot
// answer yet leaves it for a later pass at the same floor, a used one is named and a fresh one is not.
func TestATreasuryIsReadOnceItsBindingAtTheFloorItWasFirstSeenAt(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	used, fresh := boundScannedNetwork(t, db), boundScannedNetwork(t, db)
	usedProbe := &scriptedFreshness{verdicts: []error{
		historybackfill.ProbeUnavailable(context.Background(), "history_tron", errors.New("node down")),
		historybackfill.UsedBefore(errors.New("the Tron account was activated at 1 ms, before block 1")),
	}}
	freshProbe := &scriptedFreshness{verdicts: []error{nil}}
	probes := []chains.TreasuryFreshnessProbe{{BlockchainID: used, Probe: usedProbe}, {BlockchainID: fresh, Probe: freshProbe}}
	run := func() {
		t.Helper()
		testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			if err := treasuryFreshnessTask(runtime, func() []chains.TreasuryFreshnessProbe { return probes }).
				Do(context.Background()); err != nil {
				t.Fatal(err)
			}
		})
	}

	run()
	if got := freshnessRow(t, db, used); got != freshTreasury+" floor=1 used=- -" {
		t.Fatalf("an unanswered reading = %q", got)
	}
	if got := freshnessRow(t, db, fresh); got != freshTreasury+" floor=1 used=false -" {
		t.Fatalf("a fresh reading = %q", got)
	}
	// The scanner moves on, the node answers: still judged at the first floor.
	testutil.MoveCheckpoint(t, db, used, "live:tron:canonical:v1", 3)
	run()
	if got := freshnessRow(t, db, used); got != freshTreasury+" floor=1 used=true the Tron account was activated at 1 ms, before block 1" {
		t.Fatalf("a used reading = %q", got)
	}
	run()
	if len(usedProbe.floors) != 2 || usedProbe.floors[0] != 1 || usedProbe.floors[1] != 1 || len(freshProbe.floors) != 1 {
		t.Fatalf("asked at %v and %v, want twice at 1 and once at 1, and never once read", usedProbe.floors,
			freshProbe.floors)
	}

	// The api reads it on the binding of that address alone.
	testutil.MustExec(t, db, `UPDATE treasury_freshness SET main_address = 'TOld' WHERE blockchain_id = ?`, fresh)
	freshProbe.verdicts = []error{nil}
	run()
	if got := freshnessRow(t, db, fresh); got != freshTreasury+" floor=1 used=false -" || len(freshProbe.floors) != 2 {
		t.Fatalf("a binding read for another address is read anew: %q after %v", got, freshProbe.floors)
	}
}
