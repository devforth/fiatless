package repositories_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func durablePtr[T any](value T) *T {
	return &value
}

func seedDurableProject(t *testing.T, db *gorm.DB, label string) models.Project {
	t.Helper()

	project := models.Project{
		ID:       uuid.New(),
		Slug:     strings.ToLower(label) + "-" + uuid.NewString(),
		Name:     label,
		Status:   models.ProjectStatusActive,
		Metadata: datatypes.JSON([]byte(`{}`)),
	}
	if err := db.Omit(clause.Associations).Create(&project).Error; err != nil {
		t.Fatalf("seed durable project: %v", err)
	}
	return project
}

func seedDurableAPIKey(t *testing.T, db *gorm.DB, project models.Project, label string) models.APIKey {
	t.Helper()

	key := models.APIKey{
		ID:            uuid.New(),
		ProjectID:     project.ID,
		Name:          label,
		KeyPrefix:     "flt_" + uuid.NewString()[:12],
		KeyHash:       bytes.Repeat([]byte{0x42}, 32),
		HashAlgorithm: "sha256",
		Scopes:        datatypes.JSON([]byte(`["wallets:write","ledger:read"]`)),
		Metadata:      datatypes.JSON([]byte(`{"origin":"test"}`)),
	}
	if err := db.Omit(clause.Associations).Create(&key).Error; err != nil {
		t.Fatalf("seed durable API key: %v", err)
	}
	return key
}

func seedDurableWallet(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) uuid.UUID {
	t.Helper()

	metaID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.WalletMeta{
		ID:           metaID,
		MainWallet:   "rDurableMain" + uuid.NewString(),
		BlockchainID: blockchainID,
	}).Error; err != nil {
		t.Fatalf("seed durable wallet meta: %v", err)
	}

	walletID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Wallet{
		ID:             walletID,
		Address:        "rDurableDeposit" + uuid.NewString(),
		MetaID:         metaID,
		Index:          1,
		DerivationPath: "m/44'/144'/0'/0/1",
	}).Error; err != nil {
		t.Fatalf("seed durable wallet: %v", err)
	}
	return walletID
}

