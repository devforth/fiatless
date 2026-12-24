package repositories_test

import (
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Tests mutate the fixture's one healthy checkpoint: adding a second would make the lanes ambiguous.
const spendGateCheckpointError = "canonical checkpoint is unavailable"

type spendGateFixture struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	assetID      uuid.UUID
	withdrawalID uuid.UUID
	accountID    uuid.UUID
}

func seedSpendGateFixture(t *testing.T) spendGateFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	account := testutil.CreateOutboundAccount(t, db, fixture, fixture.NativeAssetID)

	withdrawalID := uuid.New()
	if err := db.Exec(`
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id,
			amount, destination_type, destination_address,
			fee_policy, status, requested_by, created_at, updated_at, external_id
		) VALUES (
			?, ?, ?, 1, 'address', 'destination-address',
			'normal', 'queued', 'spend-gate-test', now(), now(), gen_random_uuid()::text
		)
	`, withdrawalID, fixture.BlockchainID,
		fixture.NativeAssetID).Error; err != nil {
		t.Fatalf("seed withdrawal: %v", err)
	}
	return spendGateFixture{
		db: db, blockchainID: fixture.BlockchainID, assetID: fixture.NativeAssetID,
		withdrawalID: withdrawalID, accountID: account.ID,
	}
}

// Never succeeds: an admitted spend still fails the signing-lease guard, so tests assert which refusal.
func (f spendGateFixture) reserve() error {
	return f.db.Exec(`
		INSERT INTO withdrawal_reservations (
			id, withdrawal_id, blockchain_id, chain_asset_id,
			ledger_account_id, purpose, amount, status,
			reservation_token, withdrawal_fencing_token, reserved_by,
			created_at, updated_at
		) VALUES (
			?, ?, ?, ?, ?, 'principal', 1, 'active',
			gen_random_uuid(), 1, 'spend-gate-test', now(), now()
		)
	`, uuid.New(), f.withdrawalID, f.blockchainID,
		f.assetID, f.accountID).Error
}

// Why the API says the queued payout waits: the guard's refusal reads network_unavailable.
func (f spendGateFixture) waitingReason(t *testing.T) string {
	t.Helper()
	record, err := repositoriestest.NewExternalStore(t, f.db).GetWithdrawal(t.Context(), f.withdrawalID)
	if err != nil {
		t.Fatalf("read the payout: %v", err)
	}
	if record.WaitingReason == nil {
		return ""
	}
	return string(*record.WaitingReason)
}

func (f spendGateFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if err := f.db.Exec(query, args...).Error; err != nil {
		t.Fatalf("mutate spend gate fixture: %v", err)
	}
}

func TestSpendGateRefusesACanonicalNetworkWithNoCheckpoint(t *testing.T) {
	t.Parallel()
	fixture := seedSpendGateFixture(t)
	fixture.exec(t, `
		INSERT INTO chain_runtime_identities (
			blockchain_id, namespace, reference, activated_at,
			created_by, change_reason
		) VALUES (?, 'tron', '0xcd8690dc', now(), 'spend-gate-test', 'test')
		ON CONFLICT (blockchain_id) DO NOTHING
	`, fixture.blockchainID)
	fixture.exec(t, `DELETE FROM chain_sync_checkpoints WHERE blockchain_id = ?`,
		fixture.blockchainID)

	// By name: outbound's prepare reads this constraint as a wait, not a failed attempt.
	testutil.RequireRefusal(t, fixture.reserve(), "55000", "reservation_needs_healthy_checkpoint",
		"reserve a payout on a network with no canonical lane")
}

