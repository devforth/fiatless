package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	historyevm "github.com/devforth/fiatless/application/backend/internal/historybackfill/evm"
	historytron "github.com/devforth/fiatless/application/backend/internal/historybackfill/tron"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type admissionFamily struct {
	name, chainCode, namespace, reference, stream string
	network                                       models.BlockchainNetwork
	decimals                                      int
	treasury, customer                            string
	mode                                          canonical.AddressMode
	plan                                          func(uuid.UUID) historybackfill.EnrollmentPlan
	keys                                          func(uuid.UUID) []historybackfill.AdapterKey
	// The family's own snapshot loader, which its real adapter calls before any provider.
	loadAssets func(context.Context, *gorm.DB, historybackfill.Job) error
	token      AdmitAssetRequest
}

var admissionFamilies = []admissionFamily{
	{
		name: "EVM", chainCode: "ethereum", namespace: "eip155", reference: "11155111",
		stream: "live:evm:canonical:v1", network: models.BlockchainNetwork(models.EthereumTestnetSepolia),
		decimals: 18, treasury: "0x" + strings.Repeat("11", 20), customer: "0x" + strings.Repeat("c1", 20),
		mode: canonical.AddressCaseInsensitive,
		plan: func(id uuid.UUID) historybackfill.EnrollmentPlan {
			return historybackfill.EVMEnrollmentPlan(id, 10*time.Minute, 1)
		},
		keys: func(id uuid.UUID) []historybackfill.AdapterKey {
			return []historybackfill.AdapterKey{
				{BlockchainID: id, Provider: historyevm.ProviderNode, Stream: historyevm.StreamHistory},
			}
		},
		loadAssets: func(ctx context.Context, db *gorm.DB, job historybackfill.Job) error {
			loader, err := historyevm.NewSQLAssetLoader(db)
			if err != nil {
				return err
			}
			_, err = loader.LoadHistoryAssets(ctx, job)
			return err
		},
		token: AdmitAssetRequest{Standard: models.AssetStandardEVMERC20,
			Contract: "0x" + strings.Repeat("0d", 20), Decimals: 6, Describer: testutil.TokenContract{Decimals: 6}},
	},
	{
		// Mainnet: the deposit-only launch order lists USDT before Tronscan is configured.
		name: "Tron", chainCode: "tron", namespace: "tron", reference: "0x2b6653dc",
		stream: "live:tron:canonical:v1", network: models.BlockchainNetwork(models.TronMainnet),
		decimals: 6, treasury: "TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf", customer: "TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU7",
		mode: canonical.AddressExact,
		plan: func(id uuid.UUID) historybackfill.EnrollmentPlan {
			return historytron.EnrollmentPlan(id, 10*time.Minute, 1)
		},
		keys: func(id uuid.UUID) []historybackfill.AdapterKey {
			return []historybackfill.AdapterKey{
				{BlockchainID: id, Provider: historytron.ProviderTronscan, Stream: historytron.StreamHistory},
			}
		},
		loadAssets: func(ctx context.Context, db *gorm.DB, job historybackfill.Job) error {
			loader, err := historytron.NewSQLAssetLoader(db)
			if err != nil {
				return err
			}
			_, err = loader.LoadHistoryAssets(ctx, job)
			return err
		},
		token: AdmitAssetRequest{Standard: models.AssetStandardTronTRC20,
			Contract: "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t", Decimals: 6, Describer: testutil.TokenContract{Decimals: 6}},
	},
}

// Rate-limits while unavailable; otherwise loads the job's snapshot like the real adapter and ends the walk.
type admissionHistoryAdapter struct {
	key        historybackfill.AdapterKey
	stream     string
	db         *gorm.DB
	loadAssets func(context.Context, *gorm.DB, historybackfill.Job) error
	available  bool
}

func (a admissionHistoryAdapter) Key() historybackfill.AdapterKey { return a.key }

