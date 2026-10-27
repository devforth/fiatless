package tron

import (
	"context"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"

	"fiatless/internal/assets"
	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/scan"
	chaintron "fiatless/internal/chainsync/tron"
	"fiatless/internal/historybackfill"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	tronaddress "fiatless/pkg/blockchains/tron/address"
)

// A USDT-only wallet (asset_ids [USDT], which createWallet accepts) must complete its history, or no sweep selects it.
func TestATokenOnlyTronWalletCompletesItsHistory(t *testing.T) {
	for _, withTRX := range []bool{false, true} {
		t.Run(map[bool]string{false: "USDT only", true: "TRX and USDT"}[withTRX], func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			networkID, nativeID, tokenID := seedTronNetworkWithToken(t, db, usdtContract)
			walletID := seedQueuedTronWallet(t, db, networkID, tokenID)
			if withTRX {
				mustSeed(t, db, &models.DepositWalletRequestedAsset{DepositWalletID: walletID, BlockchainID: networkID,
					ChainAssetID: nativeID, AllowlistRevision: 1, CreatedAt: time.Now().UTC()})
			}
			seedTronLiveCheckpoint(t, db, networkID)
			activateTronWallet(t, db, networkID, walletID)

			// Below H = 1000: block 900 holds 5 TRX in (the TRX walk), block 950 holds 10 USDT in (the token walk).
			trx := transferObservation(otherAddress, walletAddress, "5000000")
			usdt := usdtTransferObservation(t, otherAddress, walletAddress, 10_000_000)
			discovery := &stubDiscovery{trx: map[int][]int64{0: {900}},
				token: map[string]map[int][]int64{usdtContract: {0: {950}}}}
			blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{
				900: {Position: 900, Hash: trx.BlockHash, BlockTime: time.Now().UTC(),
					Observations: []chaintron.Observation{trx}},
				950: {Position: 950, Hash: usdt.BlockHash, BlockTime: time.Now().UTC(),
					Observations: []chaintron.Observation{usdt}},
			}}
			worker := newTronTokenWorker(t, db, networkID, nativeID, tokenID, discovery, blocks)
			for cycle := 0; cycle < 4; cycle++ {
				if _, err := worker.RunOnce(context.Background()); err != nil {
					t.Fatalf("history cycle %d: %v", cycle, err)
				}
			}

			var deposit models.DepositWallet
			if err := db.First(&deposit, "id = ?", walletID).Error; err != nil {
				t.Fatalf("read the deposit wallet: %v", err)
			}
			if deposit.HistorySyncStatus != models.DepositHistorySyncStatusCompleted {
				t.Fatalf("history_sync_status = %q (code %v), want completed: every sweep query requires it",
					deposit.HistorySyncStatus, deposit.HistorySyncFailureCode)
			}
			// The token walk credits the wallet; the TRX walk still runs, naming the wallet only if it asked for TRX.
			for _, want := range []struct {
				asset  uuid.UUID
				amount string
				named  bool
			}{{tokenID, "10", true}, {nativeID, "5", withTRX}} {
				var credits []struct {
					Amount string
					Named  bool
				}
				if err := db.Raw(`
					SELECT trim_scale(amount)::text AS amount, wallet_id IS NOT NULL AS named FROM chain_effects
					 WHERE address = ? AND chain_asset_id = ? AND amount > 0`, walletAddress, want.asset).
					Scan(&credits).Error; err != nil {
					t.Fatalf("read the imported credits: %v", err)
				}
				if len(credits) != 1 || credits[0].Amount != want.amount || credits[0].Named != want.named {
					t.Fatalf("asset %s credits %+v, want one of %s with the wallet named=%v",
						want.asset, credits, want.amount, want.named)
				}
			}
		})
	}
}

