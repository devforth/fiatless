package repositories

import (
	"errors"
	"fmt"

	"github.com/devforth/fiatless/application/backend/internal/apperr"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

const pgUniqueViolation = "23505"

// Keeps the cause wrapped, so errors.Is(err, gorm.ErrRecordNotFound) still matches.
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
