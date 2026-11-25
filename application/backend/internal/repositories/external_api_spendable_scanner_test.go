package repositories_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
	"fiatless/internal/treasurycustody"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var errReservationProbeRolledBack = errors.New("the reservation was admitted and rolled back")

type scannerGateNetwork struct {
	name, stream string
	fixture      outboundAssetFixture
	withdrawalID uuid.UUID
	accountID    uuid.UUID
}

// Every family's balance reads its scanner as the payout reservation guard does: while it is healthy and each way it
// stops, the API, the treasury page and the guard give one answer, and no other network's answer moves.
func TestABalanceIsSpendableExactlyWhenItsScannerAdmitsAPayout(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	xrpl := seedXRPLFloorNetwork(t, db)
	observeTreasuryReserve(t, db, xrpl.BlockchainID, 0)
	networks := []*scannerGateNetwork{
		{name: "evm", stream: "live:evm:canonical:v1", fixture: seedOutboundAssetFixture(t, db)},
		{name: "tron", stream: familyStreams["tron"], fixture: seedTreasuryFloorNetwork(t, db, "tron", "0x2b6653dc", 6)},
		{name: "solana", stream: familyStreams["solana"],
			fixture: seedTreasuryFloorNetwork(t, db, "solana", "EtWTRABZaYq6iMfeYKouRu166VU2xqa1", 9)},
		{name: "bitcoin", stream: familyStreams["bip122"],
			fixture: seedTreasuryFloorNetwork(t, db, "bip122", "000000000933ea01ad0ee984209779ba", 8)},
		{name: "xrpl", stream: familyStreams["xrpl"], fixture: xrpl},
	}
	// The treasury page prices a payout by the runtime's family.
	testutil.MustExec(t, db, `
		INSERT INTO chain_runtime_identities (blockchain_id, namespace, reference, activated_at, created_by, change_reason)
		VALUES (?, 'eip155', '8453', now(), 'scanner-gate-test', 'fixture')`, networks[0].fixture.BlockchainID)
	ids := make([]uuid.UUID, 0, len(networks))
	ceilings := map[uuid.UUID]treasurycustody.PayoutCeiling{}
	for _, network := range networks {
		network.fixture.credit(t, db, network.fixture.NativeAssetID, "70")
		if err := db.Raw(`SELECT id FROM project_asset_accounts WHERE blockchain_id = ? AND chain_asset_id = ?`,
			network.fixture.BlockchainID, network.fixture.NativeAssetID).Row().Scan(&network.accountID); err != nil {
			t.Fatalf("%s: read the account: %v", network.name, err)
		}
		network.withdrawalID = uuid.New()
		testutil.MustExec(t, db, `
			INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, allowlist_revision, source, amount, raw_amount,
			                         destination_type, destination_address, fee_policy, status, max_attempts,
			                         next_attempt_at, requested_by)
			SELECT ?, asset.blockchain_id, asset.id, asset.registered_revision, 'treasury', 1, '1', 'address',
			       'scanner-gate-destination', 'normal', 'queued', 10, clock_timestamp(), 'scanner-gate-test'
			  FROM chain_assets AS asset WHERE asset.id = ?`, network.withdrawalID, network.fixture.NativeAssetID)
		testutil.MustExec(t, db, `
			INSERT INTO wallet_meta (id, main_wallet, blockchain_id) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`,
			uuid.New(), floorTreasuryAddress, network.fixture.BlockchainID)
		// What the treasury holds on chain; XRPL's comes from its observed reserve, Bitcoin's from coins it has none of.
		if network.name != "xrpl" && network.name != "bitcoin" {
			if err := treasurycustody.Record(context.Background(), db, treasurycustody.Reading{
				BlockchainID: network.fixture.BlockchainID, ChainAssetID: network.fixture.NativeAssetID,
				Source: treasurycustody.SourceNode, TreasuryBalance: "100",
			}); err != nil {
				t.Fatalf("record the %s treasury: %v", network.name, err)
			}
		}
		ids = append(ids, network.fixture.BlockchainID)
		ceilings[network.fixture.BlockchainID] = treasurycustody.PayoutCeiling{}
	}

	// Read as production reads: every network admits a payout but the stopped one, if any.
	requireAdmits := func(t *testing.T, stopped *scannerGateNetwork) {
		t.Helper()
		testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			store, err := repositories.NewSQLExternalAPIStore(runtime, ids, nil, nil)
			if err != nil {
				t.Fatalf("build the store: %v", err)
			}
			overview, err := treasurycustody.Overview(context.Background(), runtime, ceilings)
			if err != nil {
				t.Fatalf("read the treasury page: %v", err)
			}
			page := map[uuid.UUID]treasurycustody.AssetOverview{}
			for _, listed := range overview {
				for _, asset := range listed.Assets {
					page[asset.AssetID] = asset
				}
			}
			for _, network := range networks {
				admits := network != stopped
				records, err := store.GetProjectBalances(context.Background(), network.fixture.BlockchainID)
				if err != nil {
					t.Fatalf("%s: read the balances: %v", network.name, err)
				}
				var record repositories.ExternalProjectBalanceRecord
				for _, listed := range records {
					if listed.ChainAssetID == network.fixture.NativeAssetID {
						record = listed
					}
				}
				if record.Spendable != admits || record.Available.IsZero() == admits {
					t.Fatalf("%s: the API reads available %s, spendable %t; want spendable %t", network.name,
						record.Available.String(), record.Spendable, admits)
				}
				// Bitcoin pays from coins, and this treasury has none: its figure is 0 either way.
				asset, listed := page[network.fixture.NativeAssetID]
				if !listed || asset.Ledger.Available != record.Available.String() ||
					(asset.Payable != "0") != (admits && network.name != "bitcoin") {
					t.Fatalf("%s: the treasury page reads %+v; the API reads available %s, spendable %t",
						network.name, asset, record.Available.String(), admits)
				}
				payout, err := store.GetWithdrawal(context.Background(), network.withdrawalID)
				if err != nil {
					t.Fatalf("%s: read the payout: %v", network.name, err)
				}
				if waits := payout.WaitingReason != nil && *payout.WaitingReason == "network_unavailable"; waits == admits {
					t.Fatalf("%s: the queued payout waits as %v; the API reads spendable %t", network.name,
						payout.WaitingReason, admits)
				}
				// Only the scanner's refusal is asked about; whatever the insert meets, nothing commits.
				err = runtime.Transaction(func(tx *gorm.DB) error {
					if err := tx.Exec(`
						INSERT INTO withdrawal_reservations (
							id, withdrawal_id, blockchain_id, chain_asset_id, project_asset_account_id, purpose,
							amount, raw_amount, status, reservation_token, withdrawal_fencing_token, reserved_by,
							created_at, updated_at
						) VALUES (gen_random_uuid(), ?, ?, ?, ?, 'principal', 1, '1', 'active', gen_random_uuid(),
							1, 'scanner-gate-test', now(), now())`,
						network.withdrawalID, network.fixture.BlockchainID, network.fixture.NativeAssetID,
						network.accountID).Error; err != nil {
						return err
					}
					return errReservationProbeRolledBack
				})
				refused := err != nil && strings.Contains(err.Error(), "canonical checkpoint is unavailable") &&
					strings.Contains(err.Error(), "55000")
				if refused == admits || (err != nil && strings.Contains(err.Error(), "42501")) {
					t.Fatalf("%s: the reservation guard answered %v; the API reads spendable %t",
						network.name, err, admits)
				}
			}
		})
	}

	requireAdmits(t, nil)
	// Each state the scanner writes, and a scanner as many blocks behind as the confirmation count.
	states := append(testutil.UnhealthyCheckpoints[:len(testutil.UnhealthyCheckpoints):len(testutil.UnhealthyCheckpoints)],
		struct{ Name, Set string }{"behind by the confirmation count", `scanner_lag = 1`})
	for _, network := range networks {
		for _, state := range states {
			t.Run(network.name+"/"+state.Name, func(t *testing.T) {
				testutil.SetCheckpoint(t, db, network.fixture.BlockchainID, network.stream, state.Set)
				requireAdmits(t, network)
				testutil.SetCheckpoint(t, db, network.fixture.BlockchainID, network.stream, testutil.HealthyCheckpoint)
			})
		}
	}
	requireAdmits(t, nil)
}

