package schemarules

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// An upgrade takes the three old keys out of a saved role and gives it nothing for them.
func TestARoleSavedWithTheOldPayoutKeysGainsNothing(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	files, err := filepath.Glob(filepath.Join(testutil.MigrationsDir(t), "*_a_stuck_payout_ends_under_one_permission.up.sql"))
	if err != nil || len(files) != 1 {
		t.Fatalf("the migration's file: %v %v", files, err)
	}
	migration, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	testutil.MustExec(t, db, `
		INSERT INTO admin_roles (name, label, permissions) VALUES
		    ('finance', 'Finance', '["withdrawals:show", "custom:withdrawals.fail",
		      "custom:withdrawals.fail_consumed_nonce", "custom:cases.resolve"]'),
		    ('boss', 'Boss', '["*"]')`)
	_, update, _ := strings.Cut(string(migration), "$guard$;")
	testutil.MustExec(t, db, strings.TrimSuffix(strings.TrimSpace(update), "COMMIT;"))
	var got string
	if err := db.Raw(`SELECT string_agg(name || permissions::text, ' ' ORDER BY name) FROM admin_roles
		 WHERE name IN ('boss', 'finance')`).Scan(&got).Error; err != nil {
		t.Fatal(err)
	}
	if want := `boss["*"] finance["withdrawals:show"]`; got != want {
		t.Fatalf("the saved roles = %s, want %s", got, want)
	}
}
