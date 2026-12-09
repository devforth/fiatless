package repositories_test

import (
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

// The spend gate's admitted reservation still stops at the signing-lease guard, which runs after it.
const spendGateAdmitted = "non-signing worker"

// A scanner fewer blocks behind its node than the confirmation count has stored every block the policy confirms at
// the node's head, so a lane may act; one block more, or a NULL lag, a fence, a halt or an error, and none may.
func TestTheHealthyRuleAcceptsALagOnlyInsideTheConfirmationCount(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		lag     *int64
		set     string
		policy  func(t *testing.T, fixture spendGateFixture)
		healthy bool
	}{
		{name: "a block short of the count", lag: lagOf(testutil.DrainRequired - 1), healthy: true},
		{name: "as many blocks as the count", lag: lagOf(testutil.DrainRequired)},
		{name: "a NULL lag", lag: nil},
		{name: "fenced for a reorg", lag: lagOf(0),
			set: `scanner_stale = true, last_error = 'reorg_projection_pending'`},
		{name: "stale", lag: lagOf(0), set: `scanner_stale = true`},
		{name: "halted", lag: lagOf(0), set: `halted_at = now(), halt_reason = 'test halt'`},
		{name: "a failed step", lag: lagOf(0), set: `last_error = 'read_block_failed'`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fixture := seedSpendGateFixture(t)
			if c.policy == nil {
				testutil.SeedDrainPolicy(t, fixture.db, fixture.blockchainID)
			} else {
				c.policy(t, fixture)
			}
			// The scanner holds block 0; the node's head is lag blocks above it.
			set := `scanner_lag = ?, observed_position = COALESCE(?, 0)`
			if c.set != "" {
				set += ", " + c.set
			}
			fixture.exec(t, `UPDATE chain_sync_checkpoints SET `+set+` WHERE blockchain_id = ?`,
				c.lag, c.lag, fixture.blockchainID)

			var healthy bool
			if err := fixture.db.Raw(`
				SELECT EXISTS (SELECT 1 FROM chain_sync_checkpoints AS checkpoint
				                WHERE checkpoint.blockchain_id = ? AND `+sqlfrag.HealthyCheckpoint+`)`,
				fixture.blockchainID).Scan(&healthy).Error; err != nil {
				t.Fatal(err)
			}
			if healthy != c.healthy {
				t.Fatalf("the lanes' rule reads healthy=%t, want %t", healthy, c.healthy)
			}
			err := fixture.reserve()
			want := spendGateCheckpointError
			if c.healthy {
				want = spendGateAdmitted
			}
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("the reservation trigger answered %v, want %q", err, want)
			}
		})
	}
}

// What the rule protects, block by block: at a lag it accepts, the newest block confirmed at the node is stored.
func TestTheAcceptedLagNeverLeavesAConfirmedBlockUnseen(t *testing.T) {
	t.Parallel()
	fixture := seedSpendGateFixture(t)
	testutil.SeedDrainPolicy(t, fixture.db, fixture.blockchainID)
	for lag := int64(0); lag <= testutil.DrainRequired+2; lag++ {
		fixture.exec(t, `UPDATE chain_sync_checkpoints SET scanner_lag = ?, observed_position = ? WHERE blockchain_id = ?`,
			lag, lag, fixture.blockchainID)
		var row struct {
			Healthy bool `gorm:"column:healthy"`
			Seen    bool `gorm:"column:seen"`
		}
		// The node's newest confirmed block is its head less the count, plus one: the inclusion block counts.
		if err := fixture.db.Raw(`
			SELECT `+sqlfrag.HealthyCheckpoint+` AS healthy,
			       EXISTS (SELECT 1 FROM chain_blocks AS block
			                WHERE block.blockchain_id = checkpoint.blockchain_id AND block.status = 'canonical'
			                  AND block.position = checkpoint.observed_position - ? + 1
			                  AND block.position < checkpoint.next_position) AS seen
			  FROM chain_sync_checkpoints AS checkpoint WHERE checkpoint.blockchain_id = ?`,
			testutil.DrainRequired, fixture.blockchainID).Scan(&row).Error; err != nil {
			t.Fatal(err)
		}
		confirmedAtNode := lag - testutil.DrainRequired + 1
		if row.Healthy && confirmedAtNode >= 0 && !row.Seen {
			t.Fatalf("lag %d is accepted while the node's confirmed block %d is unseen", lag, confirmedAtNode)
		}
		if !row.Healthy && lag < testutil.DrainRequired {
			t.Fatalf("lag %d, inside the count of %d, is refused", lag, testutil.DrainRequired)
		}
	}
}

// The lanes and the reservation trigger run as fiatless_runtime, so the rule's function must be callable by it.
func TestTheRuntimeRoleCanAskTheLagRule(t *testing.T) {
	t.Parallel()
	fixture := seedSpendGateFixture(t)
	testutil.SeedDrainPolicy(t, fixture.db, fixture.blockchainID)
	fixture.exec(t, `UPDATE chain_sync_checkpoints SET scanner_lag = 1, observed_position = 1 WHERE blockchain_id = ?`,
		fixture.blockchainID)
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		var healthy bool
		if err := runtime.Raw(`
			SELECT EXISTS (SELECT 1 FROM chain_sync_checkpoints AS checkpoint
			                WHERE checkpoint.blockchain_id = ? AND `+sqlfrag.HealthyCheckpoint+`)`,
			fixture.blockchainID).Scan(&healthy).Error; err != nil || !healthy {
			t.Fatalf("the runtime role read healthy=%t, %v", healthy, err)
		}
		asRuntime := fixture
		asRuntime.db = runtime
		if err := asRuntime.reserve(); err == nil || !strings.Contains(err.Error(), spendGateAdmitted) {
			t.Fatalf("the reservation trigger as the runtime role answered %v, want %q", err, spendGateAdmitted)
		}
	})
}

func lagOf(lag int64) *int64 { return &lag }

// An EVM network's confirmed position is its policy's count below the scanner's next block, and none while it is unwell.
func TestTheConfirmedEVMPositionIsTheCountBelowTheScanner(t *testing.T) {
	t.Parallel()
	fixture := seedSpendGateFixture(t)
	testutil.SeedDrainPolicy(t, fixture.db, fixture.blockchainID)
	confirmed := func() *int64 {
		t.Helper()
		var position *int64
		if err := fixture.db.Raw(`SELECT evm_confirmed_position(?)`, fixture.blockchainID).Scan(&position).Error; err != nil {
			t.Fatal(err)
		}
		return position
	}
	fixture.exec(t, `UPDATE chain_sync_checkpoints SET stream = 'live:evm:canonical:v1', scanner_stale = false,
		last_error = NULL WHERE blockchain_id = ?`, fixture.blockchainID)
	var next int64
	if err := fixture.db.Raw(`SELECT next_position FROM chain_sync_checkpoints WHERE blockchain_id = ?`,
		fixture.blockchainID).Scan(&next).Error; err != nil {
		t.Fatal(err)
	}
	if got := confirmed(); got == nil || *got != next-testutil.DrainRequired {
		t.Fatalf("confirmed position = %v, want %d: next position %d less the count %d", got, next-testutil.DrainRequired, next,
			testutil.DrainRequired)
	}
	fixture.exec(t, `UPDATE chain_sync_checkpoints SET scanner_stale = true WHERE blockchain_id = ?`, fixture.blockchainID)
	if got := confirmed(); got != nil {
		t.Fatalf("a stale scanner confirms position %d, want none", *got)
	}
}
