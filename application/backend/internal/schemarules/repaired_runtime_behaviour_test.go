package schemarules

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Runtime must be able to call the proof, and it must answer false for a withdrawal with no intent.
func TestTheAbsenceProofIsCallableByRuntimeAndNotVacuous(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtimeDB *gorm.DB) {
		var provablyAbsent bool
		if err := runtimeDB.Raw(`
			SELECT public.signed_sends_are_provably_absent(
				'00000000-0000-0000-0000-0000000000ff'::uuid,
				'00000000-0000-0000-0000-0000000000fe'::uuid)`).
			Scan(&provablyAbsent).Error; err != nil {
			t.Fatalf("runtime call of signed_sends_are_provably_absent: %v", err)
		}
		if provablyAbsent {
			t.Error("signed_sends_are_provably_absent returned true for a withdrawal with no intent; that vacuous " +
				"true would let an unrelated withdrawal be re-signed")
		}
	})

	var activationJobsExist bool
	if err := db.Raw(`SELECT to_regclass('public.asset_activation_jobs') IS NOT NULL`).
		Scan(&activationJobsExist).Error; err != nil {
		t.Fatalf("read asset_activation_jobs presence: %v", err)
	}
	if activationJobsExist {
		t.Error("asset_activation_jobs exists in the compact baseline; " +
			"its removal was lost in the squash")
	}
}

// The exact SQLSTATE: "an error happened" also passes on a misspelled relation.
func requireSQLState(t *testing.T, err error, want, operation string) {
	t.Helper()

	if err == nil {
		t.Errorf("%s unexpectedly succeeded, want SQLSTATE %s", operation, want)
		return
	}
	var postgresError *pgconn.PgError
	if !errors.As(err, &postgresError) {
		t.Errorf("%s failed with a non-PostgreSQL error, want SQLSTATE %s: %v",
			operation, want, err)
		return
	}
	if postgresError.Code != want {
		t.Errorf("%s SQLSTATE = %q, want %q: %v",
			operation, postgresError.Code, want, err)
	}
}
