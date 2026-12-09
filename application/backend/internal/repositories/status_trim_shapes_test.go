package repositories_test

import (
	"context"
	"errors"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

// A customer address is written active with its address in one transaction: no queue, no address to come.
func TestACustomerAddressIsWrittenActiveWithItsAddress(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	networkID, _ := seedChainEventFoundationParents(t, db)
	walletID := uuid.New()
	address, err := testutil.DepositAddresses(networkID, "shape-")(context.Background(), db, walletID)
	if err != nil {
		t.Fatal(err)
	}
	insert := func(status string, wallet any) error {
		return db.Exec(`INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id, actual_address_type, address,
			status, requested_by) VALUES (?, ?, ?, 'shape-customer', 'xrpl_classic', ?, ?, 'shape-test')`,
			uuid.New(), networkID, wallet, address, status).Error
	}
	var refused *pgconn.PgError
	if err := insert("queued", walletID); !errors.As(err, &refused) || refused.ConstraintName != "ck_deposit_wallets_status" {
		t.Fatalf("a queued customer address: %v, want ck_deposit_wallets_status", err)
	}
	if err := insert("active", nil); !errors.As(err, &refused) || refused.Code != "23502" || refused.ColumnName != "wallet_id" {
		t.Fatalf("a customer address without its wallet: %v, want the NOT NULL of wallet_id", err)
	}
	if err := insert("active", walletID); err != nil {
		t.Fatalf("control: an active customer address with its wallet: %v", err)
	}
}

// A scanned block is canonical or orphaned, with its parent and time.
func TestABlockCarriesItsParentAndTime(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	networkID, _ := seedChainEventFoundationParents(t, db)
	insert := func(status string, parent, at any) error {
		return db.Exec(`INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
			VALUES (?, ?, 7, ?, ?, ?, ?)`, uuid.New(), networkID, uuid.NewString(), parent, at, status).Error
	}
	var refused *pgconn.PgError
	for _, column := range []string{"parent_hash", "block_time"} {
		parent, at := any("parent"), any("2026-12-01T00:00:00Z")
		if column == "parent_hash" {
			parent = nil
		} else {
			at = nil
		}
		if err := insert("canonical", parent, at); !errors.As(err, &refused) || refused.Code != "23502" ||
			refused.ColumnName != column {
			t.Fatalf("a block without its %s: %v, want its NOT NULL", column, err)
		}
	}
	if err := insert("skipped", "parent", "2026-12-01T00:00:00Z"); !errors.As(err, &refused) ||
		refused.ConstraintName != "ck_chain_blocks_status" {
		t.Fatalf("a skipped block: %v, want ck_chain_blocks_status", err)
	}
	if err := insert("orphaned", "parent", "2026-12-01T00:00:00Z"); err != nil {
		t.Fatalf("control: an orphaned block with its parent and time: %v", err)
	}
}

// A recovery is accepted after it was opened; its actor and reason are its audit row's.
func TestARecoveryIsAcceptedAfterItOpened(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	audit, hold := uuid.New(), uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
		VALUES (?, 'admin_user', 'cli:shape-test', 'recovery.opened', 'recovery_hold', ?, '{}', now())`, audit, hold.String())
	testutil.MustExec(t, db, `
		INSERT INTO recovery_holds (id, cause, restored_through, opened_by, open_reason, open_audit_event_id)
		VALUES (?, 'declared', now(), 'cli:shape-test', 'a test restore', ?)`, hold, audit)
	var refused *pgconn.PgError
	err := db.Exec(`UPDATE recovery_holds SET accepted_at = opened_at - interval '1 second' WHERE id = ?`, hold).Error
	if !errors.As(err, &refused) || refused.ConstraintName != "ck_recovery_holds_acceptance" {
		t.Fatalf("an acceptance before the opening: %v, want ck_recovery_holds_acceptance", err)
	}
	if err := db.Exec(`UPDATE recovery_holds SET accepted_at = clock_timestamp() WHERE id = ?`, hold).Error; err != nil {
		t.Fatalf("control: an acceptance after the opening: %v", err)
	}
}
