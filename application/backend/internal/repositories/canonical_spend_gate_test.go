package repositories_test

import (
	"strings"
	"testing"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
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
	fixture := seedOutboundAssetFixture(t, db)
	account := createOutboundAccount(t, db, fixture, fixture.NativeAssetID)

	withdrawalID := uuid.New()
	if err := db.Exec(`
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, allowlist_revision,
			amount, raw_amount, destination_type, destination_address,
			fee_policy, status, requested_by, created_at, updated_at, external_id
		) VALUES (
			?, ?, ?, 1, 1, '1', 'address', 'destination-address',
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
			project_asset_account_id, purpose, amount, raw_amount, status,
			reservation_token, withdrawal_fencing_token, reserved_by,
			created_at, updated_at
		) VALUES (
			?, ?, ?, ?, ?, 'principal', 1, '1', 'active',
			gen_random_uuid(), 1, 'spend-gate-test', now(), now()
		)
	`, uuid.New(), f.withdrawalID, f.blockchainID,
		f.assetID, f.accountID).Error
}

// Why the API says the queued payout waits: the guard's refusal reads network_unavailable.
func (f spendGateFixture) waitingReason(t *testing.T) string {
	t.Helper()
	record, err := newExternalStore(t, f.db).GetWithdrawal(t.Context(), f.withdrawalID)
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

func TestSpendGateAdmitsAHealthyNonEVMCheckpoint(t *testing.T) {
	t.Parallel()
	fixture := seedSpendGateFixture(t)
	fixture.exec(t, `
		UPDATE chain_sync_checkpoints SET stream = 'live:tron:canonical:v1'
		 WHERE blockchain_id = ? AND stream = 'live:evm:canonical:v1'
	`, fixture.blockchainID)

	err := fixture.reserve()
	if err != nil && strings.Contains(err.Error(), spendGateCheckpointError) {
		t.Fatalf("gate refused a healthy Tron checkpoint: %v", err)
	}
}

func TestSpendGateRefusesAStaleNonEVMCheckpoint(t *testing.T) {
	t.Parallel()
	fixture := seedSpendGateFixture(t)
	fixture.exec(t, `
		UPDATE chain_sync_checkpoints
		   SET stream = 'live:tron:canonical:v1', scanner_stale = true, scanner_lag = 7
		 WHERE blockchain_id = ? AND stream = 'live:evm:canonical:v1'
	`, fixture.blockchainID)

	err := fixture.reserve()
	if err == nil || !strings.Contains(err.Error(), spendGateCheckpointError) {
		t.Fatalf("reservation on a stale Tron checkpoint = %v", err)
	}
}

func TestSpendGateRefusesAHaltedNonEVMCheckpoint(t *testing.T) {
	t.Parallel()
	fixture := seedSpendGateFixture(t)
	fixture.exec(t, `
		UPDATE chain_sync_checkpoints
		   SET stream = 'live:tron:canonical:v1',
		       halted_at = now(), halt_reason = 'test halt'
		 WHERE blockchain_id = ? AND stream = 'live:evm:canonical:v1'
	`, fixture.blockchainID)

	err := fixture.reserve()
	if err == nil || !strings.Contains(err.Error(), spendGateCheckpointError) {
		t.Fatalf("reservation on a halted Tron checkpoint = %v", err)
	}
}

func TestSpendGateRefusesACanonicalNetworkWithNoCheckpoint(t *testing.T) {
	t.Parallel()
	fixture := seedSpendGateFixture(t)
	fixture.exec(t, `
		INSERT INTO chain_runtime_identities (
			blockchain_id, namespace, reference, activated_at,
			created_by, change_reason, created_at
		) VALUES (?, 'tron', '0xcd8690dc', now(), 'spend-gate-test', 'test', now())
		ON CONFLICT (blockchain_id) DO NOTHING
	`, fixture.blockchainID)
	fixture.exec(t, `DELETE FROM chain_sync_checkpoints WHERE blockchain_id = ?`,
		fixture.blockchainID)

	err := fixture.reserve()
	if err == nil || !strings.Contains(err.Error(), spendGateCheckpointError) {
		t.Fatalf("reservation on a canonical network with no cursor = %v", err)
	}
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
	waitForSweepReservationLockWait(t, fixture.db, "INSERT INTO withdrawal_reservations")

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

// A network nothing scans pays nothing: no identity and no lane is no exemption.
func TestSpendGateRefusesANetworkNothingScans(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	// Built by hand: a network with no runtime identity and no canonical lane.
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	assetID, accountID, withdrawalID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	decimals := 8
	verifiedPosition := int64(0)

	rows := []any{
		&models.Coin{
			ID: coinID, Code: "btc-" + suffix, Name: "Bitcoin",
			Symbol: "BTC",
		},
		&models.Chain{
			ID: chainID, Code: "bitcoin-" + suffix, Name: "Bitcoin",
			Symbol: "BTC", NativeCoinID: &coinID, IsActive: true,
		},
		&models.Blockchain{
			ID: blockchainID, ChainID: chainID, Name: "Bitcoin spend gate test",
			Symbol: "BTC", Network: models.BlockchainNetwork(models.BitcoinMainnet),
		},
		&models.AssetAllowlistRevision{
			BlockchainID: blockchainID, Revision: 1, AssetCount: 1,
			Manifest: datatypes.JSON([]byte(
				`[{"asset_id":"` + assetID.String() + `","asset_key":"native","standard":"native",` +
					`"amount_model":"atomic_integer","decimals":8,"identity":{"kind":"native"}}]`)),
			ContentHash: "sha256:" + assetID.String(), CreatedBy: "spend-gate-test",
			ActivatedAt: time.Now().UTC(), CreatedAt: time.Now().UTC().Add(-time.Second),
		},
		&models.CanonicalAsset{
			ID: assetID, CoinID: coinID, BlockchainID: blockchainID, AssetKey: "native",
			Standard: models.AssetStandardNative, AmountModel: ledger.AmountModelAtomicInteger,
			Decimals: &decimals, Identity: datatypes.JSON([]byte(`{"kind":"native"}`)),
			RegisteredRevision: 1,
		},
		&models.ChainAssetState{
			ChainAssetID: assetID, BlockchainID: blockchainID,
			State: models.ChainAssetStateActive, DepositEnabled: true,
			WithdrawEnabled: true, SweepEnabled: false, AllowlistRevision: 1,
			VerifiedPosition: &verifiedPosition,
			Verification:     datatypes.JSON([]byte(`{"source":"spend-gate-test"}`)),
		},
		&models.ProjectAssetAccount{
			ID: accountID, BlockchainID: blockchainID,
			ChainAssetID: assetID, Status: models.ProjectAssetAccountStatusActive,
			Metadata: datatypes.JSON([]byte(`{"spend_gate_test":true}`)),
		},
	}
	for _, row := range rows {
		if err := db.Omit(clause.Associations).Create(row).Error; err != nil {
			t.Fatalf("seed non-canonical network %T: %v", row, err)
		}
	}
	if err := db.Exec(`
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, allowlist_revision,
			amount, raw_amount, destination_type, destination_address,
			fee_policy, status, requested_by, created_at, updated_at, external_id
		) VALUES (
			?, ?, ?, 1, 1, '1', 'address', 'destination-address',
			'normal', 'queued', 'spend-gate-test', now(), now(), gen_random_uuid()::text
		)
	`, withdrawalID, blockchainID, assetID).Error; err != nil {
		t.Fatalf("seed withdrawal: %v", err)
	}

	fixture := spendGateFixture{
		db: db, blockchainID: blockchainID, assetID: assetID,
		withdrawalID: withdrawalID, accountID: accountID,
	}
	testutil.RequireRefusal(t, fixture.reserve(), "55000", "reservation_needs_healthy_checkpoint",
		"reserve a payout on a network nothing scans")
}