func TestDurableAPIKeysAndIdempotencyConstraints(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	project := seedDurableProject(t, db, "idempotency-primary")
	apiKey := seedDurableAPIKey(t, db, project, "command client")

	if err := db.Model(&models.APIKey{}).
		Where("id = ?", apiKey.ID).
		Update("key_hash", bytes.Repeat([]byte{0x24}, 32)).Error; err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("API key digest mutation error = %v, want immutable trigger error", err)
	}

	invalidHashKey := models.APIKey{
		ID: uuid.New(), ProjectID: project.ID, Name: "short hash", KeyPrefix: "flt_" + uuid.NewString()[:12],
		KeyHash: []byte("plaintext-is-not-a-digest"), HashAlgorithm: "sha256",
		Scopes: datatypes.JSON([]byte(`["ledger:read"]`)), Metadata: datatypes.JSON([]byte(`{}`)),
	}
	if err := db.Omit(clause.Associations).Create(&invalidHashKey).Error; err == nil {
		t.Fatal("API key with a short non-digest value unexpectedly succeeded")
	}

	invalidScopesKey := models.APIKey{
		ID: uuid.New(), ProjectID: project.ID, Name: "invalid scopes", KeyPrefix: "flt_" + uuid.NewString()[:12],
		KeyHash: bytes.Repeat([]byte{0x31}, 32), HashAlgorithm: "sha256",
		Scopes: datatypes.JSON([]byte(`{"scope":"ledger:read"}`)), Metadata: datatypes.JSON([]byte(`{}`)),
	}
	if err := db.Omit(clause.Associations).Create(&invalidScopesKey).Error; err == nil {
		t.Fatal("API key with non-array scopes unexpectedly succeeded")
	}

	otherProject := seedDurableProject(t, db, "idempotency-secondary")
	now := time.Now().UTC()
	crossProjectClaim := models.IdempotencyKey{
		ID: uuid.New(), ProjectID: otherProject.ID, APIKeyID: &apiKey.ID,
		Key: "cross-project", Operation: "POST /api/v1/wallets",
		RequestHash: bytes.Repeat([]byte{0x11}, 32), RequestHashAlgorithm: "sha256",
		Status: models.IdempotencyStatusProcessing, ExpiresAt: now.Add(time.Hour),
	}
	if err := db.Omit(clause.Associations).Create(&crossProjectClaim).Error; err == nil {
		t.Fatal("idempotency claim linked to another project's API key unexpectedly succeeded")
	}

	claim := models.IdempotencyKey{
		ID: uuid.New(), ProjectID: project.ID, APIKeyID: &apiKey.ID,
		Key: "wallet-create-42", Operation: "POST /api/v1/wallets",
		RequestHash: bytes.Repeat([]byte{0x12}, 32), RequestHashAlgorithm: "sha256",
		Status: models.IdempotencyStatusProcessing, ExpiresAt: now.Add(24 * time.Hour),
	}
	if err := db.Omit(clause.Associations).Create(&claim).Error; err != nil {
		t.Fatalf("create idempotency claim: %v", err)
	}

	duplicate := claim
	duplicate.ID = uuid.New()
	duplicate.Operation = "POST /api/v1/withdrawals"
	duplicate.RequestHash = bytes.Repeat([]byte{0x13}, 32)
	duplicate.CreatedAt = time.Time{}
	duplicate.UpdatedAt = time.Time{}
	if err := db.Omit(clause.Associations).Create(&duplicate).Error; err == nil {
		t.Fatal("duplicate project/idempotency key unexpectedly succeeded")
	}

	otherProjectClaim := claim
	otherProjectClaim.ID = uuid.New()
	otherProjectClaim.ProjectID = otherProject.ID
	otherProjectClaim.APIKeyID = nil
	otherProjectClaim.CreatedAt = time.Time{}
	otherProjectClaim.UpdatedAt = time.Time{}
	if err := db.Omit(clause.Associations).Create(&otherProjectClaim).Error; err != nil {
		t.Fatalf("same idempotency key in another project should be independent: %v", err)
	}

	invalidProcessing := models.IdempotencyKey{
		ID: uuid.New(), ProjectID: project.ID, Key: "processing-with-response",
		Operation: "POST /api/v1/wallets", RequestHash: bytes.Repeat([]byte{0x14}, 32),
		RequestHashAlgorithm: "sha256", Status: models.IdempotencyStatusProcessing,
		ResponseStatus: durablePtr(202), ResponseHeaders: datatypes.JSON([]byte(`{}`)),
		ResponseBody: datatypes.JSON([]byte(`{"id":"unexpected"}`)), ExpiresAt: now.Add(time.Hour),
	}
	if err := db.Omit(clause.Associations).Create(&invalidProcessing).Error; err == nil {
		t.Fatal("processing idempotency claim with a response snapshot unexpectedly succeeded")
	}

	resourceType := "wallet"
	resourceID := uuid.New()
	completedAt := time.Now().UTC()
	if err := db.Model(&models.IdempotencyKey{}).Where("id = ?", claim.ID).Updates(map[string]any{
		"status":           models.IdempotencyStatusCompleted,
		"resource_type":    resourceType,
		"resource_id":      resourceID,
		"response_status":  201,
		"response_headers": datatypes.JSON([]byte(`{"content-type":"application/json"}`)),
		"response_body":    datatypes.JSON([]byte(`{"amount":"1.250000","id":"` + resourceID.String() + `"}`)),
		"completed_at":     completedAt,
	}).Error; err != nil {
		t.Fatalf("complete idempotency claim: %v", err)
	}

	if err := db.Model(&models.IdempotencyKey{}).Where("id = ?", claim.ID).
		Update("response_body", datatypes.JSON([]byte(`{"id":"changed"}`))).Error; err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("terminal response mutation error = %v, want immutable trigger error", err)
	}
}

