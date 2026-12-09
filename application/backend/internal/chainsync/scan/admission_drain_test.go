package scan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/assets"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/runtimeassets"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func runtimeRoleDB(t *testing.T, db *gorm.DB) *gorm.DB {
	t.Helper()
	runtime, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, db, testutil.PostgresRuntimeRole)), &gorm.Config{})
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

func erc20Binding() runtimeassets.TokenBinding {
	return runtimeassets.TokenBinding{
		Standard: models.AssetStandardEVMERC20,
		Key: func(identity json.RawMessage, assetKey string) (string, error) {
			var stored struct {
				ContractAddress string `json:"contract_address"`
			}
			if err := runtimeassets.DecodeIdentity(identity, &stored); err != nil {
				return "", err
			}
			asset, err := assets.NewEVMERC20(stored.ContractAddress)
			if err != nil {
				return "", err
			}
			if asset.Key().String() != assetKey {
				return "", errors.New("stored identity is not the canonical ERC-20 form")
			}
			return stored.ContractAddress, nil
		},
	}
}

// An admission holds its network's admission lock shared until it has adopted; meanwhile the scanner starts no step.
// Another network's admission does not stop it.
func TestAScannerStartsNoStepWhileItsNetworkHasAPendingAdmission(t *testing.T) {
	f := newScannerFixture(t, 8, nil)
	pending := func(blockchainID uuid.UUID) *gorm.DB {
		admission := f.db.Begin()
		t.Cleanup(func() { admission.Rollback() })
		testutil.MustExec(t, admission, `SELECT pg_advisory_xact_lock_shared(`+sqlfrag.AdmissionLockKey+`)`, blockchainID)
		return admission
	}

	elsewhere := pending(uuid.New())
	if result, err := f.scanner.RunOnce(context.Background()); err != nil || result.Outcome != OutcomeNoWork {
		t.Fatalf("beside another network's admission: %+v, %v; want a step", result, err)
	}
	elsewhere.Rollback()

	here := pending(f.blockchainID)
	if _, err := f.scanner.RunOnce(context.Background()); !errors.Is(err, ErrLeaseUnavailable) {
		t.Fatalf("beside its own network's admission: %v; want ErrLeaseUnavailable", err)
	}
	if checkpoint := f.checkpoint(t); checkpoint.LeaseOwner != nil {
		t.Fatalf("the scanner leased its checkpoint to %q beside a pending admission", *checkpoint.LeaseOwner)
	}
	here.Rollback()
	if result, err := f.scanner.RunOnce(context.Background()); err != nil || result.Outcome != OutcomeNoWork {
		t.Fatalf("once the admission ended: %+v, %v; want a step", result, err)
	}
}

// A scanner far behind its node, as BSC's and Tron's are after a backlog: every block read takes read, and it
// drains back to back, claiming its lease again after each step. Six admissions run one after another beside it, as
// the runtime role: each must land, and the scanner must keep draining and adopt the last one in-process.
func TestAdmissionsLandBesideADrainingScanner(t *testing.T) {
	for _, read := range []time.Duration{150 * time.Millisecond, 400 * time.Millisecond} {
		t.Run(read.String(), func(t *testing.T) { admitBesideADrainingScanner(t, read) })
	}
}

