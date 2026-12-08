package migrate

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
)

// Drift is how the definitions a database recorded in schema_definitions differ from those a set ships, by path under
// definitions/.
type Drift struct {
	Missing, Changed, Unknown []string
	// No schema_definitions: a database fiatless migrate did not build, so nothing to compare.
	Unrecorded bool
	// Its schema is at a newer version than the set's: a rollback to this binary, whose migrate job leaves the newer
	// definitions in place to serve it (Up).
	Ahead bool
}

// Refuses reports a definition the set ships that the database lacks or holds as another text: a binary of the set
// would run its rules on what it does not ship.
func (d Drift) Refuses() bool {
	return !d.Unrecorded && !d.Ahead && len(d.Missing)+len(d.Changed) > 0
}

func (d Drift) String() string {
	var parts []string
	for _, group := range []struct {
		what  string
		paths []string
	}{{"missing", d.Missing}, {"another text", d.Changed}, {"not shipped", d.Unknown}} {
		if len(group.paths) > 0 {
			parts = append(parts, group.what+": "+strings.Join(group.paths, ", "))
		}
	}
	return strings.Join(parts, "; ")
}

// Querier is what Check reads with: database/sql's DB, Conn or Tx.
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Check compares the database's schema_definitions with the set's definitions, name and checksum.
func (s Set) Check(ctx context.Context, db Querier) (Drift, error) {
	var drift Drift
	var versioned bool
	if err := db.QueryRowContext(ctx, `SELECT to_regclass('public.schema_definitions') IS NULL,
		to_regclass('public.schema_migrations') IS NOT NULL`).Scan(&drift.Unrecorded, &versioned); err != nil {
		return drift, fmt.Errorf("look for schema_definitions: %w", err)
	}
	if versioned {
		var version int64
		if err := db.QueryRowContext(ctx, `SELECT COALESCE(max(version), -1) FROM public.schema_migrations`).
			Scan(&version); err != nil {
			return drift, fmt.Errorf("read the schema version: %w", err)
		}
		drift.Ahead = version > s.head()
	}
	if drift.Unrecorded {
		return drift, nil
	}
	rows, err := db.QueryContext(ctx, `SELECT name, checksum FROM public.schema_definitions`)
	if err != nil {
		return drift, fmt.Errorf("read schema_definitions: %w", err)
	}
	defer rows.Close()
	recorded := map[string]string{}
	for rows.Next() {
		var name, checksum string
		if err := rows.Scan(&name, &checksum); err != nil {
			return drift, fmt.Errorf("read schema_definitions: %w", err)
		}
		recorded[name] = checksum
	}
	if err := rows.Err(); err != nil {
		return drift, fmt.Errorf("read schema_definitions: %w", err)
	}
	for _, definition := range s.Definitions {
		switch checksum, ok := recorded[definition.Path]; {
		case !ok:
			drift.Missing = append(drift.Missing, definition.Path)
		case checksum != definition.Checksum:
			drift.Changed = append(drift.Changed, definition.Path)
		}
		delete(recorded, definition.Path)
	}
	for name := range recorded {
		drift.Unknown = append(drift.Unknown, name)
	}
	slices.Sort(drift.Unknown)
	return drift, nil
}