func TestHistoryBackfillOpaqueCursorAndSkipLockedSelection(t *testing.T) {
	fixture := newHistoryActivationFixture(t)
	activateExistingWalletWithoutHistory(t, fixture)
	addExistingWalletERC20Asset(t, fixture)

	// Enrolling an active pre-cutover wallet materializes real canonical
	// (protocol 1) history jobs through the production enqueuer: one per
	// requested EVM stream, each with a frozen boundary and an immutable asset
	// snapshot. Exercising the durable-job foundation against genuine V1 rows is
	// stronger than hand-crafting the migration-4 prototype shape, which
	// migration 7 deliberately forbids for every newly inserted row.
	if _, err := existingWalletEnqueuer(t, fixture.blockchainID).EnqueueExistingWallets(
		context.Background(), fixture.db, []uuid.UUID{fixture.blockchainID}, 1,
	); err != nil {
		t.Fatalf("enroll pre-cutover wallet: %v", err)
	}

	var jobs []models.HistoryBackfillJob
	if err := fixture.db.Where("deposit_wallet_id = ?", fixture.walletID).
		Order("stream").Find(&jobs).Error; err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 2 || jobs[0].Stream != "evm_tokentx" || jobs[1].Stream != "evm_txlist" {
		t.Fatalf("canonical history jobs = %#v", jobs)
	}
	for _, job := range jobs {
		if job.JobProtocol != models.HistoryBackfillJobProtocolCanonical || job.DepositWalletID == nil {
			t.Fatalf("expected a protocol-1 canonical job, got %#v", job)
		}
	}
	early, late := jobs[1], jobs[0] // evm_txlist scheduled first, evm_tokentx next

	// Every newly inserted history job must be canonical protocol 1. A legacy
	// protocol-0 insert (the unshipped migration-4 prototype shape) is rejected
	// outright by the deposit-identity trigger.
	if err := fixture.db.Exec(`
		INSERT INTO history_backfill_jobs (
			id, project_id, wallet_id, blockchain_id, provider, stream,
			generation, opaque_cursor, allowlist_revision
		) VALUES (?, ?, ?, ?, ?, ?, ?, '{}'::jsonb, ?)
	`, uuid.New(), fixture.projectID, fixture.walletID, fixture.blockchainID,
		"etherscan_v2", "legacy-proto0", 1, 1).Error; err == nil ||
		!strings.Contains(err.Error(), "canonical protocol 1") {
		t.Fatalf("protocol-0 insert error = %v, want canonical protocol 1 rejection", err)
	}

	// Only worker-mutable scheduling fields change on a live job; a nested
	// provider continuation must survive as the exact same JSONB value.
	now := time.Now().UTC()
	cursor := datatypes.JSON([]byte(`{"continuation":{"provider":"opaque","parts":["A",17,{"marker":null}]}}`))
	if err := fixture.db.Model(&models.HistoryBackfillJob{}).Where("id = ?", early.ID).
		Updates(map[string]any{
			"opaque_cursor":   cursor,
			"status":          models.HistoryBackfillJobStatusRetry,
			"attempt_count":   1,
			"next_attempt_at": now.Add(-2 * time.Minute),
		}).Error; err != nil {
		t.Fatalf("advance early job cursor/schedule: %v", err)
	}
	if err := fixture.db.Model(&models.HistoryBackfillJob{}).Where("id = ?", late.ID).
		Update("next_attempt_at", now.Add(-time.Minute)).Error; err != nil {
		t.Fatalf("schedule late job: %v", err)
	}

	var cursorPreserved bool
	if err := fixture.db.Raw(
		"SELECT opaque_cursor = CAST(? AS jsonb) FROM history_backfill_jobs WHERE id = ?",
		string(cursor), early.ID,
	).Scan(&cursorPreserved).Error; err != nil {
		t.Fatalf("compare opaque cursor: %v", err)
	}
	if !cursorPreserved {
		t.Fatal("nested provider cursor did not round-trip as the same JSONB value")
	}

	// FOR UPDATE SKIP LOCKED leases the earliest-ready canonical job; a
	// concurrent worker skips the locked row and takes the next one.
	const selectReady = `
		SELECT id
		FROM history_backfill_jobs
		WHERE job_protocol = 1 AND status IN ('pending', 'retry')
		  AND next_attempt_at <= ?
		ORDER BY next_attempt_at, created_at, id
		FOR UPDATE SKIP LOCKED
		LIMIT 1`
	type selectedJob struct{ ID uuid.UUID }

	tx1 := fixture.db.Begin()
	if tx1.Error != nil {
		t.Fatalf("begin first leasing transaction: %v", tx1.Error)
	}
	defer tx1.Rollback()
	var first selectedJob
	if err := tx1.Raw(selectReady, now).Scan(&first).Error; err != nil {
		t.Fatalf("select first ready history job: %v", err)
	}
	if first.ID != early.ID {
		t.Fatalf("first leased history job = %s, want %s", first.ID, early.ID)
	}

	tx2 := fixture.db.Begin()
	if tx2.Error != nil {
		t.Fatalf("begin second leasing transaction: %v", tx2.Error)
	}
	defer tx2.Rollback()
	var second selectedJob
	if err := tx2.Raw(selectReady, now).Scan(&second).Error; err != nil {
		t.Fatalf("select second ready history job with SKIP LOCKED: %v", err)
	}
	if second.ID != late.ID {
		t.Fatalf("second leased history job = %s, want unlocked job %s", second.ID, late.ID)
	}
	if err := tx2.Rollback().Error; err != nil {
		t.Fatalf("rollback second leasing transaction: %v", err)
	}
	if err := tx1.Rollback().Error; err != nil {
		t.Fatalf("rollback first leasing transaction: %v", err)
	}

	// A future-scheduled job is never selected as ready.
	if err := fixture.db.Model(&models.HistoryBackfillJob{}).Where("id = ?", late.ID).
		Update("next_attempt_at", now.Add(time.Hour)).Error; err != nil {
		t.Fatalf("defer late job: %v", err)
	}
	var readyCount int64
	if err := fixture.db.Model(&models.HistoryBackfillJob{}).
		Where("job_protocol = 1 AND status IN ('pending','retry') AND next_attempt_at <= ?", now).
		Count(&readyCount).Error; err != nil {
		t.Fatalf("count ready jobs: %v", err)
	}
	if readyCount != 1 {
		t.Fatalf("ready canonical jobs = %d, want only the past-due job", readyCount)
	}

	// The canonical ready index is selection-shaped and partial to protocol 1.
	var indexDefinition string
	if err := fixture.db.Raw(`
		SELECT indexdef
		FROM pg_indexes
		WHERE schemaname = current_schema() AND indexname = 'idx_history_backfill_jobs_ready'
	`).Scan(&indexDefinition).Error; err != nil {
		t.Fatalf("inspect history ready index: %v", err)
	}
	if !strings.Contains(indexDefinition, "next_attempt_at, created_at, id") ||
		!strings.Contains(indexDefinition, "status") ||
		!strings.Contains(indexDefinition, "job_protocol = 1") {
		t.Fatalf("history ready index is not canonical selection-shaped: %s", indexDefinition)
	}

	// The frozen upper boundary captured at enrollment is immutable.
	if err := fixture.db.Model(&models.HistoryBackfillJob{}).Where("id = ?", early.ID).
		Update("frozen_upper_boundary", datatypes.JSON([]byte(`{"position":999,"block_hash":"rewrite"}`))).Error; err == nil ||
		!strings.Contains(err.Error(), "frozen") {
		t.Fatalf("boundary mutation error = %v, want frozen trigger error", err)
	}

	// A completed job is terminal: its cursor can no longer be rewritten.
	if err := fixture.db.Model(&models.HistoryBackfillJob{}).Where("id = ?", early.ID).Updates(map[string]any{
		"status":       models.HistoryBackfillJobStatusCompleted,
		"completed_at": time.Now().UTC(),
	}).Error; err != nil {
		t.Fatalf("complete history job: %v", err)
	}
	if err := fixture.db.Model(&models.HistoryBackfillJob{}).Where("id = ?", early.ID).
		Update("opaque_cursor", datatypes.JSON([]byte(`{"unexpected":"rewrite"}`))).Error; err == nil ||
		!strings.Contains(err.Error(), "terminal") {
		t.Fatalf("terminal cursor mutation error = %v, want terminal trigger error", err)
	}
}

