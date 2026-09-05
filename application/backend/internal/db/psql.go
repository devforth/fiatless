package db

import (
	"context"
	"fmt"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// Pool defaults: gorm.Open does not bound the database/sql pool, and an
// unbounded one exhausts Postgres' max_connections under load.
const (
	defaultMaxOpenConns    = 25
	defaultMaxIdleConns    = 5
	defaultConnMaxLifetime = time.Hour
	defaultConnMaxIdleTime = 30 * time.Minute

	// Postgres is often not ready the instant the process starts, so a
	// transient failure backs off and retries.
	connectAttempts = 10
	connectBackoff  = 2 * time.Second
)

// Connect opens a Postgres connection, configures the pool, and pings before
// returning: gorm.Open is lazy and would return a handle to an unreachable
// database. ctx bounds the whole sequence.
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
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: Logger()})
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
