package schemaupgrade

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

const disabledEndpointSlug = "_a_disabled_webhook_endpoint_stays_disabled"

// The arm the version adds to the endpoint guard, as the catalog prints it.
const disabledEndpointArm = `    IF OLD.status = 'disabled' AND NEW.status <> 'disabled' THEN
        RAISE EXCEPTION 'a disabled webhook endpoint stays disabled; register a new URL instead'
            USING ERRCODE = '55000';
    END IF;
`

func endpointGuard(t *testing.T, tx *gorm.DB) string {
	t.Helper()
	var definition string
	if err := tx.Raw(`SELECT pg_get_functiondef('public.protect_webhook_endpoint'::regproc)`).Row().
		Scan(&definition); err != nil {
		t.Fatalf("read the endpoint guard: %v", err)
	}
	return definition
}

// prove-reversible cannot see this: its up-one re-applies the version before the dump. The rollback leaves the guard
// as the catalog held it before: the version's own text with exactly the disabled arm taken out.
func TestTheDisabledEndpointRollbackRestoresTheGuard(t *testing.T) {
	up := migrationBySlug(t, disabledEndpointSlug, "up")
	version, err := strconv.ParseUint(up[:strings.Index(up, "_")], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	db := testutil.NewPostgresDB(t)
	rolledBack := errors.New("rolled back")
	err = db.Transaction(func(tx *gorm.DB) error {
		// A later version may rewrite the guard too: start from the catalog this one left.
		if laterVersionExists(t, version) {
			if err := tx.Exec(testutil.ConcatenatedDownMigrationsFrom(t, version+1)).Error; err != nil {
				return err
			}
		}
		left := endpointGuard(t, tx)
		if strings.Count(left, disabledEndpointArm) != 1 {
			t.Fatalf("the version's endpoint guard does not hold the disabled arm once:\n%s", left)
		}
		want := strings.Replace(left, disabledEndpointArm, "", 1)
		if err := tx.Exec(migrationBody(t, migrationBySlug(t, disabledEndpointSlug, "down"))).Error; err != nil {
			return err
		}
		if got := endpointGuard(t, tx); got != want {
			t.Errorf("the rollback leaves\n%s\nwant\n%s", got, want)
		}
		return rolledBack
	})
	if !errors.Is(err, rolledBack) {
		t.Fatalf("roll back to version %d: %v", version-1, err)
	}
}
