package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/gorilla/mux"
	"gorm.io/gorm"
)

const readinessTimeout = 2 * time.Second

// requiredSchemaCapabilityQuery proves that the runtime role can resolve the
// migration-26 nonce-lane contract required by this binary. It deliberately
// reads no money data.
const requiredSchemaCapabilityQuery = `
SELECT count(*)
  FROM (
        SELECT nonce_state_id, blockchain_id, address, owner_kind, owner_id
          FROM public.active_evm_nonce_lanes
         LIMIT 0
  ) AS required_schema`

type readinessCheck func(context.Context) error

func registerHealthRoutes(router *mux.Router, ready readinessCheck) {
	router.HandleFunc("/livez", func(w http.ResponseWriter, _ *http.Request) {
		writeHealthResponse(w, http.StatusOK, "ok\n")
	}).Methods(http.MethodGet)

	router.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), readinessTimeout)
		defer cancel()
		if ready == nil || ready(ctx) != nil {
			writeHealthResponse(w, http.StatusServiceUnavailable, "not ready\n")
			return
		}
		writeHealthResponse(w, http.StatusOK, "ok\n")
	}).Methods(http.MethodGet)
}

func databaseReadinessCheck(db *gorm.DB) readinessCheck {
	if db == nil {
		return func(context.Context) error { return errors.New("database is unavailable") }
	}
	sqlDB, err := db.DB()
	if err != nil {
		return func(context.Context) error {
			return fmt.Errorf("database pool is unavailable: %w", err)
		}
	}
	return func(ctx context.Context) error {
		var one int
		if err := sqlDB.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil {
			return fmt.Errorf("database readiness query: %w", err)
		}
		var rows int
		if err := sqlDB.QueryRowContext(ctx, requiredSchemaCapabilityQuery).Scan(&rows); err != nil {
			return fmt.Errorf("required schema capability: %w", err)
		}
		return nil
	}
}

func writeHealthResponse(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}
