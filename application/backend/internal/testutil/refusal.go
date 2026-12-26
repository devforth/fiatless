package testutil

import (
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// Assert the SQLSTATE plus a message fragment or constraint name: err != nil alone passes on a typo.
type Refusal struct {
	Code           string
	Message        string
	ConstraintName string
	// Names which function refused; message text can be shared by two arms.
	Where string
}

// An empty fragment asserts the code alone; say at the call site why that suffices.
func RequireRefusal(t *testing.T, err error, sqlState, fragment, operation string) Refusal {
	t.Helper()

	var postgresError *pgconn.PgError
	if !errors.As(err, &postgresError) {
		t.Fatalf("%s: error = %v (%T), want a Postgres refusal %s/%q",
			operation, err, err, sqlState, fragment)
		return Refusal{}
	}
	refusal := Refusal{
		Code:           postgresError.Code,
		Message:        postgresError.Message,
		ConstraintName: postgresError.ConstraintName,
		Where:          postgresError.Where,
	}

	if postgresError.Code != sqlState {
		t.Fatalf("%s: SQLSTATE = %s (%s), want %s",
			operation, postgresError.Code, postgresError.Message, sqlState)
		return refusal
	}
	if fragment != "" &&
		!strings.Contains(postgresError.Message, fragment) &&
		postgresError.ConstraintName != fragment {
		t.Fatalf("%s: refused with %q (constraint %q), want a refusal naming %q",
			operation, postgresError.Message, postgresError.ConstraintName, fragment)
	}
	return refusal
}

func PostgresCode(err error) string {
	if postgresError, ok := errors.AsType[*pgconn.PgError](err); ok {
		return postgresError.Code
	}
	return ""
}

func PostgresConstraint(err error) string {
	if postgresError, ok := errors.AsType[*pgconn.PgError](err); ok {
		return postgresError.ConstraintName
	}
	return ""
}