func TestSpendGateRefusesAmbiguousCanonicalLanes(t *testing.T) {
	t.Parallel()
	fixture := seedSpendGateFixture(t)
	fixture.exec(t, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id,
			last_block_hash, allowlist_revision, version,
			observed_position, observed_hash, node_heads_observed_at,
			last_successful_scan_at, scanner_stale, scanner_lag,
			created_at, updated_at
		)
		SELECT gen_random_uuid(), blockchain_id, 'live:tron:canonical:v1',
		       next_position, last_block_id, last_block_hash, allowlist_revision,
		       version, observed_position, observed_hash, node_heads_observed_at,
		       last_successful_scan_at, scanner_stale, scanner_lag, now(), now()
		  FROM chain_sync_checkpoints
		 WHERE blockchain_id = ? AND stream = 'live:evm:canonical:v1'
	`, fixture.blockchainID)

	err := fixture.reserve()
	if err == nil || !strings.Contains(err.Error(), spendGateCheckpointError) {
		t.Fatalf("reservation with two canonical lanes = %v", err)
	}
	if got := fixture.waitingReason(t); got != "network_unavailable" {
		t.Fatalf("the payout two canonical lanes hold waits as %q, want network_unavailable", got)
	}
}

// The guard key-shares the canonical lane while the reservation is written: nothing removes it under the payout.
func TestSpendGateHoldsTheCanonicalLaneWhileTheReservationIsWritten(t *testing.T) {
	t.Parallel()
	fixture := seedSpendGateFixture(t)
	// Fires after the guard, by name, and waits there for the test.
	fixture.exec(t, `
		CREATE FUNCTION test_hold_after_reservation_guard() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			PERFORM pg_advisory_xact_lock_shared(77001);
			RETURN NEW;
		END $$`)
	fixture.exec(t, `
		CREATE TRIGGER withdrawal_reservations_canonical_checkpoint_guard_held BEFORE INSERT ON withdrawal_reservations
		FOR EACH ROW EXECUTE FUNCTION test_hold_after_reservation_guard()`)
	holder := fixture.db.Begin()
	defer holder.Rollback()
	if err := holder.Exec(`SELECT pg_advisory_xact_lock(77001)`).Error; err != nil {
		t.Fatal(err)
	}
	reserved := make(chan error, 1)
	go func() { reserved <- fixture.reserve() }()
	testutil.WaitForLockWait(t, fixture.db, "INSERT INTO withdrawal_reservations")

	err := fixture.db.Exec(`SELECT id FROM chain_sync_checkpoints WHERE blockchain_id = ? FOR UPDATE NOWAIT`,
		fixture.blockchainID).Error
	holder.Rollback()
	if err == nil || !strings.Contains(err.Error(), "55P03") {
		t.Fatalf("locking the lane under a reservation being written answered %v, want lock_not_available", err)
	}
	if err := <-reserved; err == nil || !strings.Contains(err.Error(), spendGateAdmitted) {
		t.Fatalf("the reservation answered %v, want past the gate", err)
	}
}

// Before: a payout an operator's hold on payout sends kept unclaimed read no waiting reason. Now it reads why, as the
// recovery hold's do, and the reason goes once the hold is released.
func TestAPayoutHeldByAnOperatorsHoldOnSendsSaysWhyItWaits(t *testing.T) {
	t.Parallel()
	fixture := seedSpendGateFixture(t)
	before := fixture.waitingReason(t)
	if before == "network_unavailable" {
		t.Fatalf("premise: the fixture's payout already waits as %q", before)
	}
	audit := uuid.New()
	fixture.exec(t, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
		VALUES (?, 'admin_user', 'cli:alice', 'payout_sends.held', 'payout_sends', 'every network', '{}', now())`, audit)
	fixture.exec(t, `INSERT INTO payout_send_holds (held_by, hold_reason, audit_event_id) VALUES ('cli:alice', 'a backup', ?)`,
		audit)
	if got := fixture.waitingReason(t); got != "network_unavailable" {
		t.Fatalf("a payout held by an operator's hold on sends waits as %q, want network_unavailable", got)
	}
	fixture.exec(t, `DELETE FROM payout_send_holds`)
	if got := fixture.waitingReason(t); got != before {
		t.Fatalf("after the release the payout waits as %q, want %q", got, before)
	}
}

// A queued payout holds no lease, and a confirming one names its linked transaction's own hash.
func TestAQueuedPayoutsLeaseAndAnotherTransactionsHashAreRefused(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	insert := func(columns, values string, args ...any) error {
		return db.Exec(`
			INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, amount, destination_type, destination_address,
			                         fee_policy, requested_by, external_id, `+columns+`)
			VALUES (gen_random_uuid(), ?, ?, 1, 'address', 'destination-address', 'normal', 'guard-test',
			        gen_random_uuid()::text, `+values+`)`,
			append([]any{fixture.BlockchainID, fixture.NativeAssetID}, args...)...).Error
	}
	testutil.RequireRefusal(t, insert("status, lease_owner, lease_acquired_at, lease_expires_at",
		"'queued', 'a-worker', now(), now() + interval '1 minute'"),
		"23514", "ck_withdrawals_lease", "queue a payout that holds a signing lease")

	policyID, required := uuid.New(), int64(2)
	testutil.CreateConfirmationPolicy(t, db, policyID, fixture.BlockchainID, 1, &required)
	transaction := testutil.NewDetectedCountTransaction(fixture.BlockchainID, policyID, 1, required, "linked-hash")
	if err := db.Omit(clause.Associations).Create(&transaction).Error; err != nil {
		t.Fatalf("create the linked transaction: %v", err)
	}
	testutil.MustExec(t, db, `
		INSERT INTO ledger_chain_transaction_roles (chain_transaction_id, blockchain_id, role)
		VALUES (?, ?, 'withdrawal')`, transaction.ID, fixture.BlockchainID)
	confirming := func(hash string) error {
		return insert("status, next_attempt_at, broadcast_at, chain_transaction_id, tx_hash",
			"'confirming', NULL, now(), ?, ?", transaction.ID, hash)
	}
	testutil.RequireRefusal(t, confirming("another-hash"), "23514",
		"withdrawal transaction hash differs from linked chain transaction", "link a payout to a transaction with another hash")
	if err := confirming("linked-hash"); err != nil {
		t.Fatalf("link a payout to the transaction with its hash: %v", err)
	}
}

// A consumed hold as its row alone, settled by an operator's debit: how a payout settles is the lanes' to prove.
func consumeBalanceReservation(
	t *testing.T,
	db *gorm.DB,
	fixture testutil.OutboundAssetFixture,
	account models.LedgerAccount,
	amount string,
) {
	t.Helper()
	settlement := debitOutboundAdjustment(t, db, account, amount)
	withdrawal := testutil.CreateOutboundWithdrawal(t, db, fixture, account.ChainAssetID, amount)
	testutil.MustExec(t, db, `ALTER TABLE withdrawal_reservations DISABLE TRIGGER USER`)
	testutil.MustExec(t, db, `
		INSERT INTO withdrawal_reservations (id, withdrawal_id, ledger_account_id, blockchain_id, chain_asset_id, purpose,
		    amount, status, withdrawal_fencing_token, reservation_token, reserved_by, settlement_posting_id, terminal_at)
		SELECT gen_random_uuid(), ?, ledger_account_id, blockchain_id, chain_asset_id, 'principal',
		       amount, 'consumed', 1, gen_random_uuid(), 'balance-test', id, now()
		  FROM ledger_postings WHERE id = ?`, withdrawal.ID, settlement.ID)
	testutil.MustExec(t, db, `ALTER TABLE withdrawal_reservations ENABLE TRIGGER USER`)
}
