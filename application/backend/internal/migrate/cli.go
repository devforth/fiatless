package migrate

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/devforth/fiatless/application/backend/internal/db"
)

const usage = `usage: fiatless migrate [-database <url>] [-path <dir>] [up | down <n> | down -all | force <version> | version]

up, the default, applies each migration the database lacks, then each definition whose file changed or whose object
is gone, and drops a definition no longer shipped. down rolls migrations back, for proofs and development: production
moves forward. force records a version as clean and runs nothing. version prints the recorded one.

With -database left out, the URL is FIATLESS_MIGRATION_DATABASE_URL, or the file FIATLESS_MIGRATION_DATABASE_URL_FILE
names: every account on the host reads a process's arguments.
`

// The schema owner's URL when -database is left out, as the api reads DATABASE_DSN.
const DatabaseSetting = "FIATLESS_MIGRATION_DATABASE_URL"

// ServerFloor refuses a server older than PostgreSQL 19, the oldest fiatless runs on, with the SQLSTATE the
// baseline's own check raises. fiatless migrate runs it before anything else, and the api at its start.
const ServerFloor = `DO $floor$
BEGIN
    IF current_setting('server_version_num')::integer < 190000 THEN
        RAISE EXCEPTION 'fiatless needs PostgreSQL 19 or newer, got %', current_setting('server_version')
            USING ERRCODE = '0A000';
    END IF;
END;
$floor$`

// Main runs fiatless migrate on args, the words after it; embedded is the migrations directory the binary ships.
func Main(ctx context.Context, embedded fs.FS, out io.Writer, args []string) error {
	set := flag.NewFlagSet("migrate", flag.ContinueOnError)
	set.SetOutput(out)
	set.Usage = func() {
		fmt.Fprint(out, usage)
		set.PrintDefaults()
	}
	database := set.String("database", "", "the schema owner's PostgreSQL URL, or key=value connection string, "+
		"with sslmode=verify-full or a unix socket")
	dir := set.String("path", "", "a migrations directory to apply in place of the one this binary was built with")
	if err := set.Parse(args); err != nil {
		return err
	}
	run, err := parseCommand(set.Args())
	if err != nil {
		set.Usage()
		return err
	}
	setting := "-database"
	if *database == "" {
		*database, setting = os.Getenv(DatabaseSetting), DatabaseSetting
	}
	if *database == "" {
		set.Usage()
		return errors.New("fiatless migrate needs the schema owner's PostgreSQL URL: " + DatabaseSetting +
			" or its _FILE, or -database")
	}
	source := embedded
	if *dir != "" {
		source = os.DirFS(*dir)
	}
	migrations, err := Load(source)
	if err != nil {
		return err
	}
	// Never echoed: the value may hold a password, and a parse error can quote it.
	config, err := pgx.ParseConfig(*database)
	if err != nil {
		// pgx reads the sslrootcert, sslcert and sslkey files while it parses.
		return errors.New("the schema owner's URL is not a PostgreSQL URL or key=value connection string, or names " +
			"an sslrootcert, sslcert or sslkey file fiatless cannot read")
	}
	// As the api admits its own: the schema owner's session can rewrite every rule of the schema.
	if !verifiedTLS(config.Host, config.Port, config.TLSConfig) {
		return errors.New("the database connection must use sslmode=verify-full, or a unix socket")
	}
	for _, fallback := range config.Fallbacks {
		if !verifiedTLS(fallback.Host, fallback.Port, fallback.TLSConfig) {
			return errors.New("the database connection fallbacks must use sslmode=verify-full, or a unix socket")
		}
	}
	conn, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		reason, _ := db.ConnectFailure(err, setting)
		return errors.New("connect to the database: " + reason)
	}
	defer conn.Close(context.WithoutCancel(ctx))
	return apply(ctx, conn, out, migrations, run)
}

// Up applies fsys's migrations and definitions over conn as fiatless migrate up does, for a caller that opened the
// schema owner's connection itself.
func Up(ctx context.Context, conn *pgx.Conn, fsys fs.FS, out io.Writer) error {
	migrations, err := Load(fsys)
	if err != nil {
		return err
	}
	return apply(ctx, conn, out, migrations, func(ctx context.Context, r *runner, set Set) error { return r.up(ctx, set) })
}

func apply(ctx context.Context, conn *pgx.Conn, out io.Writer, migrations Set, run action) error {
	if _, err := conn.Exec(ctx, ServerFloor); err != nil {
		return fmt.Errorf("nothing applied: %w", err)
	}
	return run(ctx, &runner{conn: conn, out: out}, migrations)
}

// A unix socket never leaves the host, so it needs no TLS (internal/config's rule for the api).
func verifiedTLS(host string, port uint16, config *tls.Config) bool {
	if network, _ := pgconn.NetworkAddress(host, port); network == "unix" {
		return true
	}
	return config != nil && !config.InsecureSkipVerify && config.ServerName != ""
}

type action func(context.Context, *runner, Set) error

func parseCommand(words []string) (action, error) {
	switch {
	case len(words) == 0 || len(words) == 1 && words[0] == "up":
		return func(ctx context.Context, r *runner, set Set) error { return r.up(ctx, set) }, nil
	case len(words) == 1 && words[0] == "version":
		return func(ctx context.Context, r *runner, _ Set) error { return r.printVersion(ctx) }, nil
	case len(words) == 2 && words[0] == "down" && words[1] == "-all":
		return func(ctx context.Context, r *runner, set Set) error { return r.down(ctx, set, 0) }, nil
	case len(words) == 2 && words[0] == "down":
		count, err := strconv.Atoi(words[1])
		if err != nil || count < 1 {
			return nil, fmt.Errorf("down takes a count of migrations from 1, or -all: %q", words[1])
		}
		return func(ctx context.Context, r *runner, set Set) error { return r.down(ctx, set, count) }, nil
	case len(words) == 2 && words[0] == "force":
		version, err := strconv.ParseInt(words[1], 10, 64)
		if err != nil || version < nilVersion {
			return nil, fmt.Errorf("force takes a version, or -1 for none: %q", words[1])
		}
		return func(ctx context.Context, r *runner, _ Set) error { return r.force(ctx, version) }, nil
	}
	return nil, fmt.Errorf("unknown migrate command %q", words)
}