func TestAssetActivationRequiresCoverageAndLiveHandoff(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID, _ := seedChainEventFoundationParents(t, db)
	assetID := seedAllowlistAndXRPLAsset(t, db, blockchainID)
	project := seedDurableProject(t, db, "asset-activation")

	checkpoint := models.ChainSyncCheckpoint{
		ID: uuid.New(), BlockchainID: blockchainID, Stream: "live:activation-handoff",
		NextPosition: 501, AllowlistRevision: 1,
	}
	if err := db.Omit(clause.Associations).Create(&checkpoint).Error; err != nil {
		t.Fatalf("seed live handoff checkpoint: %v", err)
	}

	now := time.Now().UTC()
	defaultReadyID := uuid.New()
	var defaultReadyAt time.Time
	if err := db.Raw(`
		INSERT INTO asset_activation_jobs (
			id, project_id, blockchain_id, chain_asset_id, allowlist_revision,
			coverage_cursor
		) VALUES (?, ?, ?, ?, ?, '{}'::jsonb)
		RETURNING next_attempt_at
	`, defaultReadyID, project.ID, blockchainID, assetID, 1).Scan(&defaultReadyAt).Error; err != nil {
		t.Fatalf("insert default-ready asset activation job: %v", err)
	}
	if defaultReadyAt.IsZero() || defaultReadyAt.After(time.Now().UTC().Add(time.Minute)) {
		t.Fatalf("default activation next_attempt_at = %s, want an immediate queue timestamp", defaultReadyAt)
	}
	if err := db.Exec("DELETE FROM asset_activation_jobs WHERE id = ?", defaultReadyID).Error; err != nil {
		t.Fatalf("remove default-ready activation fixture: %v", err)
	}

	incomplete := models.AssetActivationJob{
		ID: uuid.New(), ProjectID: project.ID, BlockchainID: blockchainID, ChainAssetID: assetID,
		AllowlistRevision: 1, FrozenUpperBoundary: datatypes.JSON([]byte(`{"ledger_index":500}`)),
		BoundaryCapturedAt: durablePtr(now), CoverageTotal: durablePtr[int64](1), CoverageCompleted: 0,
		CoverageCursor: datatypes.JSON([]byte(`{}`)), Phase: models.AssetActivationPhaseComplete,
		Status: models.AssetActivationJobStatusActive, MaxAttempts: 5, CompletedAt: durablePtr(now),
		CreatedAt: now.Add(-time.Second), UpdatedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&incomplete).Error; err == nil {
		t.Fatal("active asset job without coverage and live handoff unexpectedly succeeded")
	}

	zero := int64(0)
	handoffPosition := int64(501)
	active := models.AssetActivationJob{
		ID: uuid.New(), ProjectID: project.ID, BlockchainID: blockchainID, ChainAssetID: assetID,
		AllowlistRevision: 1, FrozenUpperBoundary: datatypes.JSON([]byte(`{"ledger_index":500,"hash":"L500"}`)),
		BoundaryCapturedAt: durablePtr(now), CoverageTotal: &zero, CoverageCompleted: 0,
		CoverageCursor: datatypes.JSON([]byte(`{"wallet_after":null}`)), CoverageCompletedAt: durablePtr(now),
		LiveHandoffCheckpointID: &checkpoint.ID, LiveHandoffPosition: &handoffPosition,
		LiveHandoffCompletedAt: durablePtr(now), Phase: models.AssetActivationPhaseComplete,
		Status: models.AssetActivationJobStatusActive, MaxAttempts: 5, CompletedAt: durablePtr(now),
		CreatedAt: now.Add(-time.Second), UpdatedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&active).Error; err != nil {
		t.Fatalf("create fully handed-off asset activation: %v", err)
	}

	duplicate := active
	duplicate.ID = uuid.New()
	if err := db.Omit(clause.Associations).Create(&duplicate).Error; err == nil {
		t.Fatal("duplicate asset/revision activation unexpectedly succeeded")
	}

	if err := db.Model(&models.AssetActivationJob{}).Where("id = ?", active.ID).
		Update("coverage_cursor", datatypes.JSON([]byte(`{"wallet_after":"changed"}`))).Error; err == nil || !strings.Contains(err.Error(), "terminal") {
		t.Fatalf("terminal asset activation mutation error = %v, want terminal trigger error", err)
	}
}