// A Tron treasury of 70 the ledger counts, its scanner healthy, and a queued payout of 1 from it, not yet inserted.
func seedPayableTreasury(t *testing.T, db *gorm.DB) spendGateFixture {
	t.Helper()
	fixture := seedTreasuryFloorNetwork(t, db, "tron", "0x2b6653dc", 6)
	fixture.credit(t, db, fixture.NativeAssetID, "70")
	testutil.MustExec(t, db, `INSERT INTO wallet_meta (id, main_wallet, blockchain_id) VALUES (?, ?, ?)`,
		uuid.New(), floorTreasuryAddress, fixture.BlockchainID)
	if err := treasurycustody.Record(context.Background(), db, treasurycustody.Reading{
		BlockchainID: fixture.BlockchainID, ChainAssetID: fixture.NativeAssetID,
		Source: treasurycustody.SourceNode, TreasuryBalance: "100",
	}); err != nil {
		t.Fatalf("record the treasury: %v", err)
	}
	payout := spendGateFixture{db: db, blockchainID: fixture.BlockchainID, assetID: fixture.NativeAssetID,
		withdrawalID: uuid.New()}
	if err := db.Raw(`SELECT id FROM project_asset_accounts WHERE blockchain_id = ? AND chain_asset_id = ?`,
		fixture.BlockchainID, fixture.NativeAssetID).Row().Scan(&payout.accountID); err != nil {
		t.Fatalf("read the account: %v", err)
	}
	return payout
}