// A job's assets are frozen with it, so a refusal of one repeats on every retry: it fails at once and names it.
func TestARefusedTronHistoryAssetFailsAtOnceAndNamesTheAsset(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	// The key says USDT, the identity another contract: walking it would read the wrong token's history.
	networkID, nativeID, tokenID := seedTronNetworkWithToken(t, db, otherAddress)
	walletID := seedQueuedTronWallet(t, db, networkID, tokenID)
	seedTronLiveCheckpoint(t, db, networkID)
	activateTronWallet(t, db, networkID, walletID)
	worker := newTronConvergenceWorker(t, db, networkID, nativeID, &stubDiscovery{}, &stubBlocks{})

	_, err := worker.RunOnce(context.Background())
	if err == nil || !strings.Contains(err.Error(), "failed permanently with code history_tron_asset_snapshot_invalid") ||
		!strings.Contains(err.Error(), tokenID.String()) {
		t.Fatalf("first delivery = %v, want a permanent history_tron_asset_snapshot_invalid naming asset %s",
			err, tokenID)
	}
	var job struct {
		Status       string
		AttemptCount int
	}
	if err := db.Raw(`SELECT status, attempt_count FROM history_backfill_jobs WHERE deposit_wallet_id = ?`,
		walletID).Scan(&job).Error; err != nil {
		t.Fatalf("read the job: %v", err)
	}
	if job.Status != "failed" || job.AttemptCount != 1 {
		t.Fatalf("job = %+v, want failed on its first attempt, not retried into an unnamed exhaustion", job)
	}
	var deposit models.DepositWallet
	if err := db.First(&deposit, "id = ?", walletID).Error; err != nil {
		t.Fatalf("read the deposit wallet: %v", err)
	}
	if deposit.HistorySyncFailureCode == nil || *deposit.HistorySyncFailureCode != "history_tron_asset_snapshot_invalid" ||
		deposit.HistorySyncFailureMessage == nil || !strings.Contains(*deposit.HistorySyncFailureMessage, tokenID.String()) ||
		!strings.Contains(*deposit.HistorySyncFailureMessage, "history-resume") {
		t.Fatalf("wallet failure = %v / %v, want the code, the asset and the next step",
			deposit.HistorySyncFailureCode, deposit.HistorySyncFailureMessage)
	}
}

// TRX and a TRC-20 keyed as USDT, both listed and depositable at revision 1; identity is the contract the row stores.
func seedTronNetworkWithToken(t *testing.T, db *gorm.DB, identity string) (networkID, nativeID, tokenID uuid.UUID) {
	t.Helper()
	now := time.Now().UTC().Add(-time.Second)
	coinID, chainID := uuid.New(), uuid.New()
	networkID, nativeID, tokenID = uuid.New(), uuid.New(), uuid.New()
	mustSeed(t, db, &models.Coin{ID: coinID, Code: "trx-token-only-" + uuid.NewString(), Name: "TRX",
		Symbol: "TRX", IsActive: true, CreatedAt: now, UpdatedAt: now})
	mustSeed(t, db, &models.Chain{ID: chainID, Code: "tron-token-only-" + uuid.NewString(), Name: "Tron",
		Symbol: "TRX", NativeCoinID: &coinID, IsActive: true, CreatedAt: now, UpdatedAt: now})
	mustSeed(t, db, &models.Blockchain{ID: networkID, ChainID: chainID, Name: "Tron Nile", Symbol: "TRX",
		Network: models.BlockchainNetwork(models.TronTestnetNile), CreatedAt: now, UpdatedAt: now})
	mustSeed(t, db, &models.AssetAllowlistRevision{BlockchainID: networkID, Revision: 1,
		Manifest:   datatypes.JSON(`[{"asset_id":"` + nativeID.String() + `"},{"asset_id":"` + tokenID.String() + `"}]`),
		AssetCount: 2, ContentHash: "sha256:tron-token-only-" + networkID.String(), CreatedBy: "token-only-test",
		ActivatedAt: now, CreatedAt: now})
	token, err := assets.NewTronTRC20(usdtContract)
	if err != nil {
		t.Fatal(err)
	}
	six, verified := 6, int64(1)
	for _, asset := range []models.CanonicalAsset{
		{ID: nativeID, AssetKey: "native", Standard: models.AssetStandardNative,
			Identity: datatypes.JSON(`{"kind":"native"}`)},
		{ID: tokenID, AssetKey: token.Key().String(), Standard: models.AssetStandardTronTRC20,
			Identity: datatypes.JSON(`{"contract_address":"` + identity + `"}`)},
	} {
		asset.CoinID, asset.BlockchainID, asset.Decimals = coinID, networkID, &six
		asset.AmountModel, asset.RegisteredRevision, asset.CreatedAt, asset.UpdatedAt =
			ledger.AmountModelAtomicInteger, 1, now, now
		mustSeed(t, db, &asset)
		mustSeed(t, db, &models.ChainAssetState{ChainAssetID: asset.ID, BlockchainID: networkID,
			State: models.ChainAssetStateActive, DepositEnabled: true, AllowlistRevision: 1,
			VerifiedPosition: &verified, Verification: datatypes.JSON(`{"test":true}`)})
	}
	policyID, required := uuid.New(), int64(1)
	mustSeed(t, db, &models.ConfirmationPolicy{ID: policyID, BlockchainID: networkID, Version: 1,
		Mode: models.ConfirmationPolicyModeCount, RequiredConfirmationCount: &required, CreatedBy: "token-only-test",
		ChangeReason: "token-only fixture", ActivatedAt: now, CreatedAt: now})
	mustSeed(t, db, &models.ConfirmationPolicyHead{BlockchainID: networkID, PolicyID: policyID, PolicyVersion: 1,
		ActivatedBy: "token-only-test", ActivationReason: "token-only fixture",
		ActivatedAt: now, CreatedAt: now, UpdatedAt: now})
	return networkID, nativeID, tokenID
}

