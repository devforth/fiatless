package testutil

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// This package has no TestMain: a server for one test, and a database on it.
func ownDB(t *testing.T) *gorm.DB {
	t.Helper()
	NeedsPostgres(t)
	cleanup, err := StartSharedPostgres()
	if err != nil {
		t.Fatal(err)
	}
	// First, so it runs after the database's own cleanup.
	t.Cleanup(cleanup)
	return NewPostgresDB(t)
}

// Statistics are the test's alone: autovacuum would analyze a slow test's rows behind its back, and a plan that only
// fresh statistics rescue would pass.
func TestOnlyATestAnalyzesItsDatabase(t *testing.T) {
	var tables, visited int64
	if err := ownDB(t).Raw(`
		SELECT count(*), count(*) FILTER (WHERE NOT COALESCE(reloptions @> ARRAY['autovacuum_enabled=false'], false))
		  FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relkind = 'r'`).
		Row().Scan(&tables, &visited); err != nil {
		t.Fatal(err)
	}
	if tables == 0 || visited != 0 {
		t.Fatalf("autovacuum visits %d of the test database's %d tables, want none of them", visited, tables)
	}
}

// A statement cut at its time limit closes its connection: the next one runs on another, as the same role.
func TestARolesNextStatementOutlivesACutOne(t *testing.T) {
	WithPostgresRole(t, ownDB(t), PostgresRuntimeRole, func(runtime *gorm.DB) {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		if err := runtime.WithContext(ctx).Exec(`SELECT pg_sleep(60)`).Error; err == nil {
			t.Fatal("a minute's statement ended within its 50 ms")
		}
		var role string
		if err := runtime.Raw(`SELECT current_user`).Scan(&role).Error; err != nil || role != PostgresRuntimeRole {
			t.Fatalf("the next statement ran as %q: %v", role, err)
		}
	})
}

// A release the suite does not run on, older than the schema admits.
const otherReleaseImage = "postgres:17.12-alpine3.25@sha256:6317944d81b1119052f9ebacec92ed738d545f44a543ab7898d083f9591db5e5"

// A suite on a server of another release, such as the shared one before its restart, would report that release's
// verdicts as PostgresImage's: it stops at its start.
func TestASuiteStopsAtItsStartOnAServerOfAnotherRelease(t *testing.T) {
	const restart = "scripts/test-postgres.sh stop"
	if _, _, err := useRunningPostgres(StartPostgresRelease(t, otherReleaseImage)); err == nil ||
		!strings.Contains(err.Error(), restart) {
		t.Errorf("a suite on %s: %v, want it refused naming the restart", otherReleaseImage, err)
	}
	major, minor, err := postgresRelease(PostgresImage)
	if err != nil {
		t.Fatal(err)
	}
	if err := sameRelease(major*10000 + minor + 1); err == nil || !strings.Contains(err.Error(), restart) {
		t.Errorf("the next minor release: %v, want it refused naming the restart", err)
	}
}

// Data in swap is data on the disk, and so is a volume the image mounts over the tmpfs.
func TestATestServersDataNeverReachesTheDisk(t *testing.T) {
	ownDB(t)
	servers := map[string]*gorm.DB{"the suites' server": shared.admin}
	for _, image := range []string{PostgresImage, otherReleaseImage} {
		server, err := gorm.Open(postgres.Open(StartPostgresRelease(t, image)), gormConfig())
		if err != nil {
			t.Fatal(err)
		}
		defer closeGorm(server)
		servers[image] = server
	}
	for name, server := range servers {
		var directory, mounts, swap string
		if err := server.Raw(`SELECT current_setting('data_directory'), pg_read_file('/proc/mounts'),
			pg_read_file('/sys/fs/cgroup/memory.swap.max')`).Row().Scan(&directory, &mounts, &swap); err != nil {
			t.Fatal(err)
		}
		data := regexp.MustCompile(`(?m)^\S+ /var/lib/postgresql\S* \S+`).FindAllString(mounts, -1)
		if len(data) != 1 || !strings.HasSuffix(data[0], " tmpfs") || swap != "0\n" ||
			!strings.HasPrefix(directory+"/", strings.Fields(data[0])[1]+"/") {
			t.Errorf("%s keeps %s on %q and may swap %q bytes, want it on one tmpfs and 0", name, directory, data, swap)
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
