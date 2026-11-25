package repositories_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"fiatless/internal/assets"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/chainsync/runtimeassets"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

type admissionFixture struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	coinID       uuid.UUID
}

func newAdmissionFixture(t *testing.T) admissionFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)

	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	if err := db.Exec(`
		INSERT INTO coins (id, code, name, symbol, is_active)
		VALUES (?, ?, 'Admission ETH', 'AETH', true)
	`, coinID, "admission-native-"+uuid.NewString()).Error; err != nil {
		t.Fatalf("seed coin: %v", err)
	}
	if err := db.Exec(`
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Admission chain', 'AETH', ?, true)
	`, chainID, "evm-98765", coinID).Error; err != nil {
		t.Fatalf("seed chain: %v", err)
	}
	if err := db.Exec(`
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'Admission test', 'AETH', 'testnet')
	`, blockchainID, chainID).Error; err != nil {
		t.Fatalf("seed blockchain: %v", err)
	}
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "eip155", Reference: "98765",
		NativeDecimals: 18, RequiredConfirmations: 12,
		ProvisioningReason: "admission test", VerificationSource: "test",
	}}, "admission-test"); err != nil {
		t.Fatalf("provision network: %v", err)
	}
	return admissionFixture{db: db, blockchainID: blockchainID, coinID: coinID}
}

func admissionERC20Binding() runtimeassets.TokenBinding {
	return runtimeassets.TokenBinding{
		Standard: models.AssetStandardEVMERC20,
		Key: func(identity json.RawMessage, assetKey string) (string, error) {
			var stored struct {
				ContractAddress string `json:"contract_address"`
			}
			if err := runtimeassets.DecodeIdentity(identity, &stored); err != nil {
				return "", err
			}
			canonical, err := assets.NewEVMERC20(stored.ContractAddress)
			if err != nil {
				return "", err
			}
			if canonical.Key().String() != assetKey {
				return "", errors.New("stored identity is not the canonical ERC-20 form")
			}
			return stored.ContractAddress, nil
		},
	}
}

func (f admissionFixture) admitContract(
	t *testing.T, contract string,
) provisioning.AdmissionResult {
	t.Helper()
	asset, err := assets.NewEVMERC20(contract)
	if err != nil {
		t.Fatalf("build canonical ERC-20 identity: %v", err)
	}
	result, err := provisioning.AdmitCanonicalAsset(
		context.Background(), f.db, provisioning.AdmitAsset{
			BlockchainID: f.blockchainID, Asset: asset,
			AmountModel: ledger.AmountModelAtomicInteger, Decimals: 6,
			CoinID: f.coinID, Owner: "admission-test",
		}, admissionERC20Binding())
	if err != nil {
		t.Fatalf("admit %s: %v", contract, err)
	}
	return result
}

// A manifest is a full snapshot, not a delta: the new revision must carry the native asset forward.
func TestAdmitAssetPublishesASupersedingSnapshot(t *testing.T) {
	t.Parallel()
	fixture := newAdmissionFixture(t)

	admitted := fixture.admitContract(t, "0x1111111111111111111111111111111111111111")
	if admitted.Revision != 2 || admitted.AssetCount != 2 || admitted.AlreadyAdmitted {
		t.Fatalf("admission = %+v, want revision 2 carrying 2 assets", admitted)
	}

	snapshot, err := runtimeassets.Load(
		context.Background(), fixture.db, fixture.blockchainID,
		admissionERC20Binding(),
	)
	if err != nil {
		t.Fatalf("runtime rejected the published revision: %v", err)
	}
	if snapshot.Revision != 2 {
		t.Fatalf("runtime revision = %d, want 2", snapshot.Revision)
	}

	var count int64
	if err := fixture.db.Raw(`
		SELECT count(*) FROM chain_assets WHERE blockchain_id = ?
	`, fixture.blockchainID).Scan(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("chain assets = %d, want the native plus the admitted token", count)
	}

	if err := fixture.db.Exec(`
		UPDATE asset_allowlist_revisions SET asset_count = 99
		 WHERE blockchain_id = ? AND revision = 1
	`, fixture.blockchainID).Error; err == nil {
		t.Fatal("a published allowlist revision was mutable")
	} else if !strings.Contains(err.Error(), "asset allowlist revisions are immutable") {
		t.Fatalf("update was refused for the wrong reason: %v", err)
	}
}

