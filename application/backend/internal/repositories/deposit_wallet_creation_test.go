package repositories_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// A restored database could issue again an index it handed out after its restore point: while a recovery is open no
// address is issued and nothing is kept, and the same call works once the operator accepts the recovery.
func TestAWalletIsRefusedWhileARecoveryIsOpenAndCreatedOnceItIsAccepted(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	asset := testutil.SeedExternalAssetFixture(t, db, "ethereum", durablePtr(18), ledger.AmountModelAtomicInteger)
	seedCountHead(t, db, asset.NetworkID, 12)
	store := repositoriestest.NewExternalStore(t, db, asset.NetworkID)
	accept := testutil.OpenRecoveryHold(t, db)
	claim, params := repositoriestest.ExternalClaim("held-"+uuid.NewString()), repositoriestest.CreationParams(asset.NetworkID, asset.AssetID, "held-customer")

	if created, err := store.CreateDepositWallet(context.Background(), claim, params); !errors.Is(err, repositories.ErrServiceUnavailable) {
		t.Fatalf("a wallet during an open recovery = %+v, %v; want ErrServiceUnavailable (503)", created, err)
	}
	var wallets, deposits, keys, issued int64
	if err := db.Raw(`
		SELECT (SELECT count(*) FROM wallets AS wallet JOIN wallet_meta AS meta ON meta.id = wallet.meta_id
		         WHERE meta.blockchain_id = @network),
		       (SELECT count(*) FROM deposit_wallets WHERE blockchain_id = @network),
		       (SELECT count(*) FROM idempotency_keys WHERE idempotency_key = @key),
		       (SELECT COALESCE(max(last_index), 0) FROM wallet_meta WHERE blockchain_id = @network)`,
		map[string]any{"network": asset.NetworkID, "key": claim.Key}).Row().Scan(&wallets, &deposits, &keys, &issued); err != nil {
		t.Fatal(err)
	}
	if wallets != 0 || deposits != 0 || keys != 0 || issued != 0 {
		t.Fatalf("a refused wallet left %d address(es), %d wallet(s), %d key(s) and index %d; want nothing",
			wallets, deposits, keys, issued)
	}

	accept()
	created, err := store.CreateDepositWallet(context.Background(), claim, params)
	if err != nil || created.StatusCode != 201 {
		t.Fatalf("the same call after the recovery = %+v, %v; want 201", created, err)
	}
}

// Nothing scans a halted network, and starting it over forgets its customer addresses: it issues none and keeps nothing,
// while an address it issued before is answered as it was; the refused call works once the network started over.
func TestAHaltedNetworkIssuesNoAddressUntilItStartsOver(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	asset := testutil.SeedExternalAssetFixture(t, db, "ethereum", durablePtr(18), ledger.AmountModelAtomicInteger)
	seedCountHead(t, db, asset.NetworkID, 12)
	store := repositoriestest.NewExternalStore(t, db, asset.NetworkID)
	create := func(customer string) (repositories.StoredCommandResponse, error) {
		return store.CreateDepositWallet(context.Background(), repositories.IdempotencyClaim{},
			repositoriestest.CreationParams(asset.NetworkID, asset.AssetID, customer))
	}
	before, err := create("before the halt")
	if err != nil || before.StatusCode != 201 {
		t.Fatalf("a wallet on a running network = %+v, %v; want 201", before, err)
	}
	halted, reason := time.Now().UTC(), "node_head_below_checkpoint"
	if err := db.Omit(clause.Associations).Create(&models.ChainSyncCheckpoint{
		ID: uuid.New(), BlockchainID: asset.NetworkID, Stream: "live:evm:canonical:v1", NextPosition: 101,
		AllowlistRevision: 1, HaltedAt: &halted, HaltReason: &reason,
	}).Error; err != nil {
		t.Fatal(err)
	}

	refused, err := create("during the halt")
	var conflict *repositories.ConflictError
	if !errors.As(err, &conflict) || conflict.Code != "network_halted" || !strings.Contains(conflict.Message, reason) {
		t.Fatalf("a wallet on a halted network = %+v, %v; want network_halted naming the halt", refused, err)
	}
	if again, err := create("before the halt"); err != nil || again.StatusCode != 200 || again.ResourceID != before.ResourceID {
		t.Fatalf("the address issued before the halt = %+v, %v; want it as it was", again, err)
	}
	var wallets, issued int64
	if err := db.Raw(`SELECT (SELECT count(*) FROM deposit_wallets WHERE blockchain_id = @network),
		       (SELECT max(last_index) FROM wallet_meta WHERE blockchain_id = @network)`,
		map[string]any{"network": asset.NetworkID}).Row().Scan(&wallets, &issued); err != nil {
		t.Fatal(err)
	}
	if wallets != 1 || issued != 1 {
		t.Fatalf("%d wallet(s) and index %d after the refused call, want the first wallet's alone", wallets, issued)
	}

	var removed string
	if err := db.Raw(`SELECT public.purge_network_data(?, true)::text`, asset.NetworkID).Scan(&removed).Error; err != nil {
		t.Fatalf("start the network over: %v", err)
	}
	if created, err := create("during the halt"); err != nil || created.StatusCode != 201 {
		t.Fatalf("the refused call after starting over = %+v, %v; want 201", created, err)
	}
}