func TestOutboxDedupAndAuditAppendOnly(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	project := seedDurableProject(t, db, "outbox-audit")
	apiKey := seedDurableAPIKey(t, db, project, "audited client")

	now := time.Now().UTC()
	event := models.OutboxEvent{
		ID: uuid.New(), ProjectID: &project.ID,
		DeduplicationKey: "wallet.created:" + uuid.NewString(), EventType: "wallet.created",
		AggregateType: "wallet", AggregateID: uuid.NewString(), SchemaVersion: 1,
		Payload:    datatypes.JSON([]byte(`{"amount":"100000000000000000000.000001","status":"pending"}`)),
		OccurredAt: now, AvailableAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&event).Error; err != nil {
		t.Fatalf("create outbox event: %v", err)
	}

	duplicate := event
	duplicate.ID = uuid.New()
	duplicate.CreatedAt = time.Time{}
	if err := db.Omit(clause.Associations).Create(&duplicate).Error; err == nil {
		t.Fatal("duplicate outbox deduplication key unexpectedly succeeded")
	}

	invalidPayload := event
	invalidPayload.ID = uuid.New()
	invalidPayload.DeduplicationKey = "invalid-payload:" + uuid.NewString()
	invalidPayload.Payload = datatypes.JSON([]byte(`[]`))
	invalidPayload.CreatedAt = time.Time{}
	if err := db.Omit(clause.Associations).Create(&invalidPayload).Error; err == nil {
		t.Fatal("outbox event with non-object payload unexpectedly succeeded")
	}

	publishedAt := time.Now().UTC()
	if err := db.Model(&models.OutboxEvent{}).Where("id = ?", event.ID).Updates(map[string]any{
		"published_at":    publishedAt,
		"attempt_count":   1,
		"last_attempt_at": publishedAt,
	}).Error; err != nil {
		t.Fatalf("publish outbox event: %v", err)
	}
	if err := db.Model(&models.OutboxEvent{}).Where("id = ?", event.ID).
		Update("payload", datatypes.JSON([]byte(`{"status":"changed"}`))).Error; err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("published outbox mutation error = %v, want immutable trigger error", err)
	}

	requestID := uuid.NewString()
	audit := models.AuditEvent{
		ID: uuid.New(), ProjectID: &project.ID, APIKeyID: &apiKey.ID,
		ActorType: models.AuditActorTypeAPIKey, ActorID: apiKey.ID.String(),
		Action: "wallet.create", TargetType: "wallet", TargetID: event.AggregateID,
		RequestID: &requestID, SourceIP: durablePtr("192.0.2.10"),
		BeforeState: datatypes.JSON([]byte(`{}`)), AfterState: datatypes.JSON([]byte(`{"status":"pending"}`)),
		Metadata: datatypes.JSON([]byte(`{"safe":true}`)), OccurredAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&audit).Error; err != nil {
		t.Fatalf("create audit event: %v", err)
	}
	if err := db.Model(&models.AuditEvent{}).Where("id = ?", audit.ID).
		Update("metadata", datatypes.JSON([]byte(`{"safe":false}`))).Error; err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("audit update error = %v, want append-only trigger error", err)
	}
	if err := db.Where("id = ?", audit.ID).Delete(&models.AuditEvent{}).Error; err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("audit delete error = %v, want append-only trigger error", err)
	}
}