func TestAdmittedAssetIsInertUntilEnabled(t *testing.T) {
	t.Parallel()
	fixture := newAdmissionFixture(t)
	admitted := fixture.admitContract(t, "0x2222222222222222222222222222222222222222")

	var state models.ChainAssetState
	if err := fixture.db.First(&state,
		"chain_asset_id = ?", admitted.ChainAssetID).Error; err != nil {
		t.Fatalf("load admitted asset state: %v", err)
	}
	if state.State != models.ChainAssetStatePendingValidation ||
		state.DepositEnabled || state.WithdrawEnabled || state.SweepEnabled {
		t.Fatalf("admitted asset is not inert: %+v", state)
	}
	if state.AllowlistRevision != admitted.Revision {
		t.Fatalf("state revision = %d, want %d", state.AllowlistRevision, admitted.Revision)
	}
}

func TestAdmitAssetIsIdempotent(t *testing.T) {
	t.Parallel()
	fixture := newAdmissionFixture(t)
	const contract = "0x3333333333333333333333333333333333333333"

	first := fixture.admitContract(t, contract)
	second := fixture.admitContract(t, contract)

	if !second.AlreadyAdmitted {
		t.Fatal("a repeated admission was not reported as already admitted")
	}
	if second.Revision != first.Revision ||
		second.ChainAssetID != first.ChainAssetID {
		t.Fatalf("repeat = %+v, want the same revision and asset as %+v", second, first)
	}
	var revisions int64
	if err := fixture.db.Raw(`
		SELECT count(*) FROM asset_allowlist_revisions WHERE blockchain_id = ?
	`, fixture.blockchainID).Scan(&revisions).Error; err != nil {
		t.Fatal(err)
	}
	if revisions != 2 {
		t.Fatalf("revisions = %d, want exactly 2 (the seeded one and one admission)", revisions)
	}
}

func TestSuccessiveAdmissionsAccumulate(t *testing.T) {
	t.Parallel()
	fixture := newAdmissionFixture(t)
	fixture.admitContract(t, "0x4444444444444444444444444444444444444444")
	third := fixture.admitContract(t, "0x5555555555555555555555555555555555555555")

	if third.Revision != 3 || third.AssetCount != 3 {
		t.Fatalf("second admission = %+v, want revision 3 with 3 assets", third)
	}
	snapshot, err := runtimeassets.Load(
		context.Background(), fixture.db, fixture.blockchainID,
		admissionERC20Binding(),
	)
	if err != nil {
		t.Fatalf("runtime rejected the accumulated revision: %v", err)
	}
	if snapshot.Revision != 3 {
		t.Fatalf("runtime revision = %d, want 3", snapshot.Revision)
	}
}

func TestAdmissionRefusesWhatCannotBeCorrected(t *testing.T) {
	t.Parallel()
	fixture := newAdmissionFixture(t)
	erc20, err := assets.NewEVMERC20("0x6666666666666666666666666666666666666666")
	if err != nil {
		t.Fatal(err)
	}
	valid := provisioning.AdmitAsset{
		BlockchainID: fixture.blockchainID, Asset: erc20,
		AmountModel: ledger.AmountModelAtomicInteger, Decimals: 6,
		CoinID: fixture.coinID, Owner: "admission-test",
	}

	for _, test := range []struct {
		name   string
		mutate func(*provisioning.AdmitAsset)
	}{
		{"no network", func(a *provisioning.AdmitAsset) { a.BlockchainID = uuid.Nil }},
		{"no coin", func(a *provisioning.AdmitAsset) { a.CoinID = uuid.Nil }},
		{"no asset at all", func(a *provisioning.AdmitAsset) {
			a.Asset = assets.CanonicalAsset{}
		}},
		{"the native asset is provisioned, not admitted", func(a *provisioning.AdmitAsset) {
			a.Asset = assets.NewNative()
		}},
		{"negative decimals", func(a *provisioning.AdmitAsset) { a.Decimals = -1 }},
		{"decimals beyond numeric range", func(a *provisioning.AdmitAsset) { a.Decimals = 39 }},
		{"non-atomic amount model", func(a *provisioning.AdmitAsset) {
			a.AmountModel = ledger.AmountModel("decimal_string")
		}},
		{"owner beyond the audit column", func(a *provisioning.AdmitAsset) {
			a.Owner = strings.Repeat("o", 256)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			candidate := valid
			test.mutate(&candidate)
			if _, err := provisioning.AdmitCanonicalAsset(
				context.Background(), fixture.db, candidate, admissionERC20Binding(),
			); err == nil {
				t.Fatal("admission accepted an uncorrectable input")
			} else if !errors.Is(err, provisioning.ErrInvalidAdmission) {
				t.Fatalf("error = %v, want ErrInvalidAdmission", err)
			}
		})
	}

	// No binding for the standard: the runtime cannot load this manifest, so admission must roll back.
	if _, err := provisioning.AdmitCanonicalAsset(
		context.Background(), fixture.db, valid,
	); err == nil {
		t.Fatal("a manifest with no runtime binding was published")
	} else if !errors.Is(err, provisioning.ErrInvalidAdmission) {
		t.Fatalf("unloadable manifest error = %v, want ErrInvalidAdmission", err)
	}

	var revisions int64
	if err := fixture.db.Raw(`
		SELECT count(*) FROM asset_allowlist_revisions WHERE blockchain_id = ?
	`, fixture.blockchainID).Scan(&revisions).Error; err != nil {
		t.Fatal(err)
	}
	if revisions != 1 {
		t.Fatalf("revisions = %d, want only the seeded one", revisions)
	}
	var chainAssets int64
	if err := fixture.db.Raw(`
		SELECT count(*) FROM chain_assets WHERE blockchain_id = ?
	`, fixture.blockchainID).Scan(&chainAssets).Error; err != nil {
		t.Fatal(err)
	}
	if chainAssets != 1 {
		t.Fatalf("chain assets = %d, want only the native one", chainAssets)
	}
}