func (a admissionHistoryAdapter) FetchPage(
	ctx context.Context, job historybackfill.Job,
) (historybackfill.Page, error) {
	if !a.available {
		return historybackfill.Page{}, historybackfill.RetryableFailure(
			"history_provider_rate_limited", errors.New("indexer: 429 Too Many Requests"))
	}
	if err := a.loadAssets(ctx, a.db, job); err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_snapshot_unloadable", err)
	}
	boundary, err := historybackfill.ParseBoundary(json.RawMessage(job.FrozenUpperBoundary), a.stream)
	if err != nil {
		return historybackfill.Page{}, err
	}
	batch, err := historybackfill.NewBatch(job, boundary, nil, time.Now())
	if err != nil {
		return historybackfill.Page{}, err
	}
	return historybackfill.Page{OpaqueCursor: json.RawMessage(`{"walked":true}`), Payload: batch, Done: true}, nil
}

type admissionNetwork struct {
	db                              *gorm.DB
	family                          admissionFamily
	blockchainID, coinID, depositID uuid.UUID
	enqueuer                        *historybackfill.EnrollmentEnqueuer
}

// A customer's deposit wallet asked for the native asset at revision 1, as POST /wallets pins it.
func seedAdmissionNetwork(t *testing.T, family admissionFamily) admissionNetwork {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	for _, row := range []any{
		&models.Coin{ID: coinID, Code: "adm-" + suffix, Name: family.name, Symbol: "NAT"},
		&models.Chain{ID: chainID, Code: family.chainCode, Name: family.name, Symbol: "NAT",
			NativeCoinID: &coinID, IsActive: true},
		&models.Blockchain{ID: blockchainID, ChainID: chainID, Name: family.name + " admission", Symbol: "NAT",
			Network: family.network},
	} {
		if err := db.Omit(clause.Associations).Create(row).Error; err != nil {
			t.Fatalf("seed %T: %v", row, err)
		}
	}
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: family.namespace, Reference: family.reference,
		NativeDecimals: family.decimals, RequiredConfirmations: 12,
		ProvisioningReason: "admission history test", VerificationSource: "admission-history-test",
	}}, "admission-history-test"); err != nil {
		t.Fatalf("provision the network: %v", err)
	}
	now := time.Now().UTC()
	hash := strings.Repeat("ab", 32)
	if family.namespace == "eip155" {
		hash = "0x" + hash
	}
	position, lag := int64(100), int64(0)
	if err := db.Omit(clause.Associations).Create(&models.ChainSyncCheckpoint{
		ID: uuid.New(), BlockchainID: blockchainID, Stream: family.stream,
		NextPosition: 101, LastBlockHash: &hash, AllowlistRevision: 1, Version: 1,
		ObservedPosition: &position, ObservedHash: &hash,
		NodeHeadsObservedAt: &now, LastSuccessfulScanAt: &now,
		ScannerStale: false, ScannerLag: &lag,
	}).Error; err != nil {
		t.Fatalf("seed the live checkpoint: %v", err)
	}

	metaID, treasuryID, depositID := uuid.New(), uuid.New(), uuid.New()
	testutil.SeedCustodyRoot(t, db, metaID, blockchainID, family.treasury)
	for index, row := range []models.Wallet{
		{ID: treasuryID, Address: family.treasury, MetaID: metaID, DerivationIndex: 0, DerivationPath: "m/44'/0'/0'/0/0"},
		{ID: depositID, Address: family.customer, MetaID: metaID, DerivationIndex: 1, DerivationPath: "m/44'/0'/0'/0/1"},
	} {
		if err := db.Omit(clause.Associations).Create(&row).Error; err != nil {
			t.Fatalf("seed wallet %d: %v", index, err)
		}
	}
	addressType, customer := "admission_address", family.customer
	if err := db.Omit(clause.Associations).Create(&models.DepositWallet{
		ID: depositID, BlockchainID: blockchainID, WalletID: &depositID,
		ExternalID: "customer-" + suffix, ActualAddressType: &addressType,
		Address: &customer, Status: models.DepositWalletStatusActive,
		HistorySyncStatus: models.DepositHistorySyncStatusPending,
		RequestedBy:       "admission-history-test", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed the deposit wallet: %v", err)
	}
	if err := db.Exec(`UPDATE deposit_wallets SET history_floor_position = 100 WHERE id = ?`, depositID).Error; err != nil {
		t.Fatalf("record the history floor: %v", err)
	}
	if err := db.Exec(`
		INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id)
		VALUES (?, ?, ?)`, depositID, blockchainID,
		provisioning.DeriveCanonicalAssetID(blockchainID, "native")).Error; err != nil {
		t.Fatalf("seed the requested asset: %v", err)
	}

	enqueuer, err := historybackfill.NewEnrollmentEnqueuer(family.plan(blockchainID))
	if err != nil {
		t.Fatal(err)
	}
	return admissionNetwork{
		db: db, family: family, blockchainID: blockchainID, coinID: coinID, depositID: depositID,
		enqueuer: enqueuer,
	}
}

