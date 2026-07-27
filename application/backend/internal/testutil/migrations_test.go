package testutil

import (
	"reflect"
	"testing"
)

func TestSortMigrationNamesUsesNumericVersions(t *testing.T) {
	t.Parallel()

	names := []string{
		"10_add_outbox.up.sql",
		"2_create_wallet_sync_cursors.up.sql",
		"1_create_tables.up.sql",
	}
	if err := sortMigrationNames(names); err != nil {
		t.Fatalf("sortMigrationNames: %v", err)
	}

	want := []string{
		"1_create_tables.up.sql",
		"2_create_wallet_sync_cursors.up.sql",
		"10_add_outbox.up.sql",
	}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("migration order = %v, want %v", names, want)
	}
}

func TestSortMigrationNamesRejectsInvalidVersion(t *testing.T) {
	t.Parallel()

	if err := sortMigrationNames([]string{"latest_schema.up.sql"}); err == nil {
		t.Fatal("sortMigrationNames unexpectedly accepted a non-numeric version")
	}
}

func TestSortMigrationNamesRejectsDuplicateVersion(t *testing.T) {
	t.Parallel()

	err := sortMigrationNames([]string{
		"3_add_assets.up.sql",
		"3_add_events.up.sql",
	})
	if err == nil {
		t.Fatal("sortMigrationNames unexpectedly accepted duplicate versions")
	}
}
