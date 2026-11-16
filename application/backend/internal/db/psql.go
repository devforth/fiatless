package db

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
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

// A server that accepts and never answers, such as an HTTP port under sslmode=disable, would hold the start for good.
var connectAttemptTimeout = 30 * time.Second

var errNoAnswer = errors.New("no answer to PostgreSQL's handshake")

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
	var otherName x509.HostnameError
	var notTLS tls.RecordHeaderError
	var refused *pgconn.PgError
	var lookup *net.DNSError
	var dial *net.OpError
	switch {
	case errors.As(err, &unknownCA):
		return "a CA the api does not trust signed the database's certificate: name its CA bundle in " +
			"DATABASE_SSLROOTCERT, or as sslrootcert= in DATABASE_DSN", true
	case errors.As(err, &otherName):
		return "DATABASE_HOST is not a name the database's certificate carries: set it to one the certificate " +
			"names (or correct DATABASE_DSN's host)", true
	// pgconn's own words: it has no error value for this.
	case anyLeaf(err, func(leaf error) bool { return leaf.Error() == "server refused TLS connection" }):
		return "the server at DATABASE_HOST and DATABASE_PORT offers no TLS: enable ssl on the database, or " +
			"correct DATABASE_PORT if it is not PostgreSQL's, or DATABASE_SSLMODE (or DATABASE_DSN's)", false
	case errors.As(err, &notTLS) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF):
		return "the server at DATABASE_HOST and DATABASE_PORT ended PostgreSQL's handshake: correct DATABASE_PORT " +
			"if it is not PostgreSQL (or DATABASE_DSN's), or read the database's log", false
	case errors.Is(err, errNoAnswer):
		return fmt.Sprintf("the server at DATABASE_HOST and DATABASE_PORT took the connection but did not answer "+
			"PostgreSQL's handshake inside %s: correct DATABASE_PORT if it is not PostgreSQL (or DATABASE_DSN's), "+
			"or read the database's log", connectAttemptTimeout), false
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
	var inner error
	anyLeaf(err, func(leaf error) bool { inner = leaf; return true })
	return fmt.Sprintf("the database connection failed (%T): check DATABASE_HOST, DATABASE_PORT and DATABASE_SSLMODE "+
		"(or DATABASE_DSN) and the database's log", inner), false
}

// Walks err's tree, a join's members in turn, and reports whether match holds for a leaf.
func anyLeaf(err error, match func(error) bool) bool {
	switch wrapped := err.(type) {
	case interface{ Unwrap() []error }:
		for _, member := range wrapped.Unwrap() {
			if anyLeaf(member, match) {
				return true
			}
		}
		return false
	case interface{ Unwrap() error }:
		if inner := wrapped.Unwrap(); inner != nil {
			return anyLeaf(inner, match)
		}
	}
	return match(err)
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

	attempt, cancel := context.WithTimeout(ctx, connectAttemptTimeout)
	defer cancel()
	if err := sqlDB.PingContext(attempt); err != nil {
		_ = sqlDB.Close()
		if attempt.Err() != nil && ctx.Err() == nil {
			return nil, fmt.Errorf("ping postgres: %w", errNoAnswer)
		}
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	return db, nil
}
