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

	"gorm.io/gorm"

	"fiatless/internal/db"
	"fiatless/internal/testutil"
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
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := db.Connect(ctx, "host=127.0.0.1 port=1 user=fiatless_runtime password=x dbname=fiatless sslmode=disable")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("connect to a closed port: %v, want retries until the context ends", err)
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
