package db

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// database/sql pools are unbounded by default and would exhaust Postgres max_connections.
const (
	defaultMaxOpenConns    = 25
	defaultMaxIdleConns    = 5
	defaultConnMaxLifetime = time.Hour
	defaultConnMaxIdleTime = 30 * time.Minute

	connectAttempts = 10
	connectBackoff  = 2 * time.Second
)

// gorm.Open is lazy; ping so an unreachable database fails here.
func Connect(ctx context.Context, dsn string) (*gorm.DB, error) {
	var lastErr error
	for attempt := 1; attempt <= connectAttempts; attempt++ {
		db, err := openAndPing(ctx, dsn)
		if err == nil {
			return db, nil
		}
		reason, final := connectFailure(err)
		if final {
			return nil, fmt.Errorf("connect to postgres: %s", reason)
		}
		lastErr = errors.New(reason)

		if ctx.Err() != nil {
			return nil, fmt.Errorf("connect to postgres: %w", ctx.Err())
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("connect to postgres: %w", ctx.Err())
		case <-time.After(connectBackoff):
		}
	}
	return nil, fmt.Errorf("connect to postgres after %d attempts: %w", connectAttempts, lastErr)
}

// The driver's text quotes the host, database and time zone as written, so what an operator pasted into one by
// mistake would reach the log: a failure is told by its kind and the setting that fixes it. final: no retry clears it.
func connectFailure(err error) (reason string, final bool) {
	var unknownCA x509.UnknownAuthorityError
	var refused *pgconn.PgError
	var lookup *net.DNSError
	var dial *net.OpError
	switch {
	case errors.As(err, &unknownCA):
		return "a CA the api does not trust signed the database's certificate: name its CA bundle in " +
			"DATABASE_SSLROOTCERT, or as sslrootcert= in DATABASE_DSN", true
	case errors.As(err, &refused) && refused.Code == "28P01":
		return "the database refused the password: correct DATABASE_PASSWORD (or its file, or DATABASE_DSN's)", true
	case errors.As(err, &refused) && refused.Code == "3D000":
		return "the server holds no database of that name: correct DATABASE_NAME (or DATABASE_DSN's dbname)", false
	case errors.As(err, &refused) && refused.Code == "22023":
		return "the database refused a connection parameter (SQLSTATE 22023): correct DATABASE_TIMEZONE " +
			"(or DATABASE_DSN's)", false
	case errors.As(err, &refused):
		return "the database refused the connection with SQLSTATE " + refused.Code + ": its log names why", false
	case errors.As(err, &lookup):
		return "DATABASE_HOST (or DATABASE_DSN's host) does not resolve: correct it", false
	case errors.As(err, &dial) && dial.Err != nil:
		// The resolved address and the system's word: no setting's text.
		return fmt.Sprintf("the database did not accept a connection (%v): start it, or correct DATABASE_HOST and "+
			"DATABASE_PORT (or DATABASE_DSN's)", dial), false
	}
	inner := err
	for next := errors.Unwrap(inner); next != nil; next = errors.Unwrap(inner) {
		inner = next
	}
	return fmt.Sprintf("the database connection failed (%T): check DATABASE_HOST, DATABASE_PORT and DATABASE_SSLMODE "+
		"(or DATABASE_DSN) and the database's log", inner), false
}

func openAndPing(ctx context.Context, dsn string) (*gorm.DB, error) {
	// The ping below, under ctx: gorm's own logs the driver's text.
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: Logger(), DisableAutomaticPing: true})
	if err != nil {
		return nil, fmt.Errorf("open postgres: %w", err)
	}

	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("postgres pool handle: %w", err)
	}
	sqlDB.SetMaxOpenConns(defaultMaxOpenConns)
	sqlDB.SetMaxIdleConns(defaultMaxIdleConns)
	sqlDB.SetConnMaxLifetime(defaultConnMaxLifetime)
	sqlDB.SetConnMaxIdleTime(defaultConnMaxIdleTime)

	if err := sqlDB.PingContext(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	return db, nil
}
