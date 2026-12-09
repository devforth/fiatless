package testutil

import (
	"os"
	"testing"

	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/migrate"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
)

// InstallSchemaDefinitions records the shipped definitions as fiatless migrate does once it applied them, after edit
// changes the record: the template drops the table, so a test of the api's comparison puts it back.
func InstallSchemaDefinitions(t *testing.T, db *gorm.DB, edit func(recorded map[string]string)) {
	t.Helper()
	dir, err := migrationsDir()
	if err != nil {
		t.Fatal(err)
	}
	shipped, err := migrate.Load(os.DirFS(dir))
	if err != nil {
		t.Fatal(err)
	}
	recorded := make(map[string]string, len(shipped.Definitions))
	for _, definition := range shipped.Definitions {
		recorded[definition.Path] = definition.Checksum
	}
	edit(recorded)
	// As migration 209 makes and grants it.
	MustExec(t, db, `CREATE TABLE IF NOT EXISTS public.schema_definitions (
		name text PRIMARY KEY, checksum text NOT NULL, applied_at timestamptz NOT NULL DEFAULT now())`)
	MustExec(t, db, `GRANT SELECT ON public.schema_definitions TO `+PostgresRuntimeRole)
	MustExec(t, db, `TRUNCATE public.schema_definitions`)
	var names, checksums []string
	for name, checksum := range recorded {
		names, checksums = append(names, name), append(checksums, checksum)
	}
	MustExec(t, db, `INSERT INTO public.schema_definitions (name, checksum) SELECT * FROM unnest(?::text[], ?::text[])`,
		sqlfrag.TextArray(names), sqlfrag.TextArray(checksums))
}
