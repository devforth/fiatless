package db

import (
	"context"
	"fmt"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// Pool defaults. gorm.Open does not bound the underlying database/sql pool, so
// without these an unbounded number of connections can be opened under load and
// exhaust Postgres' max_connections. Tune via the connect options if needed.
const (
	defaultMaxOpenConns    = 25
	defaultMaxIdleConns    = 5
	defaultConnMaxLifetime = time.Hour
	defaultConnMaxIdleTime = 30 * time.Minute

	// connect retry budget: Postgres is frequently not ready the instant the
	// process starts (orchestrated/containerized deploys), so a transient
	// failure backs off and retries rather than aborting startup.
	connectAttempts = 10
	connectBackoff  = 2 * time.Second
)

// Connect opens a Postgres connection, configures the pool, and verifies
// connectivity with a ping before returning. gorm.Open is lazy and would happily
// return a handle to an unreachable database; the ping moves that failure to
// startup where it belongs. ctx bounds the whole connect-and-ping sequence.
func Connect(ctx context.Context, dsn string) (*gorm.DB, error) {
	var lastErr error
	for attempt := 1; attempt <= connectAttempts; attempt++ {
		db, err := openAndPing(ctx, dsn)
		if err == nil {
			return db, nil
		}
		lastErr = err

		// Don't keep retrying once the caller's context is done.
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

func openAndPing(ctx context.Context, dsn string) (*gorm.DB, error) {
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: newLogger()})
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
