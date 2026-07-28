package repositories_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// sweepTreasuryAddress is the fixture treasury, DERIVED rather than hardcoded.
//
// It was a literal address with no known private key, which meant no test could
// sign a treasury-sourced leg -- and a gas top-up is signed by the treasury. That
// single gap blocked the end-to-end accounting proof for both the two-leg ERC-20
// sweep and the TRC-20 sweep: every other row could be built, but the one
// signature that proves the treasury actually funds the shortfall could not.
//
// It is a var computed from the same deterministic key sweepWalletMeta writes at
// index 0, so the address and the key can never drift apart.
var sweepTreasuryAddress = deriveSweepTreasuryAddress()

func deriveSweepTreasuryAddress() string {
	seed := sha256.Sum256([]byte("fiatless-sweep-fixture-treasury:v1"))
	privateKey, err := crypto.ToECDSA(seed[:])
	if err != nil {
		panic("derive sweep fixture treasury address: " + err.Error())
	}
	return strings.ToLower(crypto.PubkeyToAddress(privateKey.PublicKey).Hex())
}

// sweepWalletIndexes remembers the BIP-44 index each fixture deposit wallet was
// created with, so newSweepItem can write the same derivation path the wallet
// row carries. Production copies the wallet's path; a fixture that disagreed
// would surface as an opaque ErrCustodyIdentity.
var sweepWalletIndexes sync.Map

func sweepWalletIndex(wallet models.DepositWallet) uint32 {
	if index, ok := sweepWalletIndexes.Load(wallet.ID); ok {
		return index.(uint32)
	}
	return 1
}

var evmSweepPlanningRelations = []string{
	"evm_sweep_sessions",
	"evm_sweep_items",
}

func TestEVMSweepPlanningFoundationMigrationRoundTrip(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	testutil.ApplyDownMigrationsFrom(t, db, 18)
	for _, relation := range evmSweepPlanningRelations {
		if evmSweepRelationExists(t, db, relation) {
			t.Fatalf("relation %s survived migration 18 down", relation)
		}
	}

	testutil.ApplyUpMigrationsFrom(t, db, 18)
	for _, relation := range evmSweepPlanningRelations {
		if !evmSweepRelationExists(t, db, relation) {
			t.Fatalf("relation %s missing after migration 18 reapply", relation)
		}
	}
	// evm_sweep_nonce_allocations is a legitimate migration-26 execution
	// relation, so a full re-up recreates it; only names that no migration ever
	// introduces stay in this planning-purity guard.
	for _, deferred := range []string{
		"evm_sweep_legs",
	} {
		if evmSweepRelationExists(t, db, deferred) {
			t.Fatalf("planning migration created deferred execution relation %s", deferred)
		}
	}
	var deferredColumns int64
	if err := db.Raw(`
		SELECT count(*)
		  FROM information_schema.columns
		 WHERE table_schema = 'public' AND table_name IN ('evm_sweep_sessions','evm_sweep_items')
		   AND column_name IN (
		       'planning_completed','next_attempt_at','observed_confirmed_amount',
		       'observed_node_amount','planned_amount','observed_at'
		   )
	`).Scan(&deferredColumns).Error; err != nil {
		t.Fatal(err)
	}
	if deferredColumns != 0 {
		t.Fatalf("planning migration contains %d deferred execution columns", deferredColumns)
	}
}

func TestEVMSweepPlanningFoundationDownRefusesWhileCapabilityEnabled(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	if result := db.Model(&models.ChainAssetState{}).
		Where("chain_asset_id = ?", fixture.NativeAssetID).
		Update("sweep_enabled", true); result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("enable sweep capability: rows=%d err=%v", result.RowsAffected, result.Error)
	}

	err := db.Transaction(func(tx *gorm.DB) error { return tx.Exec(evmSweepDownBody(t)).Error })
	if err == nil || !strings.Contains(err.Error(), "EVM sweep capability is enabled") {
		t.Fatalf("down while sweep enabled: got %v, want capability-enabled refusal", err)
	}
	if !evmSweepRelationExists(t, db, "evm_sweep_sessions") {
		t.Fatal("refused down must leave sweep tables intact")
	}
}

