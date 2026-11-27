package schemaupgrade

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"

	"fiatless/internal/testutil"
)

const sweepIntervalSlug = "_a_network_sweeps_at_its_own_pace_and_only_fresh_addresses."

func sweepIntervalKeyGrant(t *testing.T) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(testutil.MigrationsDir(t), "*"+sweepIntervalSlug+"up.sql"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("the sweep interval migration: %v %v", matches, err)
	}
	up := migrationText(t, filepath.Base(matches[0]))
	start := strings.Index(up, "UPDATE public.admin_roles")
	end := strings.LastIndex(up, "COMMIT;")
	if start < 0 || end < start {
		t.Fatal("the sweep interval migration grants no role")
	}
	return up[start:end]
}

// The interval door's key goes to the seeded operator nobody saved, and to no other role.
func TestTheSweepIntervalKeyReachesOnlyTheSeededOperatorNobodySaved(t *testing.T) {
	const key = "custom:sweeps.interval"
	permissions, err := os.ReadFile(filepath.Join("..", "..", "..", "frontend", "admin-app", "permissions.ts"))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`door: "` + regexp.QuoteMeta(strings.TrimPrefix(key, "custom:")) + `"`).Match(permissions) {
		t.Fatalf("permissions.ts declares no door for %s", key)
	}
	db := testutil.NewPostgresDB(t)
	for _, role := range [][2]string{
		{"operator", `["withdrawals:list", "custom:sweeps.run"]`},
		{"merchant", `["withdrawals:list"]`},
		{"saved", `["withdrawals:list"]`},
	} {
		mustExec(t, db, `INSERT INTO admin_roles (name, label, permissions) VALUES (?, ?, ?::jsonb)`,
			role[0], role[0], role[1])
	}
	mustExec(t, db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
		VALUES (?, 'admin_user', 'owner@example.com', 'admin_console.admin_roles.edit', 'admin_role', 'merchant', '{}', now())`,
		uuid.New())
	for range 2 {
		if err := db.Exec(sweepIntervalKeyGrant(t)).Error; err != nil {
			t.Fatalf("apply the grant: %v", err)
		}
	}
	for name, want := range map[string]string{
		"operator": `["custom:sweeps.interval", "custom:sweeps.run", "withdrawals:list"]`,
		"merchant": `["withdrawals:list"]`,
		"saved":    `["withdrawals:list"]`,
	} {
		if got := rolePermissions(t, db, name); got != want {
			t.Errorf("%s holds %s, want %s", name, got, want)
		}
	}
}
