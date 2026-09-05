package repositories

import (
	"errors"
	"fmt"

	"fiatless/internal/apperr"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// pgUniqueViolation is the Postgres SQLSTATE for a unique-constraint violation.
const pgUniqueViolation = "23505"

// wrap is the data-access boundary translator: gorm.ErrRecordNotFound becomes
// apperr.NotFound, a unique violation becomes apperr.Conflict, anything else
// is wrapped with the operation name. The cause stays in the chain, so
// errors.Is(err, gorm.ErrRecordNotFound) keeps working.
func wrap(op string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return apperr.E(apperr.NotFound, op+": not found", err)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation {
		return apperr.E(apperr.Conflict, op+": already exists", err)
	}
	return fmt.Errorf("%s: %w", op, err)
}