func TestEVMSweepPlanningFoundationDownRefusesNonterminalSession(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	newQueuedSweepSession(t, db, fixture)
	disableSweepFixture(t, db, fixture)

	err := db.Transaction(func(tx *gorm.DB) error { return tx.Exec(evmSweepDownBody(t)).Error })
	if err == nil || !strings.Contains(err.Error(), "nonterminal sweep sessions exist") {
		t.Fatalf("down with queued session: got %v, want nonterminal-session refusal", err)
	}
	for _, relation := range evmSweepPlanningRelations {
		if !evmSweepRelationExists(t, db, relation) {
			t.Fatalf("refused down removed %s", relation)
		}
	}
}

func TestEVMSweepPlanningFoundationDownRefusesNonterminalItem(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	wallet := newSweepDepositWallet(t, db, fixture)
	session := newQueuedSweepSession(t, db, fixture)
	item := newSweepItem(session, wallet)
	if err := db.Omit(clause.Associations).Create(&item).Error; err != nil {
		t.Fatalf("create active sweep item: %v", err)
	}
	if result := db.Model(&models.EVMSweepSession{}).Where("id = ?", session.ID).Updates(map[string]any{
		"status": models.EVMSweepSessionStatusFailed, "failure_code": "downgrade_test",
	}); result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("terminalize sweep session: rows=%d err=%v", result.RowsAffected, result.Error)
	}
	disableSweepFixture(t, db, fixture)

	err := db.Transaction(func(tx *gorm.DB) error { return tx.Exec(evmSweepDownBody(t)).Error })
	if err == nil || !strings.Contains(err.Error(), "nonterminal sweep items exist") {
		t.Fatalf("down with queued item: got %v, want nonterminal-item refusal", err)
	}
	for _, relation := range evmSweepPlanningRelations {
		if !evmSweepRelationExists(t, db, relation) {
			t.Fatalf("refused down removed %s", relation)
		}
	}
}

func TestEVMSweepPlanningFoundationDownAcceptsTerminalDrain(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	wallet := newSweepDepositWallet(t, db, fixture)
	session := newQueuedSweepSession(t, db, fixture)
	item := newSweepItem(session, wallet)
	if err := db.Omit(clause.Associations).Create(&item).Error; err != nil {
		t.Fatalf("create sweep item: %v", err)
	}
	if result := db.Model(&models.EVMSweepItem{}).Where("id = ?", item.ID).
		Update("status", models.EVMSweepItemStatusCancelled); result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("cancel sweep item: rows=%d err=%v", result.RowsAffected, result.Error)
	}
	if result := db.Model(&models.EVMSweepSession{}).Where("id = ?", session.ID).Updates(map[string]any{
		"status": models.EVMSweepSessionStatusFailed, "failure_code": "downgrade_test",
	}); result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("terminalize sweep session: rows=%d err=%v", result.RowsAffected, result.Error)
	}
	disableSweepFixture(t, db, fixture)

	if err := db.Transaction(func(tx *gorm.DB) error { return tx.Exec(evmSweepDownBody(t)).Error }); err != nil {
		t.Fatalf("down after terminal drain: %v", err)
	}
	for _, relation := range evmSweepPlanningRelations {
		if evmSweepRelationExists(t, db, relation) {
			t.Fatalf("terminal drain left %s", relation)
		}
	}
}

