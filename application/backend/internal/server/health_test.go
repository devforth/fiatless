package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"fiatless/internal/testutil"

	"github.com/gorilla/mux"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestHealthRoutes(t *testing.T) {
	var readinessCalls int
	router := mux.NewRouter()
	registerHealthRoutes(router, func(context.Context) error {
		readinessCalls++
		return nil
	})

	live := httptest.NewRecorder()
	router.ServeHTTP(live, httptest.NewRequest(http.MethodGet, "/livez", nil))
	if live.Code != http.StatusOK || live.Body.String() != "ok\n" {
		t.Fatalf("live response = %d %q", live.Code, live.Body.String())
	}
	if readinessCalls != 0 {
		t.Fatal("liveness consulted readiness dependencies")
	}

	ready := httptest.NewRecorder()
	router.ServeHTTP(ready, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if ready.Code != http.StatusOK || ready.Body.String() != "ok\n" {
		t.Fatalf("ready response = %d %q", ready.Code, ready.Body.String())
	}
	if readinessCalls != 1 {
		t.Fatalf("readiness calls = %d, want 1", readinessCalls)
	}
	for name, response := range map[string]*httptest.ResponseRecorder{
		"live":  live,
		"ready": ready,
	} {
		if response.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s Cache-Control = %q", name, response.Header().Get("Cache-Control"))
		}
	}
}

func TestReadinessFailsClosed(t *testing.T) {
	tests := []struct {
		name  string
		check readinessCheck
	}{
		{name: "missing check"},
		{name: "failed check", check: func(context.Context) error { return errors.New("database down") }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			router := mux.NewRouter()
			registerHealthRoutes(router, test.check)
			response := httptest.NewRecorder()

			router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/readyz", nil))

			if response.Code != http.StatusServiceUnavailable || response.Body.String() != "not ready\n" {
				t.Fatalf("response = %d %q", response.Code, response.Body.String())
			}
		})
	}
}

func TestDatabaseReadinessRequiresDatabaseAndSchemaCapability(t *testing.T) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()

	t.Run("healthy runtime connection", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		runtimeDB := openRuntimeDatabase(t, db)
		if err := databaseReadinessCheck(runtimeDB)(context.Background()); err != nil {
			t.Fatalf("readiness check: %v", err)
		}
	})

	t.Run("required migration capability missing", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		if err := db.Exec("DROP VIEW public.active_evm_nonce_lanes").Error; err != nil {
			t.Fatalf("remove required schema capability: %v", err)
		}
		runtimeDB := openRuntimeDatabase(t, db)
		if err := databaseReadinessCheck(runtimeDB)(context.Background()); err == nil {
			t.Fatal("readiness accepted a database missing the required schema capability")
		}
	})

	t.Run("database down", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		runtimeDB := openRuntimeDatabase(t, db)
		sqlDB, err := runtimeDB.DB()
		if err != nil {
			t.Fatalf("runtime pool: %v", err)
		}
		if err := sqlDB.Close(); err != nil {
			t.Fatalf("close runtime pool: %v", err)
		}
		if err := databaseReadinessCheck(runtimeDB)(context.Background()); err == nil {
			t.Fatal("readiness accepted a closed database")
		}
	})
}

func openRuntimeDatabase(t *testing.T, ownerDB *gorm.DB) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(
		postgres.Open(testutil.PostgresRoleDSN(t, ownerDB, testutil.PostgresRuntimeRole)),
		&gorm.Config{},
	)
	if err != nil {
		t.Fatalf("open runtime database: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}