func TestStagedRevisionBlocksAdmission(t *testing.T) {
	t.Parallel()
	fixture := newAdmissionFixture(t)

	staged := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	if err := fixture.db.Exec(`
		INSERT INTO asset_allowlist_revisions (
			blockchain_id, revision, manifest, asset_count, content_hash,
			created_by, activated_at, created_at
		) VALUES (?, 2, '[]'::jsonb, 0, ?, 'staging-test', ?, now())
	`, fixture.blockchainID, "staged-"+uuid.NewString(), staged).Error; err != nil {
		t.Fatalf("stage a future revision: %v", err)
	}

	late, err := assets.NewEVMERC20("0x7777777777777777777777777777777777777777")
	if err != nil {
		t.Fatal(err)
	}
	_, err = provisioning.AdmitCanonicalAsset(
		context.Background(), fixture.db, provisioning.AdmitAsset{
			BlockchainID: fixture.blockchainID, Asset: late,
			AmountModel: ledger.AmountModelAtomicInteger, Decimals: 6,
			CoinID: fixture.coinID, Owner: "admission-test",
		}, admissionERC20Binding())
	if !errors.Is(err, provisioning.ErrAllowlistRaced) {
		t.Fatalf("error = %v, want ErrAllowlistRaced", err)
	}
	if err != nil && !strings.Contains(err.Error(), "staged ahead") {
		t.Fatalf("refusal did not name the cause: %v", err)
	}
}

func (f admissionFixture) seedCheckpoint(t *testing.T, stream string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	blockID := uuid.New()
	if err := f.db.Exec(`
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, 100, ?, ?, now(), 'canonical', 'provisional', now(), now())
	`, blockID, f.blockchainID, "0x"+strings.Repeat("a", 64), "0x"+strings.Repeat("b", 64)).
		Error; err != nil {
		t.Fatalf("seed anchor block: %v", err)
	}
	if err := f.db.Exec(`
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id,
			last_block_hash, allowlist_revision, version, observed_position,
			observed_hash, node_heads_observed_at, last_successful_scan_at,
			scanner_stale, scanner_lag, created_at, updated_at
		) VALUES (?, ?, ?, 101, ?, ?, 1, 1, 100, ?, now(), now(), false, 0, now(), now())
	`, id, f.blockchainID, stream, blockID,
		"0x"+strings.Repeat("a", 64), "0x"+strings.Repeat("a", 64)).Error; err != nil {
		t.Fatalf("seed checkpoint: %v", err)
	}
	return id
}

func (f admissionFixture) checkpointRevision(t *testing.T, id uuid.UUID) int64 {
	t.Helper()
	var revision int64
	if err := f.db.Raw(`
		SELECT allowlist_revision FROM chain_sync_checkpoints WHERE id = ?
	`, id).Scan(&revision).Error; err != nil {
		t.Fatalf("read checkpoint revision: %v", err)
	}
	return revision
}