// A USDT transfer as the node reports it: the caller pays the fee, the contract's log moves the token.
func usdtTransferObservation(t *testing.T, from, to string, amount int64) chaintron.Observation {
	t.Helper()
	topic := func(address string) string {
		parsed, err := tronaddress.NewTronAddressFromBase58(address)
		if err != nil {
			t.Fatalf("parse %s: %v", address, err)
		}
		raw := parsed.Bytes()
		return "0x" + strings.Repeat("00", 12) + hex.EncodeToString(raw[len(raw)-20:])
	}
	contract := usdtContract
	return chaintron.Observation{
		TxHash: repeat("ef", 32), BlockHash: repeat("33", 32), BlockNumber: 950,
		ContractType: chaintron.ContractTypeTriggerSmart, From: from, To: &contract,
		ValueSun: "0", FeeSun: "1000", Succeeded: true,
		Logs: []chaintron.LogObservation{{ContractAddress: usdtContract,
			Topics: []string{chaintron.TRC20TransferTopic, topic(from), topic(to)},
			Data:   fmt.Sprintf("0x%064x", amount)}},
	}
}

// newTronWorker's composition with USDT allowlisted in the decoder, so the token walk's block decodes.
func newTronTokenWorker(
	t *testing.T, db *gorm.DB, networkID, nativeID, tokenID uuid.UUID, discovery Discovery, blocks BlockSource,
) *historybackfill.Worker {
	t.Helper()
	decoder, err := chaintron.NewDecoder(chaintron.Asset{ChainAssetID: nativeID, Decimals: 6},
		map[string]chaintron.Asset{usdtContract: {ChainAssetID: tokenID, Decimals: 6}})
	if err != nil {
		t.Fatalf("compose a decoder: %v", err)
	}
	loader, err := NewSQLAssetLoader(db)
	if err != nil {
		t.Fatalf("compose the asset loader: %v", err)
	}
	adapter, err := NewAdapter(networkID, discovery, blocks, decoder, 1, loader, Config{})
	if err != nil {
		t.Fatalf("compose the adapter: %v", err)
	}
	registry, err := historybackfill.NewRegistry(adapter)
	if err != nil {
		t.Fatalf("register the adapter: %v", err)
	}
	writer, err := canonical.NewWriter(db, canonical.WithAddressMode(networkID, canonical.AddressExact))
	if err != nil {
		t.Fatalf("compose the canonical writer: %v", err)
	}
	pageWriter, err := historybackfill.NewCanonicalPageWriter(writer)
	if err != nil {
		t.Fatalf("compose the page writer: %v", err)
	}
	store, err := historybackfill.NewSQLStore(db, pageWriter)
	if err != nil {
		t.Fatalf("compose the history store: %v", err)
	}
	worker, err := historybackfill.NewWorker(store, registry, historybackfill.DefaultConfig())
	if err != nil {
		t.Fatalf("compose the history worker: %v", err)
	}
	return worker
}
