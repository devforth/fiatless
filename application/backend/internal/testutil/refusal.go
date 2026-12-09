package testutil

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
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
	recordRefusal(refusal)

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

// No-op unless FIATLESS_REFUSAL_LOG names a file; feeds the arm-coverage guard.
var (
	refusalLogOnce sync.Once
	refusalLog     *os.File
	refusalMutex   sync.Mutex
)

func recordRefusal(refusal Refusal) {
	refusalLogOnce.Do(func() {
		path := os.Getenv("FIATLESS_REFUSAL_LOG")
		if path == "" {
			return
		}
		file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return
		}
		refusalLog = file
	})
	if refusalLog == nil {
		return
	}
	refusalMutex.Lock()
	defer refusalMutex.Unlock()
	// The message goes last: it is the only field that can contain anything.
	fmt.Fprintf(refusalLog, "%s\t%s\t%s\t%s\n",
		refusal.Code, refusal.ConstraintName,
		strings.ReplaceAll(refusal.Where, "\n", " "),
		strings.ReplaceAll(refusal.Message, "\n", " "))
}

func recordRefusalError(err error) {
	var postgresError *pgconn.PgError
	if !errors.As(err, &postgresError) {
		return
	}
	recordRefusal(Refusal{
		Code:           postgresError.Code,
		Message:        postgresError.Message,
		ConstraintName: postgresError.ConstraintName,
		Where:          postgresError.Where,
	})
}

func PostgresCode(err error) string {
	var postgresError *pgconn.PgError
	if errors.As(err, &postgresError) {
		return postgresError.Code
	}
	return ""
}

func PostgresConstraint(err error) string {
	var postgresError *pgconn.PgError
	if errors.As(err, &postgresError) {
		return postgresError.ConstraintName
	}
	return ""
}
