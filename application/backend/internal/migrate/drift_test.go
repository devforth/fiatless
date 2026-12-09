package migrate_test

import (
	"context"
	"database/sql"
	"slices"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/devforth/fiatless/application/backend/internal/migrate"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

const (
	answerOne = `CREATE OR REPLACE FUNCTION public.answer() RETURNS int LANGUAGE sql AS 'SELECT 1';`
	answerTwo = `CREATE OR REPLACE FUNCTION public.answer() RETURNS int LANGUAGE sql AS 'SELECT 2';`
	idsView   = `CREATE OR REPLACE VIEW public.a_ids AS SELECT id FROM public.a;`
)

func checked(t *testing.T, dsn string, shipped migrate.Set) migrate.Drift {
	t.Helper()
	pool, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	drift, err := shipped.Check(context.Background(), pool)
	if err != nil {
		t.Fatalf("check the definitions: %v", err)
	}
	return drift
}

func loaded(t *testing.T, pairs ...string) migrate.Set {
	t.Helper()
	set, err := migrate.Load(with(twoTables, pairs...))
	if err != nil {
		t.Fatal(err)
	}
	return set
}

// What a binary ships against what fiatless migrate recorded: one missing or of another text refuses, one the binary
// does not ship is named and refuses nothing, and a database no runner recorded or a newer schema refuses nothing.
func TestCheckComparesTheRecordedDefinitionsWithTheShippedOnes(t *testing.T) {
	t.Parallel()
	dsn := testutil.NewEmptyPostgresDatabase(t)
	shipped := loaded(t, "definitions/functions/answer.sql", answerOne, "definitions/views/a_ids.sql", idsView)
	if drift := checked(t, dsn, shipped); !drift.Unrecorded || drift.Refuses() {
		t.Fatalf("a database no runner recorded: %+v, want unrecorded and nothing refused", drift)
	}
	mustMigrate(t, dsn, with(twoTables, "definitions/functions/answer.sql", answerOne,
		"definitions/views/a_ids.sql", idsView))
	if drift := checked(t, dsn, shipped); drift.Refuses() || drift.String() != "" || drift.Unrecorded || drift.Ahead {
		t.Fatalf("the definitions the runner applied: %+v, want no drift", drift)
	}

	for _, testCase := range []struct {
		name    string
		binary  migrate.Set
		refuses bool
		says    string
	}{
		{name: "another text", binary: loaded(t, "definitions/functions/answer.sql", answerTwo,
			"definitions/views/a_ids.sql", idsView), refuses: true, says: "another text: functions/answer.sql"},
		{name: "missing", binary: loaded(t, "definitions/functions/answer.sql", answerOne,
			"definitions/views/a_ids.sql", idsView, "definitions/views/b_ids.sql",
			`CREATE OR REPLACE VIEW public.b_ids AS SELECT id FROM public.b;`), refuses: true,
			says: "missing: views/b_ids.sql"},
		{name: "not shipped", binary: loaded(t, "definitions/functions/answer.sql", answerOne),
			says: "not shipped: views/a_ids.sql"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			drift := checked(t, dsn, testCase.binary)
			if drift.Refuses() != testCase.refuses || drift.String() != testCase.says {
				t.Fatalf("drift = %+v (%q), want refuses=%t naming %q", drift, drift, testCase.refuses, testCase.says)
			}
		})
	}

	// A rollback: the newer release's definitions stay to serve this binary, whose migrate job left them.
	exec(t, dsn, `UPDATE public.schema_migrations SET version = 3`)
	older := loaded(t, "definitions/functions/answer.sql", answerTwo)
	if drift := checked(t, dsn, older); !drift.Ahead || drift.Refuses() ||
		!slices.Equal(drift.Changed, []string{"functions/answer.sql"}) {
		t.Fatalf("a schema newer than the binary: %+v, want it named and nothing refused", drift)
	}
}
