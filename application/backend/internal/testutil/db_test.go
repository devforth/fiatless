package testutil

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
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

// A suite on a server of another release, such as the shared one before its restart, would report that release's
// verdicts as PostgresImage's: only PostgresImage's own release is served.
func TestATestServerOfAnotherReleaseIsRefused(t *testing.T) {
	major, minor, err := postgresRelease(PostgresImage)
	if err != nil || major < oldestAdmittedPostgresMajor {
		t.Fatalf("%s reads as release %d.%d (%v)", PostgresImage, major, minor, err)
	}
	if err := sameRelease(major*10000 + minor); err != nil {
		t.Fatalf("PostgresImage's own release: %v", err)
	}
	for _, version := range []int{(major-1)*10000 + minor, major*10000 + minor + 1, (major+1)*10000 + minor} {
		if err := sameRelease(version); err == nil || !strings.Contains(err.Error(), "scripts/test-postgres.sh stop") {
			t.Errorf("server_version_num %d: %v, want a refusal naming the restart", version, err)
		}
	}
}

// A release the suite does not run on, older than the schema admits, which the pin rules allow a test.
const otherReleaseImage = "postgres:17.12-alpine3.25@sha256:6317944d81b1119052f9ebacec92ed738d545f44a543ab7898d083f9591db5e5"

// Pointed at a server of another release, a suite stops at its start and makes nothing there.
func TestASuiteStopsAtItsStartOnAServerOfAnotherRelease(t *testing.T) {
	NeedsPostgres(t)
	ctx := context.Background()
	container, err := tcpostgres.Run(ctx, otherReleaseImage, tcpostgres.WithDatabase(adminDBName),
		tcpostgres.WithUsername(testDBUser), tcpostgres.WithPassword(testDBPassword),
		InMemory(otherReleaseImage),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").
			WithOccurrence(2).WithStartupTimeout(60*time.Second)))
	if err != nil {
		t.Fatalf("start %s: %v", otherReleaseImage, err)
	}
	t.Cleanup(func() { _ = container.Terminate(context.Background()) })
	dsn, err := container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := useRunningPostgres(dsn); err == nil || !strings.Contains(err.Error(), "scripts/test-postgres.sh stop") {
		t.Fatalf("a suite on %s: %v, want it refused naming the restart", otherReleaseImage, err)
	}
	server, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer closeGorm(server)
	var made int
	if err := server.Raw(`SELECT (SELECT count(*) FROM pg_roles WHERE rolname = ?) +
		(SELECT count(*) FROM pg_database WHERE datname LIKE 't\_%')`, PostgresSchemaOwner).Scan(&made).Error; err != nil || made != 0 {
		t.Fatalf("the refused suite left %d roles and databases (%v), want none", made, err)
	}
}

// Data in swap is data on the disk, and so is a volume the image mounts over the tmpfs.
func TestATestServersDataNeverReachesTheDisk(t *testing.T) {
	for _, image := range []string{PostgresImage, otherReleaseImage} {
		server, err := gorm.Open(postgres.Open(StartPostgresRelease(t, image)), gormConfig())
		if err != nil {
			t.Fatal(err)
		}
		defer closeGorm(server)
		var mounts, swap string
		if err := server.Raw(`SELECT pg_read_file('/proc/mounts'), pg_read_file('/sys/fs/cgroup/memory.swap.max')`).
			Row().Scan(&mounts, &swap); err != nil {
			t.Fatal(err)
		}
		data := regexp.MustCompile(`(?m)^\S+ /var/lib/postgresql\S* \S+`).FindAllString(mounts, -1)
		if len(data) != 1 || !strings.HasSuffix(data[0], " tmpfs") || swap != "0\n" {
			t.Errorf("%s keeps its data on %q and may swap %q bytes, want one tmpfs and 0", image, data, swap)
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