// One enrollment pass, as the role the binary runs as.
func (n admissionNetwork) enroll(t *testing.T) {
	t.Helper()
	testutil.WithPostgresRole(t, n.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if _, err := n.enqueuer.EnqueueExistingWallets(
			context.Background(), runtime, []uuid.UUID{n.blockchainID}, 5); err != nil {
			t.Fatalf("enrollment pass: %v", err)
		}
	})
}

// Drains every claimable history job as the runtime role.
func (n admissionNetwork) walk(t *testing.T, available bool) {
	t.Helper()
	testutil.WithPostgresRole(t, n.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		writer, err := canonical.NewWriter(runtime, canonical.WithAddressMode(n.blockchainID, n.family.mode))
		if err != nil {
			t.Fatal(err)
		}
		pageWriter, err := historybackfill.NewCanonicalPageWriter(writer)
		if err != nil {
			t.Fatal(err)
		}
		store, err := historybackfill.NewSQLStore(runtime, pageWriter)
		if err != nil {
			t.Fatal(err)
		}
		var adapters []historybackfill.Adapter
		for _, key := range n.family.keys(n.blockchainID) {
			adapters = append(adapters, admissionHistoryAdapter{
				key: key, stream: n.family.stream, db: runtime,
				loadAssets: n.family.loadAssets, available: available,
			})
		}
		registry, err := historybackfill.NewRegistry(adapters...)
		if err != nil {
			t.Fatal(err)
		}
		worker, err := historybackfill.NewWorker(store, registry,
			historybackfill.Config{WorkerID: "admission-history-test"})
		if err != nil {
			t.Fatal(err)
		}
		for range 10 {
			if handled, _ := worker.RunOnce(context.Background()); !handled {
				return
			}
		}
		t.Fatal("the history worker never ran out of jobs")
	})
}

// The CLI and the console door both run as the runtime role.
func (n admissionNetwork) admit(t *testing.T) int64 {
	t.Helper()
	request := n.family.token
	request.BlockchainID, request.Coin = n.blockchainID, n.coinID.String()
	request.Operator, request.Reason = "listing-operator", "list a token"
	var result provisioning.AdmissionResult
	testutil.WithPostgresRole(t, n.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		var err error
		if result, err = AdmitAsset(context.Background(), runtime, request); err != nil {
			t.Fatalf("admit the token: %v", err)
		}
	})
	if result.Revision != 2 || result.Adoption.CheckpointsMoved != 1 {
		t.Fatalf("admission = revision %d, %d checkpoints moved; want revision 2 adopted by the checkpoint",
			result.Revision, result.Adoption.CheckpointsMoved)
	}
	return result.Revision
}