func TestDurableJobFoundationMigrationRoundTrip(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	testutil.ApplyDownMigrationsFrom(t, db, 4)

	for _, relation := range []string{
		"projects",
		"api_keys",
		"idempotency_keys",
		"history_backfill_jobs",
		"asset_activation_jobs",
		"outbox_events",
		"audit_events",
	} {
		var exists bool
		if err := db.Raw("SELECT to_regclass(?) IS NOT NULL", "public."+relation).Scan(&exists).Error; err != nil {
			t.Fatalf("inspect relation %s after down migration: %v", relation, err)
		}
		if exists {
			t.Fatalf("relation %s still exists after down migration", relation)
		}
	}

	for _, function := range []string{
		"protect_api_key_identity()",
		"protect_idempotency_key_identity()",
		"enforce_history_backfill_wallet_blockchain()",
		"protect_history_backfill_job_identity()",
		"protect_asset_activation_job_identity()",
		"protect_outbox_event_identity()",
		"reject_audit_event_mutation()",
	} {
		var exists bool
		if err := db.Raw("SELECT to_regprocedure(?) IS NOT NULL", function).Scan(&exists).Error; err != nil {
			t.Fatalf("inspect function %s after down migration: %v", function, err)
		}
		if exists {
			t.Fatalf("function %s still exists after down migration", function)
		}
	}

	var chainEventsExist bool
	if err := db.Raw("SELECT to_regclass('public.chain_events') IS NOT NULL").Scan(&chainEventsExist).Error; err != nil {
		t.Fatalf("inspect migration 3 relation: %v", err)
	}
	if !chainEventsExist {
		t.Fatal("durable foundation down migration removed migration 3 chain_events")
	}
	var checkpointCompositeIndexExists bool
	if err := db.Raw("SELECT to_regclass('public.uq_chain_sync_checkpoints_id_blockchain') IS NOT NULL").
		Scan(&checkpointCompositeIndexExists).Error; err != nil {
		t.Fatalf("inspect migration-owned checkpoint index after down: %v", err)
	}
	if checkpointCompositeIndexExists {
		t.Fatal("durable foundation down migration retained its checkpoint composite index")
	}
	for _, index := range []string{"uq_wallet_meta_blockchain_main_wallet", "uq_wallets_meta_address"} {
		var exists bool
		if err := db.Raw("SELECT to_regclass(?) IS NOT NULL", "public."+index).Scan(&exists).Error; err != nil {
			t.Fatalf("inspect wallet identity index %s after down: %v", index, err)
		}
		if exists {
			t.Fatalf("durable foundation down migration retained %s", index)
		}
	}

	testutil.ApplyUpMigrationsFrom(t, db, 4)

	for _, relation := range []string{
		"projects",
		"api_keys",
		"idempotency_keys",
		"history_backfill_jobs",
		"asset_activation_jobs",
		"outbox_events",
		"audit_events",
	} {
		var exists bool
		if err := db.Raw("SELECT to_regclass(?) IS NOT NULL", "public."+relation).Scan(&exists).Error; err != nil {
			t.Fatalf("inspect relation %s after up migration: %v", relation, err)
		}
		if !exists {
			t.Fatalf("relation %s missing after up migration", relation)
		}
	}
	if err := db.Raw("SELECT to_regclass('public.uq_chain_sync_checkpoints_id_blockchain') IS NOT NULL").
		Scan(&checkpointCompositeIndexExists).Error; err != nil {
		t.Fatalf("inspect migration-owned checkpoint index after up: %v", err)
	}
	if !checkpointCompositeIndexExists {
		t.Fatal("durable foundation up migration did not restore checkpoint composite index")
	}
	for _, index := range []string{"uq_wallet_meta_blockchain_main_wallet", "uq_wallets_meta_address"} {
		var exists bool
		if err := db.Raw("SELECT to_regclass(?) IS NOT NULL", "public."+index).Scan(&exists).Error; err != nil {
			t.Fatalf("inspect wallet identity index %s after up: %v", index, err)
		}
		if !exists {
			t.Fatalf("durable foundation up migration did not restore %s", index)
		}
	}
}

func readDurableJobFoundationMigration(t *testing.T, name string) []byte {
	t.Helper()

	_, sourceFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate durable foundation test source")
	}
	migrationPath := filepath.Join(filepath.Dir(sourceFile), "..", "..", "migrations", name)
	migration, err := os.ReadFile(migrationPath)
	if err != nil {
		t.Fatalf("read migration %s: %v", name, err)
	}
	return migration
}
