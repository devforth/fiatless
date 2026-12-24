package historybackfill_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
)

// A customer address's job covers every active asset of its network that a stream reads, one with deposits off too; an
// asset nobody enabled is not covered, and one no stream reads fails no address.
func TestAHistoryJobCoversWhatItsAddressAccepts(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	asset := func(standard models.AssetStandard, active bool) uuid.UUID {
		id, decimals := uuid.New(), 6
		state, reason := models.ChainAssetStateActive, (*string)(nil)
		if !active {
			state, reason = models.ChainAssetStatePendingValidation, new("listed")
		}
		mustCreate(t, fixture.db, &models.CanonicalAsset{
			ID: id, CoinID: fixture.coinID, BlockchainID: fixture.blockchainID, AssetKey: "test:" + id.String(),
			Standard: standard, AmountModel: ledger.AmountModelAtomicInteger, Decimals: &decimals,
			Identity: datatypes.JSON([]byte(`{"contract_address":"0x` + id.String()[:8] + `"}`)), RegisteredRevision: 1,
			State: state, ReasonCode: reason, VerifiedPosition: new(int64(1)), Verification: datatypes.JSON([]byte(`{"test":true}`)),
		})
		return id
	}
	depositsOff := asset(models.AssetStandardEVMERC20, true)
	asset(models.AssetStandardEVMERC20, false)
	asset(models.AssetStandardTronTRC10, true)
	wallet := fixture.seedWallet(t, "customer", time.Now().UTC().Add(-time.Hour))

	if _, err := fixture.enqueuer(t).EnqueueExistingWallets(context.Background(), fixture.db,
		[]uuid.UUID{fixture.blockchainID}, 5); err != nil {
		t.Fatalf("enrollment pass: %v", err)
	}
	var covered []uuid.UUID
	if err := fixture.db.Raw(`
		SELECT snapshot.chain_asset_id FROM history_backfill_job_assets AS snapshot
		  JOIN history_backfill_jobs AS job ON job.id = snapshot.history_backfill_job_id
		 WHERE job.deposit_wallet_id = ? AND job.status = 'pending'`, wallet).Scan(&covered).Error; err != nil {
		t.Fatal(err)
	}
	if len(covered) != 2 || !slices.Contains(covered, fixture.assetID) || !slices.Contains(covered, depositsOff) {
		t.Fatalf("the enrolled jobs cover %v, want the native asset %s and the token with deposits off %s", covered,
			fixture.assetID, depositsOff)
	}
	if state := fixture.state(t, wallet); state.SyncStatus != "pending" || state.FailureCode != nil {
		t.Fatalf("the address after enrollment: %#v, want pending with its jobs", state)
	}
}

// Each job names one wallet of its own network, a customer's address or the main wallet, and at least one asset: a
// stream with none to read has no job.
func TestEachHistoryJobNamesAWalletAndTheAssetsOfItsNetwork(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	second := fixture.secondNetwork(t)
	created := time.Now().UTC().Add(-time.Hour)
	names := map[uuid.UUID]string{fixture.blockchainID: "first", second.blockchainID: "second"}
	names[fixture.seedWallet(t, "first", created)] = "customer of first"
	names[fixture.seedWalletOn(t, second, "second", created)] = "customer of second"
	var plans []historybackfill.EnrollmentPlan
	for network, meta := range map[uuid.UUID]uuid.UUID{
		fixture.blockchainID: fixture.metaID, second.blockchainID: second.metaID,
	} {
		main := uuid.New()
		names[main] = "main of " + names[network]
		mustCreate(t, fixture.db, &models.Wallet{
			ID: main, Address: "main-" + main.String(), MetaID: meta, DerivationIndex: 0, DerivationPath: "m/44'/60'/0'/0/0",
		})
		testutil.MustExec(t, fixture.db, `
			INSERT INTO asset_allowlist_revisions (blockchain_id, revision, manifest, content_hash, created_by, activated_at)
			SELECT blockchain_id, 3, jsonb_agg(jsonb_build_object('asset_id', id)), 'sha256:whole-' || blockchain_id,
			       'enrollment-test', now()
			  FROM chain_assets WHERE blockchain_id = ? GROUP BY blockchain_id`, network)
		testutil.MustExec(t, fixture.db,
			`UPDATE chain_sync_checkpoints SET allowlist_revision = 3 WHERE blockchain_id = ?`, network)
		plans = append(plans, historybackfill.EnrollmentPlan{
			BlockchainID: network, CheckpointStream: "live:evm:canonical:v1", CheckpointMaxAge: time.Minute, MaxAttempts: 4,
			CertifiesPreexistingAddresses: true,
			Streams: []historybackfill.StreamPlan{
				{Provider: "etherscan_v2", Stream: "evm_txlist", AssetStandards: []models.AssetStandard{models.AssetStandardNative}},
				{Provider: "etherscan_v2", Stream: "evm_tokentx", AssetStandards: []models.AssetStandard{models.AssetStandardEVMERC20}},
			},
		})
	}
	enqueuer, err := historybackfill.NewEnrollmentEnqueuer(plans...)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enqueuer.EnqueueExistingWallets(context.Background(), fixture.db,
		[]uuid.UUID{fixture.blockchainID, second.blockchainID}, 5); err != nil {
		t.Fatalf("enrollment pass: %v", err)
	}
	var jobs []struct {
		BlockchainID, WalletID uuid.UUID
		DepositWalletID        *uuid.UUID
		Stream                 string
		Assets                 int
	}
	if err := fixture.db.Raw(`
		SELECT job.blockchain_id, job.wallet_id, job.deposit_wallet_id, job.stream,
		       (SELECT count(*) FROM history_backfill_job_assets AS snapshot
		          JOIN chain_assets AS asset ON asset.id = snapshot.chain_asset_id AND asset.blockchain_id = job.blockchain_id
		         WHERE snapshot.history_backfill_job_id = job.id) AS assets
		  FROM history_backfill_jobs AS job`).Scan(&jobs).Error; err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, job := range jobs {
		deposit := "no deposit wallet"
		if job.DepositWalletID != nil {
			deposit = names[*job.DepositWalletID]
		}
		got = append(got, fmt.Sprintf("%s: %s, %s, %s, assets %d",
			names[job.BlockchainID], names[job.WalletID], deposit, job.Stream, job.Assets))
	}
	slices.Sort(got)
	if want := []string{
		"first: customer of first, customer of first, evm_txlist, assets 1",
		"first: main of first, no deposit wallet, evm_txlist, assets 1",
		"second: customer of second, customer of second, evm_txlist, assets 1",
		"second: main of second, no deposit wallet, evm_txlist, assets 1",
	}; !slices.Equal(got, want) {
		t.Fatalf("the enrolled jobs:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