// Queues the payout under its asset's revision, as a payout made now is.
func (f spendGateFixture) queue(t *testing.T) {
	t.Helper()
	testutil.MustExec(t, f.db, `
		INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, allowlist_revision, source, amount, raw_amount,
		                         destination_type, destination_address, fee_policy, status, max_attempts,
		                         next_attempt_at, requested_by)
		SELECT ?, state.blockchain_id, state.chain_asset_id, state.allowlist_revision, 'treasury', 1, '1', 'address',
		       'payable-treasury-destination', 'normal', 'queued', 10, clock_timestamp(), 'payable-treasury-test'
		  FROM chain_asset_states AS state WHERE state.chain_asset_id = ?`, f.withdrawalID, f.assetID)
}

// The balance, the treasury page and the payout's waiting reason, read as production reads them, answer as the fence.
func requirePayoutReads(t *testing.T, payout spendGateFixture, admits bool) {
	t.Helper()
	available := map[bool]string{true: "70", false: "0"}[admits]
	requireBalance(t, runtimeBalances(t, payout.db, payout.blockchainID)[payout.assetID], "70", available, admits)
	testutil.WithPostgresRole(t, payout.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		overview, err := treasurycustody.Overview(context.Background(), runtime,
			map[uuid.UUID]treasurycustody.PayoutCeiling{payout.blockchainID: {}})
		if err != nil {
			t.Fatalf("read the treasury page: %v", err)
		}
		for _, network := range overview {
			for _, asset := range network.Assets {
				if asset.AssetID == payout.assetID && (asset.Payable != "0") != admits {
					t.Fatalf("the treasury page pays %s; the fence admits a new payout: %t", asset.Payable, admits)
				}
			}
		}
	})
	if got := payout.waitingReason(t); (got == "network_unavailable") == admits {
		t.Fatalf("the new payout waits as %q; the fence admits it: %t", got, admits)
	}
}

// A payout made now carries the network's newest revision, which the guard refuses until the scanner adopts it: the
// balance and the treasury page read that revision too, not the one an older payout was made under.
func TestABalanceIsNotSpendableUntilItsScannerAdoptsTheNetworksRevision(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	payout := seedPayableTreasury(t, db)
	requireReads := func(t *testing.T, admits bool) {
		t.Helper()
		requirePayoutReads(t, payout, admits)
		err := payout.reserve()
		if want := map[bool]string{true: spendGateAdmitted, false: spendGateCheckpointError}[admits]; err == nil ||
			!strings.Contains(err.Error(), want) {
			t.Fatalf("the new payout's reservation answered %v, want %q", err, want)
		}
	}

	// The network activates a revision; the asset's state and so a new payout carry it, the scanner does not yet.
	var revision int64
	if err := db.Raw(`
		INSERT INTO asset_allowlist_revisions (blockchain_id, revision, manifest, asset_count, content_hash, created_by,
		                                       activated_at, created_at)
		SELECT blockchain_id, max(revision) + 1, '[]'::jsonb, 0, 'sha256:unadopted-revision', 'revision-test',
		       clock_timestamp(), clock_timestamp()
		  FROM asset_allowlist_revisions WHERE blockchain_id = ? GROUP BY blockchain_id
		RETURNING revision`, payout.blockchainID).Scan(&revision).Error; err != nil || revision < 2 {
		t.Fatalf("publish the next revision: %d, %v", revision, err)
	}
	testutil.MustExec(t, db, `
		UPDATE chain_asset_states SET allowlist_revision = ?, updated_at = clock_timestamp() WHERE chain_asset_id = ?`,
		revision, payout.assetID)
	payout.queue(t)
	requireReads(t, false)

	testutil.SetCheckpoint(t, db, payout.blockchainID, familyStreams["tron"],
		fmt.Sprintf("allowlist_revision = %d", revision))
	requireReads(t, true)
}

