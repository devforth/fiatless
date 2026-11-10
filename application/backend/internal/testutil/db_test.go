package testutil

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestADSNValueReachesTheParserAsWritten(t *testing.T) {
	for _, value := range []string{"fiatless", "", "with space", `it's`, `back\slash`, "tab\there"} {
		config, err := pgconn.ParseConfig("host=127.0.0.1 user=u password=" + dsnValue(value) +
			" dbname=" + dsnValue(value) + " sslmode=disable")
		if err != nil {
			t.Errorf("%q: %v", value, err)
		} else if config.Password != value || config.Database != value {
			t.Errorf("%q parsed as password %q, database %q", value, config.Password, config.Database)
		}
	}
}

// On a shared server this binary's databases carry its package and pid, stay apart, and are gone after cleanup.
func TestASharedServerKeepsThisBinarysDatabasesApart(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv(postgresDSNEnv))
	if dsn == "" {
		t.Skip(postgresDSNEnv + " is not set")
	}
	cleanup, err := StartSharedPostgres()
	if err != nil {
		t.Fatal(err)
	}
	prefix := fmt.Sprintf("t_testutil_%d_", os.Getpid())
	name := func(db *gorm.DB) string {
		var current string
		if err := db.Raw("SELECT current_database()").Scan(&current).Error; err != nil {
			t.Fatal(err)
		}
		return current
	}
	t.Run("databases", func(t *testing.T) {
		first, second := NewPostgresDB(t), NewPostgresDB(t)
		if !strings.HasPrefix(name(first), prefix) || name(first) == name(second) {
			t.Fatalf("databases %s and %s, want two named %s...", name(first), name(second), prefix)
		}
		MustExec(t, first, "CREATE TABLE isolation_probe (id int)")
		var seen bool
		if err := second.Raw("SELECT to_regclass('isolation_probe') IS NOT NULL").Scan(&seen).Error; err != nil || seen {
			t.Fatalf("a table made in one test database is seen in another: %t, %v", seen, err)
		}
		t.Run("own server", func(t *testing.T) {
			StartOwnPostgres(t)
			if own := name(NewPostgresDB(t)); !strings.HasPrefix(own, "test_") {
				t.Fatalf("database %s, want one on a container of the test's own", own)
			}
		})
		if back := name(NewPostgresDB(t)); !strings.HasPrefix(back, prefix) {
			t.Fatalf("after the own server, database %s, want the shared server back", back)
		}
	})
	cleanup()

	admin, err := gorm.Open(postgres.Open(dsn), gormConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer closeGorm(admin)
	var left int64
	if err := admin.Raw("SELECT count(*) FROM pg_database WHERE starts_with(datname, ?)", prefix).
		Scan(&left).Error; err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("%d of this binary's databases outlived its cleanup", left)
	}
}
