package db_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/db"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintf(os.Stderr, "start shared postgres: %v\n", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

// Only a refusal no retry clears stops at once; a database not yet up is tried again until the context ends.
func TestConnectRetriesAFailureARetryCanClear(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, err := db.Connect(ctx, "host=127.0.0.1 port=1 user=fiatless_runtime password=x dbname=fiatless sslmode=disable")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("connect to a closed port: %v, want retries until the context ends", err)
	}
}

// The driver quotes the host, database and time zone as written: a failure to connect names the setting that fixes
// it, and neither the failure nor the log shows what was pasted there.
func TestAFailedConnectNamesTheSettingButNeverItsValue(t *testing.T) {
	parsed, err := pgconn.ParseConfig(testutil.PostgresRoleDSN(t, testutil.NewPostgresDB(t), testutil.PostgresRuntimeRole))
	if err != nil {
		t.Fatal(err)
	}
	const pasted = "zz25pastedkey0123456789abcdef"
	dsn := func(timeZone, host string, port uint16, database string) string {
		return fmt.Sprintf("TimeZone=%s host='%s' port=%d user='%s' password='%s' dbname='%s' sslmode=disable",
			timeZone, host, port, parsed.User, parsed.Password, database)
	}
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	for _, test := range []struct{ name, dsn, want string }{
		{"a host that does not resolve", dsn("UTC", pasted+".invalid", parsed.Port, parsed.Database),
			"DATABASE_HOST (or DATABASE_DSN's host) does not resolve"},
		{"a port nothing listens on", dsn("UTC", parsed.Host, 1, parsed.Database),
			"did not accept a connection (dial tcp"},
		{"a database the server lacks", dsn("UTC", parsed.Host, parsed.Port, pasted), "correct DATABASE_NAME"},
		{"a time zone the server refuses", dsn(pasted, parsed.Host, parsed.Port, parsed.Database),
			"correct DATABASE_DSN's"},
	} {
		t.Run(test.name, func(t *testing.T) {
			logs.Reset()
			handle, err := db.OpenAndPing(context.Background(), test.dsn)
			if err == nil {
				if sqlDB, err := handle.DB(); err == nil {
					_ = sqlDB.Close()
				}
				t.Fatal("the connect succeeded")
			}
			reason, _ := db.ConnectFailure(err, "")
			if strings.Contains(reason, "zz25") || !strings.Contains(reason, test.want) {
				t.Errorf("the failure reads %q, want %q and nothing of the value (driver: %v)", reason, test.want, err)
			}
			if strings.Contains(logs.String(), "zz25") {
				t.Errorf("the log shows the pasted value: %s", logs.String())
			}
		})
	}
}

// Also: a failure logs at ERROR, and a record-not-found miss is not logged at all.
func TestConnectLoggerNeverPrintsBoundParameters(t *testing.T) {
	dsn := testutil.PostgresRoleDSN(t, testutil.NewPostgresDB(t), testutil.PostgresRuntimeRole)

	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	handle, err := db.Connect(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := handle.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})

	const txHash = "0xfeedfacefeedfacefeedfacefeedfacefeedfacefeedfacefeedfacefeedface"
	if err := handle.Exec("INSERT INTO no_such_table (tx_hash) VALUES (?)", txHash).Error; err == nil {
		t.Fatal("the insert into a missing table did not fail")
	}
	logged := logs.String()
	if !strings.Contains(logged, "level=ERROR") || !strings.Contains(logged, "no_such_table") {
		t.Fatalf("failing statement was not logged at ERROR through the process logger: %q", logged)
	}
	if strings.Contains(logged, txHash) {
		t.Fatalf("bound parameter was interpolated into the log: %q", logged)
	}

	logs.Reset()
	var row struct{ N int }
	err = handle.Table("task_health").Select("run_count AS n").
		Where("task_name = ?", "no-such-lane").Take(&row).Error
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("expected a record-not-found miss, got %v", err)
	}
	if logs.Len() != 0 {
		t.Fatalf("a record-not-found miss was logged: %q", logs.String())
	}
}
