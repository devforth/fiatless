package repositories_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func (f admissionFixture) secondNetwork(t *testing.T, reference string) admissionFixture {
	t.Helper()
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	testutil.MustExec(t, f.db, `INSERT INTO coins (id, code, name, symbol, is_active)
		VALUES (?, ?, 'Admission ETH 2', 'AET2', true)`, coinID, "admission-native-"+uuid.NewString())
	testutil.MustExec(t, f.db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Admission chain 2', 'AET2', ?, true)`, chainID, "evm-"+reference, coinID)
	testutil.MustExec(t, f.db, `INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'Admission test 2', 'AET2', 'testnet')`, blockchainID, chainID)
	if err := provisioning.Seed(context.Background(), f.db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "eip155", Reference: reference,
		NativeDecimals: 18, RequiredConfirmations: 12,
		ProvisioningReason: "admission test", VerificationSource: "test",
	}}, "admission-test"); err != nil {
		t.Fatalf("provision the second network: %v", err)
	}
	return admissionFixture{db: f.db, blockchainID: blockchainID, coinID: coinID}
}

// Wallet activations share-lock their assets' states and then lock the checkpoint, back to back on two networks, as
// the allocation lane does during an address burst. Five admissions per network run beside them: every one lands,
// and no activation loses a deadlock to one.
func TestAdmissionsLandBesideBackToBackWalletActivations(t *testing.T) {
	t.Parallel()
	one := newAdmissionFixture(t)
	two := one.secondNetwork(t, "98766")
	checkpoints := map[uuid.UUID]uuid.UUID{
		one.blockchainID: one.seedCheckpoint(t, "live:evm:canonical:v1"),
		two.blockchainID: two.seedCheckpoint(t, "live:evm:canonical:v1"),
	}
	runtime := runtimeRoleDB(t, one.db)
	var (
		admissions, activations sync.WaitGroup
		mu                      sync.Mutex
		failures                []string
		landed, activated       int
		stop                    = make(chan struct{})
	)
	for _, f := range []admissionFixture{one, two} {
		activations.Add(1)
		go func(f admissionFixture) {
			defer activations.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				err := runtime.Transaction(func(tx *gorm.DB) error {
					if err := tx.Exec(`SELECT 1 FROM chain_asset_states WHERE blockchain_id = ?
						ORDER BY chain_asset_id FOR SHARE`, f.blockchainID).Error; err != nil {
						return err
					}
					time.Sleep(15 * time.Millisecond)
					return tx.Exec(`SELECT id FROM chain_sync_checkpoints WHERE id = ? FOR UPDATE`,
						checkpoints[f.blockchainID]).Error
				})
				mu.Lock()
				if err != nil {
					failures = append(failures, "activation: "+err.Error())
				} else {
					activated++
				}
				mu.Unlock()
			}
		}(f)
	}
	for running := 0; running < 4; {
		time.Sleep(5 * time.Millisecond)
		mu.Lock()
		running = activated
		mu.Unlock()
	}
	for _, f := range []admissionFixture{one, two} {
		for i := 0; i < 5; i++ {
			admissions.Add(1)
			go func(f admissionFixture, contract string) {
				defer admissions.Done()
				_, err := provisioning.AdmitCanonicalAsset(context.Background(), runtime,
					f.erc20Admission(t, contract), admissionERC20Binding())
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					failures = append(failures, "admission "+contract+": "+err.Error())
					return
				}
				landed++
			}(f, fmt.Sprintf("0x%040x", 0xa77ac0000+i))
		}
	}
	admissions.Wait()
	close(stop)
	activations.Wait()
	if landed != 10 || len(failures) != 0 {
		t.Fatalf("%d of 10 admissions landed beside %d activations; failures:\n%s",
			landed, activated, strings.Join(failures, "\n"))
	}
	for _, f := range []admissionFixture{one, two} {
		var behind int64
		if err := f.db.Raw(`
			SELECT (SELECT count(*) FROM chain_sync_checkpoints WHERE blockchain_id = @b AND allowlist_revision <> 6) +
			       (SELECT count(*) FROM chain_asset_states WHERE blockchain_id = @b AND allowlist_revision <> 6) +
			       (SELECT 6 - count(*) FROM asset_allowlist_revisions WHERE blockchain_id = @b)`,
			map[string]any{"b": f.blockchainID}).Scan(&behind).Error; err != nil {
			t.Fatal(err)
		}
		if behind != 0 {
			t.Fatalf("network %s: %d catalog rows are not at revision 6 after five admissions", f.blockchainID, behind)
		}
	}
}

// A payout's send gate key-shares the checkpoint and then share-locks the asset states, the reverse of an admission.
// The payout waits on the admission first, so a deadlock would cost the payout; the admission must give way instead.
func TestAPayoutHoldingTheCheckpointNeverLosesADeadlockToAnAdmission(t *testing.T) {
	t.Parallel()
	f := newAdmissionFixture(t)
	checkpoint := f.seedCheckpoint(t, "live:evm:canonical:v1")
	observer := runtimeRoleDB(t, f.db)
	payout := runtimeRoleDB(t, f.db).Begin()
	defer payout.Rollback()
	testutil.MustExec(t, payout, `SELECT id FROM chain_sync_checkpoints WHERE id = ? FOR KEY SHARE`, checkpoint)

	admission := runtimeRoleDB(t, f.db)
	reached, proceed := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	checkpointLocks := 0
	if err := admission.Callback().Row().Before("gorm:row").Register("test:hold-before-checkpoint", func(tx *gorm.DB) {
		if !strings.Contains(tx.Statement.SQL.String(), "lease_expires_at, halted_at") {
			return
		}
		mu.Lock()
		checkpointLocks++
		first := checkpointLocks == 1
		mu.Unlock()
		if first {
			close(reached)
			<-proceed
		}
	}); err != nil {
		t.Fatal(err)
	}
	admitted := make(chan error, 1)
	go func() {
		_, err := provisioning.AdmitCanonicalAsset(context.Background(), admission,
			f.erc20Admission(t, "0x00000000000000000000000000000000000a77d1"), admissionERC20Binding())
		admitted <- err
	}()
	select {
	case <-reached:
	case err := <-admitted:
		t.Fatalf("the admission ended before it locked the checkpoint: %v", err)
	}
	shared := make(chan error, 1)
	go func() {
		shared <- payout.Exec(`SELECT 1 FROM chain_asset_states WHERE blockchain_id = ?
			ORDER BY chain_asset_id FOR SHARE`, f.blockchainID).Error
	}()
	waitForSweepReservationLockWait(t, observer, "ORDER BY chain_asset_id FOR SHARE")
	close(proceed)

	if err := <-shared; err != nil {
		t.Fatalf("the payout lost its asset-state lock to an admission: %v", err)
	}
	if err := payout.Commit().Error; err != nil {
		t.Fatalf("commit the payout: %v", err)
	}
	if err := <-admitted; err != nil {
		t.Fatalf("the admission that gave way: %v", err)
	}
	if checkpointLocks < 2 {
		t.Fatalf("the admission locked the checkpoint %d times; it never gave way, so no deadlock formed", checkpointLocks)
	}
	if got := f.checkpointRevision(t, checkpoint); got != 2 {
		t.Fatalf("checkpoint revision = %d, want 2", got)
	}
}