func TestEVMSweepPlanningFoundationDownSerializesWithQueueWriter(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	ensureSweepFixtureEnabled(t, db, fixture)
	policies := sweepPolicySet(t, fixture)

	blocker := db.Begin()
	if blocker.Error != nil {
		t.Fatal(blocker.Error)
	}
	defer blocker.Rollback()
	var locked string
	if err := blocker.Raw(`
		SELECT chain_asset_id
		  FROM chain_asset_states
		 WHERE chain_asset_id = ?
		 FOR UPDATE
	`, fixture.NativeAssetID).Scan(&locked).Error; err != nil || locked != fixture.NativeAssetID.String() {
		t.Fatalf("lock sweep policy row: id=%s err=%v", locked, err)
	}

	queuePID := make(chan int, 1)
	queueDone := make(chan error, 1)
	go func() {
		queueDone <- db.Connection(func(conn *gorm.DB) error {
			var pid int
			if err := conn.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
				return err
			}
			queuePID <- pid
			store, err := evmsweep.NewStore(conn, policies)
			if err != nil {
				return err
			}
			_, err = store.QueueSession(context.Background(), evmsweep.QueueSessionRequest{
				ProjectID: outboundDefaultProjectID, BlockchainID: fixture.BlockchainID,
				ChainAssetID: fixture.NativeAssetID, RequestToken: uuid.New(), CreatedBy: "down-race-queue",
			})
			return err
		})
	}()
	queueBackend := <-queuePID
	waitForPostgresRelationLock(t, db, queueBackend, "evm_sweep_sessions", "RowExclusiveLock")
	waitForPostgresLockWait(t, db, queueBackend)

	downPID := make(chan int, 1)
	downDone := make(chan error, 1)
	go func() {
		downDone <- db.Connection(func(conn *gorm.DB) error {
			var pid int
			if err := conn.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
				return err
			}
			downPID <- pid
			return conn.Transaction(func(tx *gorm.DB) error {
				return tx.Exec(evmSweepDownBody(t)).Error
			})
		})
	}()
	downBackend := <-downPID
	waitForPostgresLockWait(t, db, downBackend)

	if err := blocker.Commit().Error; err != nil {
		t.Fatalf("release sweep policy row: %v", err)
	}
	select {
	case err := <-queueDone:
		if err != nil {
			t.Fatalf("queue writer after lock release: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("queue writer did not complete")
	}
	select {
	case err := <-downDone:
		if err == nil || !strings.Contains(err.Error(), "EVM sweep capability is enabled") {
			t.Fatalf("concurrent down error = %v, want capability refusal", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent down did not complete")
	}
	for _, relation := range evmSweepPlanningRelations {
		if !evmSweepRelationExists(t, db, relation) {
			t.Fatalf("concurrent refused down removed %s", relation)
		}
	}
}

func TestEVMSweepQueueSessionPinsPolicyAndReplays(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	ensureSweepFixtureEnabled(t, db, fixture)
	store, err := evmsweep.NewStore(db, sweepPolicySet(t, fixture))
	if err != nil {
		t.Fatal(err)
	}
	request := evmsweep.QueueSessionRequest{
		ProjectID: outboundDefaultProjectID, BlockchainID: fixture.BlockchainID,
		ChainAssetID: fixture.NativeAssetID, RequestToken: uuid.New(),
		CreatedBy: "sweep-queue-test",
	}

	session, err := store.QueueSession(context.Background(), request)
	if err != nil {
		t.Fatalf("queue sweep session: %v", err)
	}
	if session.Status != models.EVMSweepSessionStatusQueued || session.AllowlistRevision != 1 ||
		session.TreasuryAddress != sweepTreasuryAddress || session.PlanningCutoffAt.IsZero() ||
		!session.PlanningCutoffAt.Equal(session.CreatedAt) ||
		session.LeaseFencingToken != 0 || session.AttemptCount != 0 ||
		len(session.SweepPolicyDigest) != len("sha256:")+64 ||
		!strings.HasPrefix(session.SweepPolicyDigest, "sha256:") {
		t.Fatalf("queued sweep session = %+v", session)
	}
	replayed, err := store.QueueSession(context.Background(), request)
	if err != nil || replayed.ID != session.ID {
		t.Fatalf("replay sweep session = id:%s err:%v, want %s", replayed.ID, err, session.ID)
	}

	conflict := request
	conflict.ChainAssetID = fixture.TokenAssetID
	if _, err := store.QueueSession(context.Background(), conflict); !errors.Is(err, evmsweep.ErrSessionConflict) {
		t.Fatalf("conflicting request-token replay error = %v", err)
	}
}

func TestEVMSweepQueueSessionRejectsStaleOrFutureAllowlistRevision(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		activated time.Time
		useNewest bool
	}{
		{name: "stale current state", activated: time.Now().UTC().Add(-time.Minute)},
		{name: "future state", activated: time.Now().UTC().Add(time.Hour), useNewest: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			fixture := seedOutboundAssetFixture(t, db)
			ensureSweepFixtureEnabled(t, db, fixture)
			addSweepAllowlistRevision(t, db, fixture.BlockchainID, 2, testCase.activated)
			if testCase.useNewest {
				result := db.Model(&models.ChainAssetState{}).
					Where("blockchain_id = ?", fixture.BlockchainID).
					Update("allowlist_revision", 2)
				if result.Error != nil || result.RowsAffected != 2 {
					t.Fatalf("move sweep asset state to future revision: rows=%d err=%v", result.RowsAffected, result.Error)
				}
				result = db.Model(&models.ChainSyncCheckpoint{}).
					Where("blockchain_id = ? AND stream = ?", fixture.BlockchainID, "live:evm:canonical:v1").
					Update("allowlist_revision", 2)
				if result.Error != nil || result.RowsAffected != 1 {
					t.Fatalf("move sweep checkpoint to future revision: rows=%d err=%v", result.RowsAffected, result.Error)
				}
			}

			store, _ := evmsweep.NewStore(db, sweepPolicySet(t, fixture))
			_, err := store.QueueSession(context.Background(), evmsweep.QueueSessionRequest{
				ProjectID: outboundDefaultProjectID, BlockchainID: fixture.BlockchainID,
				ChainAssetID: fixture.NativeAssetID, RequestToken: uuid.New(), CreatedBy: "revision-test",
			})
			if !errors.Is(err, evmsweep.ErrPolicyDrift) {
				t.Fatalf("queue with non-current allowlist revision error = %v", err)
			}
		})
	}
}

func TestEVMSweepQueueSessionRejectsZeroTreasury(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	ensureSweepFixtureEnabledWithTreasury(t, db, fixture,
		"0x0000000000000000000000000000000000000000")
	store, _ := evmsweep.NewStore(db, sweepPolicySet(t, fixture))

	_, err := store.QueueSession(context.Background(), evmsweep.QueueSessionRequest{
		ProjectID: outboundDefaultProjectID, BlockchainID: fixture.BlockchainID,
		ChainAssetID: fixture.NativeAssetID, RequestToken: uuid.New(), CreatedBy: "zero-treasury-test",
	})
	if !errors.Is(err, evmsweep.ErrPolicyDrift) {
		t.Fatalf("zero-treasury queue error = %v, want policy drift", err)
	}
}

func TestEVMSweepQueueSessionConcurrentActiveAssetHasOneWinner(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	ensureSweepFixtureEnabled(t, db, fixture)
	store, _ := evmsweep.NewStore(db, sweepPolicySet(t, fixture))

	type result struct {
		session models.EVMSweepSession
		err     error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for _, token := range []uuid.UUID{uuid.New(), uuid.New()} {
		token := token
		go func() {
			<-start
			session, err := store.QueueSession(context.Background(), evmsweep.QueueSessionRequest{
				ProjectID: outboundDefaultProjectID, BlockchainID: fixture.BlockchainID,
				ChainAssetID: fixture.NativeAssetID, RequestToken: token,
				CreatedBy: "sweep-queue-race",
			})
			results <- result{session: session, err: err}
		}()
	}
	close(start)

	var winners, conflicts int
	for range 2 {
		result := <-results
		switch {
		case result.err == nil && result.session.ID != uuid.Nil:
			winners++
		case errors.Is(result.err, evmsweep.ErrSessionConflict):
			conflicts++
		default:
			t.Fatalf("queue race result = id:%s err:%v", result.session.ID, result.err)
		}
	}
	if winners != 1 || conflicts != 1 {
		t.Fatalf("queue race winners/conflicts = %d/%d, want 1/1", winners, conflicts)
	}
}

func TestEVMSweepQueueSessionRejectsUnavailablePolicy(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	ensureSweepFixtureEnabled(t, db, fixture)
	if result := db.Model(&models.ChainAssetState{}).
		Where("chain_asset_id = ?", fixture.NativeAssetID).
		Update("sweep_enabled", false); result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("disable sweep capability: rows=%d err=%v", result.RowsAffected, result.Error)
	}
	store, _ := evmsweep.NewStore(db, sweepPolicySet(t, fixture))
	_, err := store.QueueSession(context.Background(), evmsweep.QueueSessionRequest{
		ProjectID: outboundDefaultProjectID, BlockchainID: fixture.BlockchainID,
		ChainAssetID: fixture.NativeAssetID, RequestToken: uuid.New(),
		CreatedBy: "sweep-policy-test",
	})
	if !errors.Is(err, evmsweep.ErrPolicyDrift) {
		t.Fatalf("disabled sweep queue error = %v, want policy drift", err)
	}
}

func TestEVMSweepQueueSessionFailsClosedWithoutDeploymentPolicy(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	ensureSweepFixtureEnabled(t, db, fixture)
	empty, err := evmsweep.NewPolicySet(nil)
	if err != nil {
		t.Fatal(err)
	}
	store, _ := evmsweep.NewStore(db, empty)
	_, err = store.QueueSession(context.Background(), evmsweep.QueueSessionRequest{
		ProjectID: outboundDefaultProjectID, BlockchainID: fixture.BlockchainID,
		ChainAssetID: fixture.NativeAssetID, RequestToken: uuid.New(),
		CreatedBy: "sweep-empty-policy-test",
	})
	if !errors.Is(err, evmsweep.ErrPolicyUnavailable) {
		t.Fatalf("missing deployment policy error = %v, want unavailable policy", err)
	}
}

// TestEVMSweepItemActiveLaneIsPerAsset pins the key of
// uq_evm_sweep_items_active_lane after migration 71.
//
// It asserted the opposite until then — that an address already enrolled for ONE
// asset refuses every other asset — and that was the defect, not the contract. A
// round opens one session per sweepable asset, so under the old key whichever
// session planned an address first took it and every other asset's session wrote
// the address off as a terminal `address_lane_busy` skip for the whole round,
// with no fairness rule and no retry: a wallet holding both ETH and USDC had one
// of the two swept per round, decided by planning order.
//
// Concurrent SIGNING from one address is still forbidden — see
// TestEVMSweepMixedWithdrawalAndSweepReservationsSerializeSameAccount and the
// fee-reservation guard that enforces it — but that exclusion lives on the fee
// hold, where it releases as soon as the hold does, not on an item row that
// never released at all.
func TestEVMSweepItemActiveLaneIsPerAsset(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	wallet := newSweepDepositWallet(t, db, fixture)
	nativeSession := newQueuedSweepSessionForAsset(t, db, fixture, fixture.NativeAssetID)
	tokenSession := newQueuedSweepSessionForAsset(t, db, fixture, fixture.TokenAssetID)

	first := newSweepItem(nativeSession, wallet)
	if err := db.Omit(clause.Associations).Create(&first).Error; err != nil {
		t.Fatalf("create first active item: %v", err)
	}
	// A DIFFERENT asset at the same address is admitted. This is the whole change.
	second := newSweepItem(tokenSession, wallet)
	if err := db.Omit(clause.Associations).Create(&second).Error; err != nil {
		t.Fatalf("the token asset was refused the address the native asset holds: %v", err)
	}

	// The index must have GAINED the asset, not lost its key. Without this half
	// the test above passes just as well against an index that was dropped, and a
	// dropped one would let one asset's session enrol an address twice.
	var definition string
	if err := db.Raw(`
		SELECT indexdef FROM pg_indexes
		 WHERE schemaname = 'public' AND indexname = 'uq_evm_sweep_items_active_lane'
	`).Scan(&definition).Error; err != nil {
		t.Fatal(err)
	}
	for _, column := range []string{"blockchain_id", "chain_asset_id", "source_address"} {
		if !strings.Contains(definition, column) {
			t.Fatalf("active lane index = %q, want it keyed on %s", definition, column)
		}
	}
	if !strings.Contains(definition, "UNIQUE") ||
		!strings.Contains(definition, "queued") ||
		!strings.Contains(definition, "reserved") {
		t.Fatalf("active lane index = %q, want a unique index over the live statuses",
			definition)
	}

	// 'settled' is deliberately NOT in the predicate: that is what lets a swept
	// address be enrolled again by a later round. It cannot be reached by a raw
	// fixture write — migration 71's trigger demands a consumed fee hold —
	// so the behavioural proof lives in
	// TestEVMSweepSettledItemFreesItsAddressForTheNextRound.
	if strings.Contains(definition, "settled") {
		t.Fatalf("active lane index = %q, want settled excluded", definition)
	}
}

func TestEVMSweepItemRejectsZeroSourceAddress(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	wallet := newSweepDepositWallet(t, db, fixture)
	session := newQueuedSweepSession(t, db, fixture)
	item := newSweepItem(session, wallet)
	item.SourceAddress = "0x0000000000000000000000000000000000000000"
	if err := db.Omit(clause.Associations).Create(&item).Error; err == nil {
		t.Fatal("expected zero sweep source address to be rejected")
	}
}

func waitForPostgresRelationLock(
	t *testing.T,
	db *gorm.DB,
	pid int,
	relation, mode string,
) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var held bool
		if err := db.Raw(`
			SELECT EXISTS (
				SELECT 1
				  FROM pg_locks AS lock
				  JOIN pg_class AS relation ON relation.oid = lock.relation
				 WHERE lock.pid = ? AND relation.relname = ?
				   AND lock.mode = ? AND lock.granted
			)
		`, pid, relation, mode).Scan(&held).Error; err != nil {
			t.Fatal(err)
		}
		if held {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("backend %d did not acquire %s on %s", pid, mode, relation)
}

func waitForPostgresLockWait(t *testing.T, db *gorm.DB, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var waiting bool
		if err := db.Raw(`
			SELECT EXISTS (
				SELECT 1 FROM pg_stat_activity
				 WHERE pid = ? AND wait_event_type = 'Lock'
			)
		`, pid).Scan(&waiting).Error; err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("backend %d did not wait on a lock", pid)
}

func disableSweepFixture(t *testing.T, db *gorm.DB, fixture outboundAssetFixture) {
	t.Helper()
	result := db.Model(&models.ChainAssetState{}).
		Where("blockchain_id = ?", fixture.BlockchainID).
		Update("sweep_enabled", false)
	if result.Error != nil || result.RowsAffected != 2 {
		t.Fatalf("disable sweep capability: rows=%d err=%v", result.RowsAffected, result.Error)
	}
}

func evmSweepRelationExists(t *testing.T, db *gorm.DB, relation string) bool {
	t.Helper()
	var exists bool
	if err := db.Raw("SELECT to_regclass(?) IS NOT NULL", "public."+relation).Scan(&exists).Error; err != nil {
		t.Fatalf("inspect relation %s: %v", relation, err)
	}
	return exists
}

func evmSweepDownBody(t *testing.T) string {
	t.Helper()
	return testutil.ConcatenatedDownMigrationsFrom(t, 18)
}

func newQueuedSweepSession(t *testing.T, db *gorm.DB, fixture outboundAssetFixture) models.EVMSweepSession {
	t.Helper()
	return newQueuedSweepSessionForAsset(t, db, fixture, fixture.NativeAssetID)
}

func newQueuedSweepSessionForAsset(
	t *testing.T,
	db *gorm.DB,
	fixture outboundAssetFixture,
	assetID uuid.UUID,
) models.EVMSweepSession {
	t.Helper()
	ensureSweepFixtureEnabled(t, db, fixture)
	store, err := evmsweep.NewStore(db, sweepPolicySet(t, fixture))
	if err != nil {
		t.Fatal(err)
	}
	session, err := store.QueueSession(context.Background(), evmsweep.QueueSessionRequest{
		ProjectID: outboundDefaultProjectID, BlockchainID: fixture.BlockchainID,
		ChainAssetID: assetID, RequestToken: uuid.New(), CreatedBy: "sweep-foundation-test",
	})
	if err != nil {
		t.Fatalf("create queued sweep session: %v", err)
	}
	return session
}

func newSweepDepositWallet(t *testing.T, db *gorm.DB, fixture outboundAssetFixture) models.DepositWallet {
	t.Helper()
	createdAt := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
	completedAt := createdAt.Add(time.Second)
	metadata := sweepWalletMeta(t, db, fixture.BlockchainID)
	var index uint32
	if err := db.Raw(`SELECT COALESCE(MAX("index"), 0) + 1 FROM wallets WHERE meta_id = ?`, metadata.ID).
		Scan(&index).Error; err != nil {
		t.Fatalf("allocate sweep wallet index: %v", err)
	}
	// The address is derived from a deterministic test key so signing tests can
	// produce a real signature for this wallet; see sweepFixtureWalletSigner.
	address := strings.ToLower(sweepFixtureWalletSigner(t, metadata.ID, index).GetAddress().Hex())
	path := fmt.Sprintf("m/44'/60'/0'/0/%d", index)
	walletID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Wallet{
		ID: walletID, Address: address, MetaID: metadata.ID, Index: index,
		DerivationPath: path, CreatedAt: createdAt, UpdatedAt: createdAt,
	}).Error; err != nil {
		t.Fatalf("create allocated sweep wallet: %v", err)
	}
	addressType := "evm_hex"
	wallet := models.DepositWallet{
		ID: uuid.New(), ProjectID: outboundDefaultProjectID, BlockchainID: fixture.BlockchainID,
		WalletID: &walletID, ExternalID: "sweep-" + uuid.NewString(),
		RequestedAddressType: addressType, ActualAddressType: &addressType, Address: &address,
		Status: models.DepositWalletStatusActive, HistorySyncStatus: models.DepositHistorySyncStatusCompleted,
		HistorySyncCompletedAt: &completedAt, MaxAttempts: 10,
		RequestedBy: "sweep-foundation-test", CompletedAt: &completedAt,
		CreatedAt: createdAt, UpdatedAt: completedAt,
	}
	if err := db.Omit(clause.Associations).Create(&wallet).Error; err != nil {
		t.Fatalf("create deposit wallet: %v", err)
	}
	sweepWalletIndexes.Store(wallet.ID, index)
	for _, assetID := range []uuid.UUID{fixture.NativeAssetID, fixture.TokenAssetID} {
		if err := db.Omit(clause.Associations).Create(&models.DepositWalletRequestedAsset{
			DepositWalletID: wallet.ID, BlockchainID: fixture.BlockchainID,
			ChainAssetID: assetID, AllowlistRevision: 1, CreatedAt: createdAt,
		}).Error; err != nil {
			t.Fatalf("create sweep requested asset: %v", err)
		}
	}
	return wallet
}

