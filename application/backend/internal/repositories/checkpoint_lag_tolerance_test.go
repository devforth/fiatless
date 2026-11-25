package repositories_test

import (
	"strings"
	"testing"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/sqlfrag"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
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
		{name: "a block short of the count", lag: lagOf(drainRequired - 1), healthy: true},
		{name: "as many blocks as the count", lag: lagOf(drainRequired)},
		{name: "a NULL lag", lag: nil},
		{name: "fenced for a reorg", lag: lagOf(0),
			set: `scanner_stale = true, last_error = 'reorg_projection_pending'`},
		{name: "stale", lag: lagOf(0), set: `scanner_stale = true`},
		{name: "halted", lag: lagOf(0), set: `halted_at = now(), halt_reason = 'test halt'`},
		{name: "a failed step", lag: lagOf(0), set: `last_error = 'read_block_failed'`},
		{name: "a count not yet active", lag: lagOf(1), policy: seedFutureCountPolicy},
		{name: "a count version not yet active", lag: lagOf(1), policy: seedFutureCountVersion},
		{name: "a policy that confirms by tag", lag: lagOf(1), policy: seedSafeTagPolicy},
		{name: "a tag policy at the head", lag: lagOf(0), policy: seedSafeTagPolicy, healthy: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fixture := seedSpendGateFixture(t)
			if c.policy == nil {
				seedDrainPolicy(t, fixture.db, fixture.blockchainID)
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
	seedDrainPolicy(t, fixture.db, fixture.blockchainID)
	for lag := int64(0); lag <= drainRequired+2; lag++ {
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
			drainRequired, fixture.blockchainID).Scan(&row).Error; err != nil {
			t.Fatal(err)
		}
		confirmedAtNode := lag - drainRequired + 1
		if row.Healthy && confirmedAtNode >= 0 && !row.Seen {
			t.Fatalf("lag %d is accepted while the node's confirmed block %d is unseen", lag, confirmedAtNode)
		}
		if !row.Healthy && lag < drainRequired {
			t.Fatalf("lag %d, inside the count of %d, is refused", lag, drainRequired)
		}
	}
}

// The lanes and the reservation trigger run as fiatless_runtime, so the rule's function must be callable by it.
func TestTheRuntimeRoleCanAskTheLagRule(t *testing.T) {
	t.Parallel()
	fixture := seedSpendGateFixture(t)
	seedDrainPolicy(t, fixture.db, fixture.blockchainID)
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

func seedFutureCountPolicy(t *testing.T, fixture spendGateFixture) {
	t.Helper()
	seedSpendGatePolicy(t, fixture, models.ConfirmationPolicy{
		Mode: models.ConfirmationPolicyModeCount, RequiredConfirmationCount: lagOf(drainRequired),
	}, 0, time.Hour)
}

func seedFutureCountVersion(t *testing.T, fixture spendGateFixture) {
	t.Helper()
	seedSpendGatePolicy(t, fixture, models.ConfirmationPolicy{
		Mode: models.ConfirmationPolicyModeCount, RequiredConfirmationCount: lagOf(drainRequired),
	}, time.Hour, 0)
}

func seedSafeTagPolicy(t *testing.T, fixture spendGateFixture) {
	t.Helper()
	safe := models.ConfirmationPhaseSafe
	seedSpendGatePolicy(t, fixture, models.ConfirmationPolicy{
		Mode: models.ConfirmationPolicyModeSafeTag, TargetPhase: &safe,
	}, 0, 0)
}

// The delays put the policy version's and the head's activation in the future.
func seedSpendGatePolicy(
	t *testing.T, fixture spendGateFixture, policy models.ConfirmationPolicy, policyDelay, headDelay time.Duration,
) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	policy.ID, policy.BlockchainID, policy.Version = uuid.New(), fixture.blockchainID, 1
	policy.CreatedBy, policy.ChangeReason = "lag-test", "test policy"
	policy.CreatedAt, policy.ActivatedAt = now, now.Add(policyDelay)
	if err := fixture.db.Omit(clause.Associations).Create(&policy).Error; err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.Omit(clause.Associations).Create(&models.ConfirmationPolicyHead{
		BlockchainID: fixture.blockchainID, PolicyID: policy.ID, PolicyVersion: 1,
		ActivatedBy: "lag-test", ActivationReason: "test policy",
		ActivatedAt: now.Add(headDelay), CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
}
