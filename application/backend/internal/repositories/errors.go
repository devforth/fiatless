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

// wrap is the data-access boundary translator. Every repository method routes
// its error through wrap(op, err) so the layers above get a consistent,
// debuggable contract instead of a bare driver error:
//
//   - gorm.ErrRecordNotFound becomes an apperr.NotFound, so the transport layer
//     maps it to a 404 with no extra work at the call site.
//   - a Postgres unique-constraint violation becomes an apperr.Conflict (409).
//   - anything else is wrapped with the operation name for server-side logs.
//
// In every case the original cause is preserved in the chain (apperr.E wraps it,
// fmt.Errorf uses %w), so existing callers that do
// errors.Is(err, gorm.ErrRecordNotFound) keep working unchanged.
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
