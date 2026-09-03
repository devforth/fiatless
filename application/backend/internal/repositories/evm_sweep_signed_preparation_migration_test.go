package repositories_test

import (
	"testing"

	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

// TestEVMSweepSignedPreparationMigration26KeepsCrossFamilyRowsPrivate proves
// cross-family serialization does not expose either family's raw money evidence
// to the other production identity. Both identities receive the bounded active
// lane projection instead.
func TestEVMSweepSignedPreparationMigration26KeepsCrossFamilyRowsPrivate(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole,
		func(runtime *gorm.DB) {
			var count int64
			if err := runtime.Raw(
				`SELECT count(*) FROM evm_sweep_nonce_allocations`,
			).Scan(&count).Error; postgresCode(err) != "42501" {
				t.Fatalf("runtime raw sweep-allocation read error = %v, want 42501", err)
			}
			if err := runtime.Raw(
				`SELECT count(*) FROM active_evm_nonce_lanes`,
			).Scan(&count).Error; err != nil {
				t.Fatalf("runtime cannot read bounded active nonce lanes: %v", err)
			}
		})

	testutil.WithPostgresRole(t, db, testutil.PostgresSweepWriter,
		func(writer *gorm.DB) {
			var count int64
			if err := writer.Raw(
				`SELECT count(*) FROM evm_nonce_allocations`,
			).Scan(&count).Error; postgresCode(err) != "42501" {
				t.Fatalf("sweep-writer raw withdrawal-allocation read error = %v, want 42501", err)
			}
			if err := writer.Raw(
				`SELECT count(*) FROM active_evm_nonce_lanes`,
			).Scan(&count).Error; err != nil {
				t.Fatalf("sweep writer cannot read bounded active nonce lanes: %v", err)
			}
		})
}