func sweepWalletMeta(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) models.WalletMeta {
	t.Helper()
	var metadata models.WalletMeta
	result := db.Where("blockchain_id = ? AND main_wallet = ?", blockchainID, sweepTreasuryAddress).
		Take(&metadata)
	if result.Error == nil {
		return metadata
	}
	if !errors.Is(result.Error, gorm.ErrRecordNotFound) {
		t.Fatalf("load sweep wallet metadata: %v", result.Error)
	}
	metadata = models.WalletMeta{
		ID: uuid.New(), MainWallet: sweepTreasuryAddress, BlockchainID: blockchainID,
	}
	if err := db.Omit(clause.Associations).Create(&metadata).Error; err != nil {
		t.Fatalf("create sweep wallet metadata: %v", err)
	}
	// The treasury WALLET ROW, at index 0 of this same meta.
	//
	// It is not decoration. executionCustodyRow.identity refuses a treasury
	// signer unless a persisted wallet exists at index 0 with a derivation path,
	// a distinct wallet id from the deposit wallet's, and an address equal to the
	// meta's main_wallet. Without this row every gas top-up preparation fails
	// with ErrCustodyIdentity -- which is exactly why the two-leg accounting
	// proof could never be written.
	treasuryCreatedAt := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Microsecond)
	if err := db.Omit(clause.Associations).Create(&models.Wallet{
		ID:      uuid.New(),
		Address: sweepTreasuryAddress,
		MetaID:  metadata.ID,
		Index:   0,
		// Index 0 of coin 60, which is what ChainSignerBinding.MainDerivationPath
		// also records. The two must agree or the identity's reconstructed path
		// will not equal the stored one.
		DerivationPath: "m/44'/60'/0'/0/0",
		CreatedAt:      treasuryCreatedAt, UpdatedAt: treasuryCreatedAt,
	}).Error; err != nil {
		t.Fatalf("create sweep treasury wallet: %v", err)
	}
	return metadata
}

