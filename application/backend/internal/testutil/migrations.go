package testutil

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/jackc/pgx/v5"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/migrate"
)

// The schema as a deploy's fiatless migrate builds it, less the runner's bookkeeping: tests write their own version
// row, and no test reads which definitions were applied. The test server takes no TLS, so the connection is this one's.
func applyMigrations(db *gorm.DB, dsn string) error {
	dir, err := migrationsDir()
	if err != nil {
		return err
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return fmt.Errorf("connect to the template: %w", err)
	}
	defer conn.Close(ctx)
	var out bytes.Buffer
	if err := migrate.Up(ctx, conn, os.DirFS(dir), &out); err != nil {
		return fmt.Errorf("fiatless migrate: %w\n%s", err, out.String())
	}
	return db.Exec(`TRUNCATE public.schema_migrations; DROP TABLE IF EXISTS public.schema_definitions`).Error
}

const MigrationsDirEnv = "FIATLESS_MIGRATIONS_DIR"

func migrationsDir() (string, error) {
	dir := strings.TrimSpace(os.Getenv(MigrationsDirEnv))
	if dir == "" {
		base, err := backendDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(base, "migrations")
	}
	info, err := os.Stat(dir)
	if err != nil {
		return "", fmt.Errorf("migrations directory %q is not accessible: %w", dir, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("migrations path %q is not a directory", dir)
	}
	return dir, nil
}