type admissionHistoryState struct {
	Status    string  `gorm:"column:history_sync_status"`
	Code      *string `gorm:"column:history_sync_failure_code"`
	Sweepable bool    `gorm:"column:sweepable"`
	// The newest job's revision, and whether its snapshot holds the requested asset.
	JobRevision *int64 `gorm:"column:job_revision"`
	Requested   bool   `gorm:"column:requested"`
}

func (s admissionHistoryState) String() string {
	code, job := "-", "-"
	if s.Code != nil {
		code = *s.Code
	}
	if s.JobRevision != nil {
		job = fmt.Sprint(*s.JobRevision)
	}
	return fmt.Sprintf("status=%s code=%s sweepable=%t newest job at revision %s, holding the requested asset %t",
		s.Status, code, s.Sweepable, job, s.Requested)
}

func (n admissionNetwork) state(t *testing.T) admissionHistoryState {
	t.Helper()
	var state admissionHistoryState
	// The sweep lanes' enrolment predicate.
	if err := n.db.Raw(`
		SELECT deposit.history_sync_status, deposit.history_sync_failure_code,
		       (deposit.status = 'active' AND deposit.history_sync_status = 'completed') AS sweepable,
		       newest.allowlist_revision AS job_revision, snapshot.chain_asset_id IS NOT NULL AS requested
		  FROM deposit_wallets AS deposit
		  LEFT JOIN LATERAL (
		       SELECT job.id, job.allowlist_revision FROM history_backfill_jobs AS job
		        WHERE job.deposit_wallet_id = deposit.id
		        ORDER BY job.generation DESC LIMIT 1) AS newest ON TRUE
		  LEFT JOIN history_backfill_job_assets AS snapshot
		    ON snapshot.history_backfill_job_id = newest.id
		   AND snapshot.chain_asset_id IN (SELECT chain_asset_id FROM deposit_wallet_requested_assets
		                                    WHERE deposit_wallet_id = deposit.id)
		 WHERE deposit.id = ?`, n.depositID).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	return state
}

func (n admissionNetwork) requireWalkedAt(t *testing.T, revision int64) {
	t.Helper()
	state := n.state(t)
	if state.JobRevision == nil || *state.JobRevision != revision || !state.Requested {
		t.Fatalf("after the enrollment pass: %s; want a job at the scanner's revision %d "+
			"holding the asset the wallet requested", state, revision)
	}
	n.walk(t, true)
	if state = n.state(t); !state.Sweepable {
		t.Fatalf("after the walk: %s; want completed, or every sweep query skips the wallet for good", state)
	}
}

func TestAWalletCreatedBeforeATokenAdmissionIsStillWalked(t *testing.T) {
	for _, family := range admissionFamilies {
		t.Run(family.name+"/resumed after an admission", func(t *testing.T) {
			n := seedAdmissionNetwork(t, family)
			n.enroll(t)
			n.walk(t, false)
			if state := n.state(t); state.Status != "failed" {
				t.Fatalf("premise: the rate-limited walk left %s, want failed", state)
			}
			revision := n.admit(t)
			testutil.WithPostgresRole(t, n.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				if _, err := ResumeWalletHistory(context.Background(), runtime, ResumeHistoryRequest{
					DepositWalletID: n.depositID, Operator: "history-operator", Reason: "indexer quota restored",
				}); err != nil {
					t.Fatalf("resume the wallet's history: %v", err)
				}
			})
			n.enroll(t)
			n.requireWalkedAt(t, revision)
		})
		// No history lane at allocation (Tron without TRONSCAN_BASE_URL): no job and no floor until it is configured.
		t.Run(family.name+"/first enrolled after an admission", func(t *testing.T) {
			n := seedAdmissionNetwork(t, family)
			if err := n.db.Exec(`UPDATE deposit_wallets SET history_floor_position = NULL WHERE id = ?`,
				n.depositID).Error; err != nil {
				t.Fatal(err)
			}
			revision := n.admit(t)
			n.enroll(t)
			n.requireWalkedAt(t, revision)
		})
	}
}
