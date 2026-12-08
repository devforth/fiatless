package migrate

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strconv"

	"github.com/jackc/pgx/v5"
)

const usage = `usage: fiatless migrate -database <url> [-path <dir>] [up | down <n> | down -all | force <version> | version]

up, the default, applies each migration the database lacks, then each definition whose file changed or whose object
is gone, and drops a definition no longer shipped. down rolls migrations back, for proofs and development: production
moves forward. force records a version as clean and runs nothing. version prints the recorded one.
`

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
	database := set.String("database", "", "the schema owner's PostgreSQL URL, or key=value connection string")
	dir := set.String("path", "", "a migrations directory to apply in place of the one this binary was built with")
	if err := set.Parse(args); err != nil {
		return err
	}
	run, err := parseCommand(set.Args())
	if err != nil {
		set.Usage()
		return err
	}
	if *database == "" {
		set.Usage()
		return errors.New("fiatless migrate needs -database, the schema owner's PostgreSQL URL")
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
		return errors.New("-database is not a PostgreSQL URL or key=value connection string")
	}
	conn, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		return fmt.Errorf("connect to the database: %w", err)
	}
	defer conn.Close(context.WithoutCancel(ctx))
	if _, err := conn.Exec(ctx, ServerFloor); err != nil {
		return fmt.Errorf("nothing applied: %w", err)
	}
	return run(ctx, &runner{conn: conn, out: out}, migrations)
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