// The answer is the committed wallet: no other session sees its address before the wallet commits, so the scanner
// never tracks an address with no active wallet, and once the call returns both are there together.
func TestAnAddressIsAnsweredOnlyOnceItsWalletCommitted(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	asset := testutil.SeedExternalAssetFixture(t, db, "ethereum", durablePtr(18), ledger.AmountModelAtomicInteger)
	seedCountHead(t, db, asset.NetworkID, 12)
	issue := testutil.DepositAddresses(asset.NetworkID, "committed-")
	var address string
	seenInside := int64(-1)
	sources := map[uuid.UUID]repositories.DepositAddressSource{asset.NetworkID: {AddressType: "evm_hex",
		Create: func(ctx context.Context, tx *gorm.DB, id uuid.UUID) (string, error) {
			created, err := issue(ctx, tx, id)
			if err != nil {
				return "", err
			}
			address = created
			// Another session, as the scanner reads its tracked addresses.
			return created, db.Raw(`SELECT count(*) FROM wallets WHERE address = ?`, created).Row().Scan(&seenInside)
		}}}
	store, err := repositories.NewExternalAPIStore(repositories.NewSQLBlockchainRepository(db),
		[]uuid.UUID{asset.NetworkID}, sources, repositoriestest.RuntimeAssetCapabilities(t, db, []uuid.UUID{asset.NetworkID}))
	if err != nil {
		t.Fatal(err)
	}

	created, err := store.CreateDepositWallet(context.Background(), repositoriestest.ExternalClaim("committed-"+uuid.NewString()),
		repositoriestest.CreationParams(asset.NetworkID, asset.AssetID, "committed-customer"))
	if err != nil || created.StatusCode != 201 {
		t.Fatalf("create the wallet = %+v, %v; want 201", created, err)
	}
	if seenInside != 0 {
		t.Fatalf("another session saw the address %d time(s) before its wallet committed: the scanner could track "+
			"an address whose wallet is not active", seenInside)
	}
	var answered struct {
		Address string `json:"address"`
	}
	if err := json.Unmarshal(created.Body, &answered); err != nil || answered.Address != address {
		t.Fatalf("the answer names %q (%v), want the issued %q", answered.Address, err, address)
	}
	var tracked, active int64
	if err := db.Raw(`
		SELECT (SELECT count(*) FROM wallets WHERE address = @address),
		       (SELECT count(*) FROM deposit_wallets
		         WHERE address = @address AND status = 'active' AND wallet_id IS NOT NULL)`,
		map[string]any{"address": address}).Row().Scan(&tracked, &active); err != nil {
		t.Fatal(err)
	}
	if tracked != 1 || active != 1 {
		t.Fatalf("after the answer the address is tracked %d time(s) and active %d time(s), want 1 and 1", tracked, active)
	}
}

// A block write or an enrollment pass holds the live checkpoint: a wallet's creation reads its floor without a lock,
// so it never waits for either, and records the scanner's last committed block.
func TestCreatingAWalletNeverWaitsForTheScannerCheckpoint(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	asset := testutil.SeedExternalAssetFixture(t, db, "ethereum", durablePtr(18), ledger.AmountModelAtomicInteger)
	seedCountHead(t, db, asset.NetworkID, 12)
	now, hash, position := time.Now().UTC(), "0xblock100", int64(100)
	checkpointID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.ChainSyncCheckpoint{
		ID: checkpointID, BlockchainID: asset.NetworkID, Stream: "live:evm:canonical:v1", NextPosition: 101,
		LastBlockHash: &hash, AllowlistRevision: 1, ObservedPosition: &position, ObservedHash: &hash,
		NodeHeadsObservedAt: &now, LastSuccessfulScanAt: &now, ScannerLag: new(int64(0)),
	}).Error; err != nil {
		t.Fatal(err)
	}
	store := repositoriestest.NewExternalStore(t, db, asset.NetworkID)
	holder := db.Begin()
	if holder.Error != nil {
		t.Fatal(holder.Error)
	}
	defer holder.Rollback()
	testutil.MustExec(t, holder, `SELECT id FROM chain_sync_checkpoints WHERE id = ? FOR UPDATE`, checkpointID)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	created, err := store.CreateDepositWallet(ctx, repositoriestest.ExternalClaim("unlocked-"+uuid.NewString()),
		repositoriestest.CreationParams(asset.NetworkID, asset.AssetID, "unlocked-customer"))
	if err != nil || created.StatusCode != 201 {
		t.Fatalf("a wallet while the checkpoint is held = %+v, %v; it must not wait for the scanner", created, err)
	}
	var floor *int64
	if err := db.Raw(`SELECT history_floor_position FROM deposit_wallets WHERE id = ?`, created.ResourceID).Row().
		Scan(&floor); err != nil || floor == nil || *floor != 100 {
		t.Fatalf("the creation floor = %v (%v), want the scanner's last committed block 100", floor, err)
	}
}