// Publishing without adopting is a chain-wide outage a restart cannot fix, so both are one transaction.
func TestAdmissionAdoptsTheRevisionAtomically(t *testing.T) {
	t.Parallel()
	fixture := newAdmissionFixture(t)
	checkpoint := fixture.seedCheckpoint(t, "live:evm:canonical:v1")
	if got := fixture.checkpointRevision(t, checkpoint); got != 1 {
		t.Fatalf("seeded checkpoint revision = %d, want 1", got)
	}

	admitted := fixture.admitContract(t, "0x8888888888888888888888888888888888888888")
	if admitted.Revision != 2 {
		t.Fatalf("published revision = %d, want 2", admitted.Revision)
	}
	if got := fixture.checkpointRevision(t, checkpoint); got != 2 {
		t.Fatalf("checkpoint revision = %d, want 2 — publishing without adopting is an outage", got)
	}
	if admitted.Adoption.CheckpointsMoved != 1 {
		t.Fatalf("adoption = %+v, want one checkpoint moved", admitted.Adoption)
	}

	var stale int64
	if err := fixture.db.Raw(`
		SELECT count(*) FROM chain_asset_states
		 WHERE blockchain_id = ? AND allowlist_revision <> 2
	`, fixture.blockchainID).Scan(&stale).Error; err != nil {
		t.Fatal(err)
	}
	if stale != 0 {
		t.Fatalf("%d asset states left behind at the old revision", stale)
	}
}

func TestAdmissionRefusesWhileAScannerHoldsTheLease(t *testing.T) {
	t.Parallel()
	fixture := newAdmissionFixture(t)
	checkpoint := fixture.seedCheckpoint(t, "live:evm:canonical:v1")
	if err := fixture.db.Exec(`
		UPDATE chain_sync_checkpoints
		   SET lease_owner = 'busy-scanner',
		       lease_acquired_at = now(),
		       lease_expires_at = now() + interval '5 minutes'
		 WHERE id = ?
	`, checkpoint).Error; err != nil {
		t.Fatalf("hold the scanner lease: %v", err)
	}

	erc20, err := assets.NewEVMERC20("0x9999999999999999999999999999999999999999")
	if err != nil {
		t.Fatal(err)
	}
	_, err = provisioning.AdmitCanonicalAsset(
		context.Background(), fixture.db, provisioning.AdmitAsset{
			BlockchainID: fixture.blockchainID, Asset: erc20,
			AmountModel: ledger.AmountModelAtomicInteger, Decimals: 6,
			CoinID: fixture.coinID, Owner: "admission-test",
		}, admissionERC20Binding())
	if !errors.Is(err, provisioning.ErrScannerBusy) {
		t.Fatalf("error = %v, want ErrScannerBusy", err)
	}

	var revisions int64
	if err := fixture.db.Raw(`
		SELECT count(*) FROM asset_allowlist_revisions WHERE blockchain_id = ?
	`, fixture.blockchainID).Scan(&revisions).Error; err != nil {
		t.Fatal(err)
	}
	if revisions != 1 {
		t.Fatalf("revisions = %d, want only the seeded one", revisions)
	}
	if got := fixture.checkpointRevision(t, checkpoint); got != 1 {
		t.Fatalf("checkpoint revision = %d, want 1 unchanged", got)
	}
}

