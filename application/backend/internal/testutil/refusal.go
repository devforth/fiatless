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

// Refusal is what a database fence raised, in the terms a test can assert on.
//
// A refusal test that checks only `err != nil` passes on a typo: a misspelled
// column raises 42703 and "the INSERT was refused" is satisfied. A refusal test
// that checks only the SQLSTATE is barely better here -- 292 of this schema's
// 547 RAISE arms use 23514, so a bare code says that something refused, not
// what. The pair (code, and either a distinctive message fragment or the
// constraint name) is what identifies the arm.
type Refusal struct {
	Code           string
	Message        string
	ConstraintName string
	// Where carries `PL/pgSQL function public.<name>() line N at RAISE`, which
	// is the only thing that names WHICH function refused. Message text can be
	// shared by two arms; this cannot.
	Where string
}

// RequireRefusal fails unless err is a Postgres error with the given SQLSTATE
// whose message contains fragment, or whose constraint name equals it. Passing
// an empty fragment asserts the code alone and is worth a comment saying why
// the code is sufficient here.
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

// The recorder exists so the arm-coverage guard has something to reconcile
// against pg_get_functiondef. It is a no-op unless FIATLESS_REFUSAL_LOG names a
// file, so an ordinary `go test` pays one environment lookup.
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
	// Tab-separated, and the message is the last field because it is the only
	// one that can contain anything.
	fmt.Fprintf(refusalLog, "%s\t%s\t%s\t%s\n",
		refusal.Code, refusal.ConstraintName,
		strings.ReplaceAll(refusal.Where, "\n", " "),
		strings.ReplaceAll(refusal.Message, "\n", " "))
}

// recordRefusalError is the whole-suite observer: gormConfig's logger calls it
// for every statement that failed, whatever the test then asserts about it.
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
