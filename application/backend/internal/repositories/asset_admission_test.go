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
	"gorm.io/gorm"
)

// admissionFixture is one provisioned network carrying revision 1 and its
// native asset — the state every deployment starts in.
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

// admissionERC20Binding mirrors the binding the EVM runtime supplies, so the
// admission path is validated against the same loader production uses.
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

// TestAdmitAssetPublishesASupersedingSnapshot is the core contract. A manifest
// is a complete snapshot, not a delta, so the new revision must carry the
// native asset forward as well as the newly admitted one. Dropping the native
// asset would make the runtime stop recognising it the moment N+1 activates.
func TestAdmitAssetPublishesASupersedingSnapshot(t *testing.T) {
	fixture := newAdmissionFixture(t)

	admitted := fixture.admitContract(t, "0x1111111111111111111111111111111111111111")
	if admitted.Revision != 2 || admitted.AssetCount != 2 || admitted.AlreadyAdmitted {
		t.Fatalf("admission = %+v, want revision 2 carrying 2 assets", admitted)
	}

	// The runtime loader is the real consumer, so prove it against that rather
	// than against the row: it re-validates every entry field-by-field with
	// DisallowUnknownFields and requires exactly one native asset.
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

	// Both the pre-existing native asset and the new token must be present.
	var count int64
	if err := fixture.db.Raw(`
		SELECT count(*) FROM chain_assets WHERE blockchain_id = ?
	`, fixture.blockchainID).Scan(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("chain assets = %d, want the native plus the admitted token", count)
	}

	// Revision 1 must still exist untouched: it is the audit record of what was
	// enforced before, and the trigger forbids editing it.
	if err := fixture.db.Exec(`
		UPDATE asset_allowlist_revisions SET asset_count = 99
		 WHERE blockchain_id = ? AND revision = 1
	`, fixture.blockchainID).Error; err == nil {
		t.Fatal("a published allowlist revision was mutable")
	} else if !strings.Contains(err.Error(), "asset allowlist revisions are immutable") {
		t.Fatalf("update was refused for the wrong reason: %v", err)
	}
}

// TestAdmittedAssetIsInertUntilEnabled proves publishing a revision teaches the
// runtime to DECODE an asset and nothing more. If admission also enabled
// deposits, adding a token would silently start crediting balances for an asset
// nobody had verified on-chain.
func TestAdmittedAssetIsInertUntilEnabled(t *testing.T) {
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

// TestAdmitAssetIsIdempotent proves a repeated admission publishes nothing.
// Revisions are immutable and undeletable, so an admission that blindly
// appended would grow the manifest forever and duplicate the asset in it.
func TestAdmitAssetIsIdempotent(t *testing.T) {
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

// TestSuccessiveAdmissionsAccumulate proves each revision carries every earlier
// asset forward. This is the failure that a delta-shaped manifest would cause
// and that no constraint would catch.
func TestSuccessiveAdmissionsAccumulate(t *testing.T) {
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

// TestAdmissionRefusesWhatCannotBeCorrected pins the validations that run
// before anything is written. A published revision can never be edited or
// deleted, so every one of these would otherwise be permanent.
//
// Note what is absent: there is no case for "key disagrees with identity" or
// "identity is malformed". Those are unconstructable — assets.NewEVMERC20
// derives the key from the address, so the three cannot disagree.
func TestAdmissionRefusesWhatCannotBeCorrected(t *testing.T) {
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

	// A manifest the runtime cannot load must roll back rather than publish.
	// Admitting with no binding for the asset's standard is exactly that case.
	if _, err := provisioning.AdmitCanonicalAsset(
		context.Background(), fixture.db, valid,
	); err == nil {
		t.Fatal("a manifest with no runtime binding was published")
	} else if !errors.Is(err, provisioning.ErrInvalidAdmission) {
		t.Fatalf("unloadable manifest error = %v, want ErrInvalidAdmission", err)
	}

	// Nothing above may have written a revision.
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

// TestStagedRevisionBlocksAdmission proves a revision activating in the future
// is not silently overwritten. It already occupies its number, so building on
// the live head would collide with it — and the collision must be a clean
// refusal, not a primary-key error after partial work.
func TestStagedRevisionBlocksAdmission(t *testing.T) {
	fixture := newAdmissionFixture(t)

	// Stage revision 2 for an hour from now, exactly as an operator scheduling
	// a change would.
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

// seedAdmissionCheckpoint creates a live canonical checkpoint at revision 1,
// which is what a running deployment actually looks like.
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

// TestAdmissionAdoptsTheRevisionAtomically is the property that makes admission
// safe to run on a live deployment.
//
// Two families of gate read the revision: one wants an object's revision to
// equal the checkpoint's, the other wants it to equal the newest activated one.
// Publishing without adopting breaks the second family for EVERY asset on the
// chain, and a restart cannot repair it because the runtime pins to the newest
// revision and then refuses to start against a checkpoint still on the old one.
// So publish and adopt must be one transaction.
func TestAdmissionAdoptsTheRevisionAtomically(t *testing.T) {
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

	// The pre-existing native asset must move too. Left at revision 1 it would
	// silently stop being selectable for withdrawal and sweep.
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

// TestAdmissionRefusesWhileAScannerHoldsTheLease proves adoption is fenced. A
// scanner mid-cycle would otherwise commit a block tagged with the old revision
// under a checkpoint row that already reads the new one.
func TestAdmissionRefusesWhileAScannerHoldsTheLease(t *testing.T) {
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

	// Nothing may have been published: the whole transaction rolls back.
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

// TestAdmissionRefusesAHaltedCheckpoint proves a checkpoint parked for operator
// attention is not quietly re-pointed underneath the person investigating it.
func TestAdmissionRefusesAHaltedCheckpoint(t *testing.T) {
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

// TestAdoptIsIdempotent proves re-running adoption on an already-current
// network is a no-op rather than an error, so it is safe on a startup path.
func TestAdoptIsIdempotent(t *testing.T) {
	fixture := newAdmissionFixture(t)
	checkpoint := fixture.seedCheckpoint(t, "live:evm:canonical:v1")
	fixture.admitContract(t, "0xbbbb000000000000000000000000000000000000")

	adopted, err := provisioning.AdoptAllowlistRevision(
		context.Background(), fixture.db, fixture.blockchainID)
	if err != nil {
		t.Fatalf("re-adopt: %v", err)
	}
	if adopted.Revision != 2 || adopted.CheckpointsMoved != 0 {
		t.Fatalf("re-adoption = %+v, want revision 2 with nothing to move", adopted)
	}
	if got := fixture.checkpointRevision(t, checkpoint); got != 2 {
		t.Fatalf("checkpoint revision = %d, want 2", got)
	}
}