func admitBesideADrainingScanner(t *testing.T, read time.Duration) {
	ctx := context.Background()
	db := testutil.NewPostgresDB(t)
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Ether', 'ETH')`,
		coinID, "drain-"+coinID.String())
	testutil.MustExec(t, db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, 'evm-98771', 'EVM', 'ETH', ?, true)`, chainID, coinID)
	testutil.MustExec(t, db, `INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'Draining scanner', 'ETH', 'testnet')`, blockchainID, chainID)
	if err := provisioning.Seed(ctx, db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "eip155", Reference: "98771",
		NativeDecimals: 18, RequiredConfirmations: 12,
		ProvisioningReason: "draining scanner test", VerificationSource: "test",
	}}, "draining-scanner-test"); err != nil {
		t.Fatalf("provision the network: %v", err)
	}
	runtime := runtimeRoleDB(t, db)
	decoder, err := newNativeTestDecoder(provisioning.DeriveCanonicalAssetID(blockchainID, "native"))
	if err != nil {
		t.Fatal(err)
	}
	writer, err := canonical.NewWriter(runtime, canonical.WithAddressMode(blockchainID, canonical.AddressCaseInsensitive))
	if err != nil {
		t.Fatal(err)
	}
	const height = 3000
	source := &fakeSource{
		blocks:      map[uint64]BlockEnvelope[testObservation]{},
		blockErrors: map[uint64]error{}, headerCalls: map[uint64]int{}, blockCalls: map[uint64]int{},
	}
	for position := 1; position <= height; position++ {
		source.setBlock(emptyBlock(uint64(position), testHash(position), testHash(position-1)))
	}
	anchor := Head{Position: 1, Hash: testHash(1)}
	source.heads = Heads{Observed: anchor, Safe: &anchor, Finalized: &anchor, ObservedAt: time.Now().UTC()}
	scanner, err := NewScanner(runtime, Source[testObservation](source), decoder, writer, Config{
		Stream: testStream, BlockchainID: blockchainID, AllowlistRevision: 1,
		Owner: "draining-scanner", Provider: "test-rpc", LeaseDuration: time.Minute,
		MaxReorgDepth: 8, AddressMode: canonical.AddressCaseInsensitive,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Provision(ctx); err != nil {
		t.Fatalf("provision the scanner: %v", err)
	}
	scanner.SetReloader(func(context.Context, int64) (Decoder[testObservation], error) { return decoder, nil })
	source.setHeads(height, testHash(height))
	source.mu.Lock()
	source.blockHook = func(ctx context.Context, _ uint64) error {
		select {
		case <-time.After(read):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	source.mu.Unlock()

	scanning, stop := context.WithCancel(ctx)
	var steps atomic.Int64
	failed := make(chan error, 1)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for scanning.Err() == nil {
			_, err := scanner.RunOnce(scanning)
			switch {
			case err == nil:
				steps.Add(1)
			case errors.Is(err, ErrLeaseUnavailable):
				time.Sleep(10 * time.Millisecond)
			case scanning.Err() == nil:
				failed <- err
				return
			}
		}
	}()
	defer func() { stop(); <-stopped }()
	for steps.Load() < 2 {
		time.Sleep(10 * time.Millisecond)
	}

	for i := 0; i < 6; i++ {
		asset, err := assets.NewEVMERC20(fmt.Sprintf("0x%040x", 0xa77f00+i))
		if err != nil {
			t.Fatal(err)
		}
		began := time.Now()
		admitted, err := provisioning.AdmitCanonicalAsset(ctx, runtime, provisioning.AdmitAsset{
			BlockchainID: blockchainID, Asset: asset, AmountModel: ledger.AmountModelAtomicInteger,
			Decimals: 6, CoinID: coinID, Owner: "draining-scanner-test",
		}, erc20Binding())
		if err != nil {
			t.Fatalf("admission %d beside a scanner reading a block every %s, after %s: %v",
				i+1, read, time.Since(began).Round(time.Millisecond), err)
		}
		if admitted.Revision != int64(i+2) {
			t.Fatalf("admission %d published revision %d, want %d", i+1, admitted.Revision, i+2)
		}
	}

	deadline := time.Now().Add(10 * time.Second)
	for scanner.Revision() != 7 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := scanner.Revision(); got != 7 {
		t.Fatalf("the scanner decodes with revision %d, want the last admission's 7", got)
	}
	before := steps.Load()
	time.Sleep(3 * read)
	if steps.Load() == before {
		t.Fatalf("the scanner stopped draining after the admissions (%d steps)", before)
	}
	select {
	case err := <-failed:
		t.Fatalf("the scanner failed beside the admissions: %v", err)
	default:
	}
	var catalog struct {
		Revisions int64 `gorm:"column:revisions"`
		Behind    int64 `gorm:"column:behind"`
	}
	if err := db.Raw(`
		SELECT (SELECT count(*) FROM asset_allowlist_revisions WHERE blockchain_id = @b) AS revisions,
		       (SELECT count(*) FROM chain_sync_checkpoints WHERE blockchain_id = @b AND allowlist_revision <> 7) AS behind`,
		map[string]any{"b": blockchainID}).Scan(&catalog).Error; err != nil {
		t.Fatal(err)
	}
	if catalog.Revisions != 7 || catalog.Behind != 0 {
		t.Fatalf("catalog after six admissions: %d revisions, %d rows behind revision 7", catalog.Revisions, catalog.Behind)
	}
}