func newSweepItem(session models.EVMSweepSession, wallet models.DepositWallet) models.EVMSweepItem {
	// The path must match the wallet row's own derivation path, exactly as the
	// production planner copies it; hardcoding index 1 only works while a test
	// creates a single deposit wallet.
	path := fmt.Sprintf("m/44'/60'/0'/0/%d", sweepWalletIndex(wallet))
	return models.EVMSweepItem{
		ID: uuid.New(), SessionID: session.ID, ProjectID: session.ProjectID,
		BlockchainID: session.BlockchainID, ChainAssetID: session.ChainAssetID,
		DepositWalletID: wallet.ID, SourceAddress: *wallet.Address,
		DerivationPath: path, Status: models.EVMSweepItemStatusQueued,
	}
}

func sweepPolicySet(t *testing.T, fixture outboundAssetFixture) evmsweep.PolicySet {
	t.Helper()
	set, err := evmsweep.NewPolicySet([]evmsweep.AssetPolicy{
		{
			ChainID: 8453, AssetKey: "native",
			MinimumSweepAmount: "0.01", RetainAmount: "0",
		},
		{
			ChainID: 8453, AssetKey: "evm:erc20:0x1111111111111111111111111111111111111111",
			MinimumSweepAmount: "1", RetainAmount: "0",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if fixture.NativeAssetID == uuid.Nil || fixture.TokenAssetID == uuid.Nil {
		t.Fatal("sweep policy fixture requires native and token assets")
	}
	return set
}

func ensureSweepFixtureEnabled(t *testing.T, db *gorm.DB, fixture outboundAssetFixture) {
	t.Helper()
	ensureSweepFixtureEnabledWithTreasury(t, db, fixture, sweepTreasuryAddress)
}

func ensureSweepFixtureEnabledWithTreasury(
	t *testing.T,
	db *gorm.DB,
	fixture outboundAssetFixture,
	treasuryAddress string,
) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	runtimeIdentity := models.ChainRuntimeIdentity{
		BlockchainID: fixture.BlockchainID, Namespace: "eip155", Reference: "8453",
		ActivatedAt: now, CreatedBy: "sweep-foundation-test",
		ChangeReason: "test fixture", CreatedAt: now,
	}
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).
		Omit(clause.Associations).Create(&runtimeIdentity).Error; err != nil {
		t.Fatalf("create sweep runtime identity: %v", err)
	}
	binding := models.ChainSignerBinding{
		BlockchainID: fixture.BlockchainID, SignerProfile: "sweep-foundation",
		DerivationScheme: "bip44", CoinType: 60, MainAddress: treasuryAddress,
		MainDerivationPath: "m/44'/60'/0'/0/0", ActivatedAt: now,
		CreatedBy: "sweep-foundation-test", ChangeReason: "test fixture", CreatedAt: now,
	}
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).
		Omit(clause.Associations).Create(&binding).Error; err != nil {
		t.Fatalf("create sweep signer binding: %v", err)
	}
	result := db.Model(&models.ChainAssetState{}).
		Where("blockchain_id = ? AND chain_asset_id IN ?", fixture.BlockchainID,
			[]uuid.UUID{fixture.NativeAssetID, fixture.TokenAssetID}).
		Updates(map[string]any{"sweep_enabled": true, "updated_at": now})
	if result.Error != nil || result.RowsAffected != 2 {
		t.Fatalf("enable sweep fixture: rows=%d err=%v", result.RowsAffected, result.Error)
	}
}

func addSweepAllowlistRevision(
	t *testing.T,
	db *gorm.DB,
	blockchainID uuid.UUID,
	revision int64,
	activatedAt time.Time,
) {
	t.Helper()
	if err := db.Omit(clause.Associations).Create(&models.AssetAllowlistRevision{
		BlockchainID: blockchainID, Revision: revision,
		Manifest: datatypes.JSON([]byte(`[]`)), AssetCount: 0,
		ContentHash: fmt.Sprintf("sha256:sweep-revision-%s-%d", blockchainID, revision),
		CreatedBy:   "sweep-revision-test", ActivatedAt: activatedAt,
	}).Error; err != nil {
		t.Fatalf("create sweep allowlist revision %d: %v", revision, err)
	}
}
