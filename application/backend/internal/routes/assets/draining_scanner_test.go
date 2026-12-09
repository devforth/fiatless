package assets

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/routes"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/tokenmeta"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

var bscFamily = networkFamily{
	chain: "BSC", symbol: "BNB", network: string(models.BSCTestnet),
	namespace: "eip155", reference: "97", stream: "live:evm:canonical:v1", decimals: 18,
}

// A node far ahead of the checkpoint whose every block read takes read; its blocks hold nothing tracked.
type backlog struct {
	head uint64
	read time.Duration
	at   time.Time
}

type noObservation struct{}

func (b backlog) hash(position uint64) string {
	if position == 1 {
		return blockHash
	}
	return fmt.Sprintf("0x%064x", position)
}

func (b backlog) Heads(context.Context) (scan.Heads, error) {
	return scan.Heads{Observed: scan.Head{Position: b.head, Hash: b.hash(b.head)}, ObservedAt: time.Now().UTC()}, nil
}

func (b backlog) Header(_ context.Context, position uint64) (scan.BlockHeader, error) {
	return scan.BlockHeader{Position: position, Hash: b.hash(position), ParentHash: b.hash(position - 1),
		BlockTime: b.at.Add(time.Duration(position) * time.Second)}, nil
}

func (b backlog) Block(ctx context.Context, position uint64) (scan.BlockEnvelope[noObservation], error) {
	select {
	case <-time.After(b.read):
	case <-ctx.Done():
		return scan.BlockEnvelope[noObservation]{}, ctx.Err()
	}
	header, _ := b.Header(ctx, position)
	return scan.BlockEnvelope[noObservation]{Position: position, Hash: header.Hash, ParentHash: header.ParentHash,
		BlockTime: header.BlockTime}, nil
}

type emptyDecoder struct{}

func (emptyDecoder) Decode(noObservation) (scan.DecodedTransaction, error) {
	return scan.DecodedTransaction{}, errors.New("a backlog block holds no transactions")
}

type countedSteps struct {
	scanner *scan.Scanner[noObservation]
	steps   atomic.Int64
}

func (c *countedSteps) RunOnce(ctx context.Context) (scan.Result, error) {
	result, err := c.scanner.RunOnce(ctx)
	if err == nil {
		c.steps.Add(1)
	}
	return result, err
}

func runtimeDB(t *testing.T, db *gorm.DB) *gorm.DB {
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

// A BSC or Tron scanner catching up drains back to back and reads each block in 400 ms, so its lease is nearly
// always live. Two admissions, one after the other, must still land, and the scanner must adopt both in-process.
func TestTwoListingsLandBesideADrainingScanner(t *testing.T) {
	for _, network := range []struct {
		name           string
		family         networkFamily
		mode           canonical.AddressMode
		console        tokenmeta.Description
		secondStandard string
		secondContract string
	}{
		{"tron", tronFamily, canonical.AddressExact, tokenmeta.Description{
			Standard: models.AssetStandardTronTRC20, Contract: usdtNile, Name: "Tether USD", Symbol: "USDT", Decimals: 6,
		}, "tron_trc20", "TEkxiTehnzSmSe2XqrBj4w32RUN966rdz8"},
		{"bsc", bscFamily, canonical.AddressCaseInsensitive, tokenmeta.Description{
			Standard: models.AssetStandardEVMERC20, Contract: "0x337610d27c682e347c9cd60bd4b3b107c9d34ddd",
			Name: "Tether USD", Symbol: "USDT", Decimals: 18,
		}, "evm_erc20", "0x64544969ed7ebf5f083679233325356ebe738930"},
	} {
		t.Run(network.name, func(t *testing.T) {
			listBesideADrainingScanner(t, network.family, network.mode, network.console, network.secondStandard, network.secondContract)
		})
	}
}

func listBesideADrainingScanner(
	t *testing.T, family networkFamily, mode canonical.AddressMode,
	console tokenmeta.Description, secondStandard, secondContract string,
) {
	db := testutil.NewPostgresDB(t)
	networkID, coin := canonicalNetwork(t, db, family)
	runtime := runtimeDB(t, db)
	writer, err := canonical.NewWriter(runtime, canonical.WithAddressMode(networkID, mode))
	if err != nil {
		t.Fatal(err)
	}
	scanner, err := scan.NewScanner(runtime, scan.Envelopes[noObservation](backlog{
		head: 5000, read: 400 * time.Millisecond, at: time.Now().UTC().Add(-time.Hour),
	}), scan.Decoder[noObservation](emptyDecoder{}), writer, scan.Config{
		Stream: family.stream, BlockchainID: networkID, AllowlistRevision: 1,
		Owner: "draining-scanner", Provider: "test-rpc", LeaseDuration: time.Minute,
		MaxReorgDepth: 8, AddressMode: mode,
	})
	if err != nil {
		t.Fatal(err)
	}
	scanner.SetReloader(func(context.Context, int64) (scan.Decoder[noObservation], error) { return emptyDecoder{}, nil })

	scanning, stop := context.WithCancel(context.Background())
	counted := &countedSteps{scanner: scanner}
	failed := make(chan error, 1)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for scanning.Err() == nil {
			result, err := scan.Drain(scanning, counted, 32)
			if err != nil && !errors.Is(err, scan.ErrLeaseUnavailable) && scanning.Err() == nil {
				failed <- err
				return
			}
			if !result.StoppedShort() {
				// The poll interval, shortened.
				time.Sleep(100 * time.Millisecond)
			}
		}
	}()
	defer func() { stop(); <-stopped }()
	for counted.steps.Load() < 2 {
		select {
		case err := <-failed:
			t.Fatalf("the scanner failed before the listing: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}

	router := routes.NewRouter()
	handler := NewHandler(runtime, map[uuid.UUID]tokenmeta.Describer{networkID: &fakeDescriber{description: console}})
	handler.Register(router)
	h := &harness{db: db, networkID: networkID, coin: coin, handler: handler, router: router}
	status, body := h.do(t, http.MethodPost, h.admitPath(), fmt.Sprintf(
		`{"contract":%q,"coin":%q,"decimals":%d,"reason":"listing beside a catch-up"}`,
		console.Contract, coin, console.Decimals))
	if status != http.StatusAccepted || body["status"] != statusAdopted || body["revision"] != float64(2) {
		t.Fatalf("the console's admission beside a draining scanner = %d %v", status, body)
	}

	admitted, err := ops.AdmitAsset(context.Background(), runtime, ops.AdmitAssetRequest{
		BlockchainID: networkID, Standard: models.AssetStandard(secondStandard), Contract: secondContract, Decimals: 6,
		Describer: testutil.TokenContract{Decimals: 6}, Coin: coin, Operator: "operator:console",
		Reason: "listing beside a catch-up",
	})
	if err != nil || admitted.Revision != 3 {
		t.Fatalf("a second admission beside a draining scanner = %+v, %v; want revision 3", admitted, err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for scanner.Revision() != 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := scanner.Revision(); got != 3 {
		t.Fatalf("the scanner decodes with revision %d, want the second admission's 3", got)
	}
	before := counted.steps.Load()
	time.Sleep(time.Second)
	if counted.steps.Load() == before {
		t.Fatalf("the scanner stopped draining after the listings (%d steps)", before)
	}
	select {
	case err := <-failed:
		t.Fatalf("the scanner failed beside the listings: %v", err)
	default:
	}
}