// A pool logged in as the runtime role, the only role the binary connects as.
func runtimeRoleDB(t *testing.T, db *gorm.DB) *gorm.DB {
	t.Helper()
	runtime, err := gorm.Open(postgres.Open(
		testutil.PostgresRoleDSN(t, db, testutil.PostgresRuntimeRole)), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := runtime.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	return runtime
}

// As the console and the CLI do: on the runtime role, which alone can see its own waits in pg_stat_activity.
func (f admissionFixture) admitConcurrently(t *testing.T, contract string) (<-chan error, *gorm.DB) {
	t.Helper()
	runtime := runtimeRoleDB(t, f.db)
	asset, err := assets.NewEVMERC20(contract)
	if err != nil {
		t.Fatal(err)
	}
	admitted := make(chan error, 1)
	go func() {
		_, err := provisioning.AdmitCanonicalAsset(context.Background(), runtime, provisioning.AdmitAsset{
			BlockchainID: f.blockchainID, Asset: asset,
			AmountModel: ledger.AmountModelAtomicInteger, Decimals: 6,
			CoinID: f.coinID, Owner: "admission-test",
		}, admissionERC20Binding())
		admitted <- err
	}()
	return admitted, runtime
}

// A scanner tick commits a block holding its checkpoint row, and the block's foreign key key-shares the network row.
func TestAnAdmissionNeverMakesTheScannerWait(t *testing.T) {
	t.Parallel()
	fixture := newAdmissionFixture(t)
	checkpoint := fixture.seedCheckpoint(t, "live:evm:canonical:v1")
	testutil.MustExec(t, fixture.db, `
		UPDATE chain_sync_checkpoints
		   SET lease_owner = 'scanner', lease_acquired_at = now(),
		       lease_expires_at = now() + interval '5 minutes'
		 WHERE id = ?`, checkpoint)

	tick := fixture.db.Begin()
	defer tick.Rollback()
	testutil.MustExec(t, tick, `SELECT id FROM chain_sync_checkpoints WHERE id = ? FOR UPDATE`, checkpoint)

	admitted, runtime := fixture.admitConcurrently(t, "0xbbbb000000000000000000000000000000000000")
	waitForSweepReservationLockWait(t, runtime, "lease_expires_at, halted_at")

	// Under deadlock_timeout: a block that waits here is the deadlock forming.
	testutil.MustExec(t, tick, `SET LOCAL lock_timeout = '200ms'`)
	if err := tick.Exec(`
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, 101, ?, ?, now(), 'canonical', 'provisional', now(), now())
	`, uuid.New(), fixture.blockchainID, "0x"+strings.Repeat("c", 64), "0x"+strings.Repeat("a", 64)).
		Error; err != nil {
		t.Fatalf("the scanner's block waited on the admission's network lock: %v", err)
	}
	testutil.MustExec(t, tick, `
		UPDATE chain_sync_checkpoints
		   SET lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL
		 WHERE id = ?`, checkpoint)
	if err := tick.Commit().Error; err != nil {
		t.Fatalf("commit the scanner tick: %v", err)
	}

	if err := <-admitted; err != nil {
		t.Fatalf("admission beside a scanner tick: %v", err)
	}
	if got := fixture.checkpointRevision(t, checkpoint); got != 2 {
		t.Fatalf("checkpoint revision = %d, want 2", got)
	}
}

// A wallet activation share-locks its assets' states and then locks the checkpoint. An admission waits for the states
// before it takes the checkpoint, so the activation never waits on it.
func TestAnAdmissionQueuesBehindAWalletActivation(t *testing.T) {
	t.Parallel()
	fixture := newAdmissionFixture(t)
	checkpoint := fixture.seedCheckpoint(t, "live:evm:canonical:v1")

	activation := fixture.db.Begin()
	defer activation.Rollback()
	testutil.MustExec(t, activation, `
		SELECT 1 FROM chain_asset_states WHERE blockchain_id = ? ORDER BY chain_asset_id FOR SHARE`,
		fixture.blockchainID)

	admitted, runtime := fixture.admitConcurrently(t, "0xcccc000000000000000000000000000000000000")
	waitForSweepReservationLockWait(t, runtime, "chain_asset_states")
	// Under deadlock_timeout: a wait here is the deadlock forming.
	testutil.MustExec(t, activation, `SET LOCAL lock_timeout = '200ms'`)
	if err := activation.Exec(`SELECT id FROM chain_sync_checkpoints WHERE id = ? FOR UPDATE`, checkpoint).
		Error; err != nil {
		t.Fatalf("the activation waited on the admission's checkpoint lock: %v", err)
	}
	if err := activation.Commit().Error; err != nil {
		t.Fatalf("commit the wallet activation: %v", err)
	}

	if err := <-admitted; err != nil {
		t.Fatalf("an admission queued behind a wallet activation: %v", err)
	}
	if got := fixture.checkpointRevision(t, checkpoint); got != 2 {
		t.Fatalf("checkpoint revision = %d, want 2", got)
	}
	var revisions int64
	if err := fixture.db.Raw(`
		SELECT count(*) FROM asset_allowlist_revisions WHERE blockchain_id = ?
	`, fixture.blockchainID).Scan(&revisions).Error; err != nil {
		t.Fatal(err)
	}
	if revisions != 2 {
		t.Fatalf("revisions = %d, want the seeded one and one admission", revisions)
	}
}

func TestAdmissionRefusesAHaltedCheckpoint(t *testing.T) {
	t.Parallel()
	fixture := newAdmissionFixture(t)
	checkpoint := fixture.seedCheckpoint(t, "live:evm:canonical:v1")
	if err := fixture.db.Exec(`
		UPDATE chain_sync_checkpoints
		   SET halted_at = now(), halt_reason = 'operator investigation'
		 WHERE id = ?
	`, checkpoint).Error; err != nil {
		t.Fatalf("halt the checkpoint: %v", err)
	}

	erc20, err := assets.NewEVMERC20("0xaaaa000000000000000000000000000000000000")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provisioning.AdmitCanonicalAsset(
		context.Background(), fixture.db, provisioning.AdmitAsset{
			BlockchainID: fixture.blockchainID, Asset: erc20,
			AmountModel: ledger.AmountModelAtomicInteger, Decimals: 6,
			CoinID: fixture.coinID, Owner: "admission-test",
		}, admissionERC20Binding(),
	); !errors.Is(err, provisioning.ErrCheckpointHalted) {
		t.Fatalf("error = %v, want ErrCheckpointHalted", err)
	}
}