// A restore's recovery holds every payout claim until the operator accepts it: the balance, the treasury page and the
// payout's waiting reason read the hold's own answer.
func TestABalanceIsNotSpendableWhileARestoresRecoveryIsOpen(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	payout := seedPayableTreasury(t, db)
	payout.queue(t)
	requireReads := func(t *testing.T, admits bool) {
		t.Helper()
		requirePayoutReads(t, payout, admits)
		// A lane's claim, as the runtime writes it; whatever it meets, nothing commits.
		var err error
		testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			err = runtime.Transaction(func(tx *gorm.DB) error {
				if err := tx.Exec(`
					UPDATE withdrawals AS target
					   SET status = 'signing', next_attempt_at = NULL, lease_owner = 'recovery-test',
					       lease_acquired_at = clock_timestamp(), lease_expires_at = clock_timestamp() + interval '1 minute',
					       lease_fencing_token = target.lease_fencing_token + 1, attempt_count = target.attempt_count + 1,
					       last_attempt_at = clock_timestamp(), updated_at = clock_timestamp()
					 WHERE target.id = ?`, payout.withdrawalID).Error; err != nil {
					return err
				}
				return errReservationProbeRolledBack
			})
		})
		held := err != nil && strings.Contains(err.Error(), "waits while a point-in-time recovery is open")
		if held == admits || (!held && !errors.Is(err, errReservationProbeRolledBack)) {
			t.Fatalf("the payout's claim answered %v; the reads say a payout is admitted: %t", err, admits)
		}
	}

	requireReads(t, true)
	accept := testutil.OpenRecoveryHold(t, db)
	requireReads(t, false)
	accept()
	requireReads(t, true)
}

// A reorg that freezes the network's native account holds every payout there, a token's included, since its fee is
// paid in the native asset: the token's balance reads what the payout claim's own freeze reads.
func TestATokenIsNotSpendableWhileItsNetworksFeeAccountIsFrozen(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	fixture.credit(t, db, fixture.NativeAssetID, "10")
	fixture.credit(t, db, fixture.TokenAssetID, "10")
	payout := spendGateFixture{db: db, withdrawalID: uuid.New()}
	testutil.MustExec(t, db, `
		INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, allowlist_revision, source, amount, raw_amount,
		                         destination_type, destination_address, fee_policy, status, max_attempts,
		                         next_attempt_at, requested_by)
		VALUES (?, ?, ?, 1, 'treasury', 1, '1', 'address', 'fee-freeze-destination', 'normal', 'queued', 10,
		        clock_timestamp(), 'fee-freeze-test')`, payout.withdrawalID, fixture.BlockchainID, fixture.TokenAssetID)
	requireBalance(t, runtimeBalances(t, db, fixture.BlockchainID)[fixture.TokenAssetID], "10", "10", true)

	testutil.MustExec(t, db, `
		UPDATE project_asset_accounts
		   SET status = 'frozen', status_reason_code = 'canonical_chain_reorg', lock_version = lock_version + 1,
		       updated_at = clock_timestamp()
		 WHERE blockchain_id = ? AND chain_asset_id = ?`, fixture.BlockchainID, fixture.NativeAssetID)
	if got := payout.waitingReason(t); got != "reorg_in_progress" {
		t.Fatalf("the token payout waits as %q, want reorg_in_progress", got)
	}
	requireBalance(t, runtimeBalances(t, db, fixture.BlockchainID)[fixture.TokenAssetID], "10", "0", false)
}
