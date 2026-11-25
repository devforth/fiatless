package repositories_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatless/internal/assets"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/ops"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
	"fiatless/internal/walletallocation"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (f admissionFixture) coinCode(t *testing.T) string {
	t.Helper()
	var code string
	if err := f.db.Raw(`SELECT code FROM coins WHERE id = ?`, f.coinID).Scan(&code).Error; err != nil {
		t.Fatal(err)
	}
	return code
}

func (f admissionFixture) cliAdmit(db *gorm.DB, output *strings.Builder, contract, coin string) error {
	return ops.Run(context.Background(), db, ops.Dependencies{TokenReaders: testutil.TokenContract{Decimals: 6}.Readers},
		output, []string{"admit-asset",
			"-chain", f.blockchainID.String(), "-standard", "evm_erc20", "-contract", contract, "-decimals", "6",
			"-coin", coin, "-operator", "operator:test", "-reason", "listing test"})
}

func (f admissionFixture) erc20Admission(t *testing.T, contract string) provisioning.AdmitAsset {
	t.Helper()
	asset, err := assets.NewEVMERC20(contract)
	if err != nil {
		t.Fatal(err)
	}
	return provisioning.AdmitAsset{
		BlockchainID: f.blockchainID, Asset: asset, AmountModel: ledger.AmountModelAtomicInteger,
		Decimals: 6, CoinID: f.coinID, Owner: "admission-test",
	}
}

// The CLI's transaction reads its clock first, then reaches the network lock only after another admission
// published: that revision is newer than its clock, so it runs again in a fresh transaction rather than refusing.
func TestAnAdmissionThatBeganBeforeAnotherPublishedRunsAgain(t *testing.T) {
	t.Parallel()
	f := newAdmissionFixture(t)
	checkpoint := f.seedCheckpoint(t, "live:evm:canonical:v1")
	coin := f.coinCode(t)
	slow := runtimeRoleDB(t, f.db)
	reached, proceed := make(chan struct{}), make(chan struct{})
	var once sync.Once
	if err := slow.Callback().Row().Before("gorm:row").Register("test:hold-network-lock", func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "FOR NO KEY UPDATE") {
			once.Do(func() { close(reached); <-proceed })
		}
	}); err != nil {
		t.Fatal(err)
	}

	var output strings.Builder
	cli := make(chan error, 1)
	go func() {
		cli <- f.cliAdmit(slow, &output, "0x00000000000000000000000000000000000a77a1", coin)
	}()
	select {
	case <-reached:
	case err := <-cli:
		t.Fatalf("the CLI admission ended before the network lock: %v", err)
	}
	if _, err := provisioning.AdmitCanonicalAsset(context.Background(), runtimeRoleDB(t, f.db),
		f.erc20Admission(t, "0x00000000000000000000000000000000000a77a2"), admissionERC20Binding()); err != nil {
		t.Fatalf("the later admission: %v", err)
	}
	close(proceed)
	if err := <-cli; err != nil {
		t.Fatalf("an admission that began before another published was refused: %v", err)
	}
	if !strings.Contains(output.String(), "at allowlist revision 3") {
		t.Fatalf("CLI output %q, want the asset admitted at revision 3", output.String())
	}
	if got := f.checkpointRevision(t, checkpoint); got != 3 {
		t.Fatalf("checkpoint revision = %d, want 3", got)
	}
}

// Another admission publishes while this one waits for the network lock, on every attempt. Out of attempts, the
// error says so and names a revision published after it began; that revision is live, not staged.
func TestAnAdmissionOvertakenOnEveryAttemptSaysWhatOvertookIt(t *testing.T) {
	t.Parallel()
	f := newAdmissionFixture(t)
	f.seedCheckpoint(t, "live:evm:canonical:v1")
	slow := runtimeRoleDB(t, f.db)
	reached, proceed := make(chan struct{}), make(chan struct{})
	if err := slow.Callback().Row().Before("gorm:row").Register("test:hold-network-lock", func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "FOR NO KEY UPDATE") {
			reached <- struct{}{}
			<-proceed
		}
	}); err != nil {
		t.Fatal(err)
	}
	slowest := f.erc20Admission(t, "0x00000000000000000000000000000000000a77f0")
	admitted := make(chan error, 1)
	go func() {
		_, err := provisioning.AdmitCanonicalAsset(context.Background(), slow, slowest, admissionERC20Binding())
		admitted <- err
	}()
	fast := runtimeRoleDB(t, f.db)
	for attempt := 1; attempt <= 3; attempt++ {
		select {
		case <-reached:
		case err := <-admitted:
			t.Fatalf("attempt %d never ran: %v", attempt, err)
		}
		if _, err := provisioning.AdmitCanonicalAsset(context.Background(), fast,
			f.erc20Admission(t, "0x00000000000000000000000000000000000a77f"+string(rune('0'+attempt))),
			admissionERC20Binding()); err != nil {
			t.Fatalf("the admission that overtakes attempt %d: %v", attempt, err)
		}
		proceed <- struct{}{}
	}
	err := <-admitted
	if !errors.Is(err, provisioning.ErrAllowlistRaced) ||
		!strings.Contains(err.Error(), "admission gave up after 3 attempts") ||
		!strings.Contains(err.Error(), "revision 4 was published after this admission began") {
		t.Fatalf("error = %v, want it to give up naming revision 4 as published after it began", err)
	}
}

// A scanner tick holds the checkpoint lease for a moment; the CLI waits it out as the console does.
func TestTheCLIAdmissionWaitsOutAScannerTick(t *testing.T) {
	t.Parallel()
	f := newAdmissionFixture(t)
	checkpoint := f.seedCheckpoint(t, "live:evm:canonical:v1")
	var lease struct {
		StartedAt time.Time `gorm:"column:started_at"`
		ExpiresAt time.Time `gorm:"column:expires_at"`
	}
	if err := f.db.Raw(`
		UPDATE chain_sync_checkpoints
		   SET lease_owner = 'scanner', lease_acquired_at = clock_timestamp(),
		       lease_expires_at = clock_timestamp() + interval '1500 milliseconds'
		 WHERE id = ?
		RETURNING lease_acquired_at AS started_at, lease_expires_at AS expires_at`, checkpoint).
		Scan(&lease).Error; err != nil {
		t.Fatal(err)
	}

	var output strings.Builder
	if err := f.cliAdmit(runtimeRoleDB(t, f.db), &output, "0x00000000000000000000000000000000000a77b1",
		f.coinCode(t)); err != nil {
		t.Fatalf("the CLI did not wait out a scanner tick: %v", err)
	}
	var adoptedAt time.Time
	if err := f.db.Raw(`SELECT updated_at FROM chain_sync_checkpoints WHERE id = ?`, checkpoint).
		Scan(&adoptedAt).Error; err != nil {
		t.Fatal(err)
	}
	if got := f.checkpointRevision(t, checkpoint); got != 2 || adoptedAt.Before(lease.ExpiresAt) {
		t.Fatalf("checkpoint at revision %d adopted at %s, want revision 2 after the lease ended at %s",
			got, adoptedAt, lease.ExpiresAt)
	}
}

// A payout broadcasting holds the checkpoint key-shared for longer than an admission waits for it (half a second),
// on every attempt. The admission backs off before each new attempt and, out of attempts, says it gave up.
func TestAnAdmissionThatLosesEveryAttemptBacksOffAndSaysSo(t *testing.T) {
	t.Parallel()
	f := newAdmissionFixture(t)
	checkpoint := f.seedCheckpoint(t, "live:evm:canonical:v1")
	payout := f.db.Begin()
	defer payout.Rollback()
	testutil.MustExec(t, payout, `SELECT id FROM chain_sync_checkpoints WHERE id = ? FOR KEY SHARE`, checkpoint)

	admitted, runtime := f.admitConcurrently(t, "0x00000000000000000000000000000000000a77c1")
	// Each attempt's wait on the checkpoint, by the statement start the database recorded.
	var waits []time.Time
	deadline := time.Now().Add(10 * time.Second)
	for len(waits) < 3 && time.Now().Before(deadline) {
		var started []time.Time
		if err := runtime.Raw(`
			SELECT query_start FROM pg_stat_activity
			 WHERE datname = current_database() AND pid <> pg_backend_pid() AND state = 'active'
			   AND wait_event_type = 'Lock' AND query LIKE '%lease_expires_at, halted_at%'`).
			Scan(&started).Error; err != nil {
			t.Fatal(err)
		}
		if len(started) == 1 && (len(waits) == 0 || started[0].After(waits[len(waits)-1])) {
			waits = append(waits, started[0])
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(waits) != 3 {
		t.Fatalf("saw %d timed-out waits on the checkpoint, want 3", len(waits))
	}
	for i := 1; i < len(waits); i++ {
		if gap, least := waits[i].Sub(waits[i-1]), 500*time.Millisecond+100*time.Millisecond<<(i-1); gap < least {
			t.Errorf("attempt %d began %s after attempt %d, want at least %s: no backoff", i+1, gap, i, least)
		}
	}
	err := <-admitted
	var database *pgconn.PgError
	if !errors.As(err, &database) || database.Code != "55P03" {
		t.Fatalf("error = %v, want the third lock timeout", err)
	}
	if !strings.Contains(err.Error(), "admission gave up after 3 attempts") {
		t.Fatalf("the exhausted retry does not say so: %q", err)
	}
	if got := f.checkpointRevision(t, checkpoint); got != 1 {
		t.Fatalf("checkpoint revision = %d after a refused admission, want 1", got)
	}
}

// The API queues an address pinned at revision 1, then a listing adopts revision 2 on every asset state before
// the allocation lane runs. The native asset is still listed, so the address activates, as the runtime role.
func TestAnAddressQueuedBeforeAListingStillActivates(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newAdmissionFixture(t)
	f.seedCheckpoint(t, "live:evm:canonical:v1")
	native := provisioning.DeriveCanonicalAssetID(f.blockchainID, "native")
	queued, err := newExternalStore(t, f.db, f.blockchainID).CreateQueuedDepositWallet(ctx,
		externalClaim("queued-before-listing-"+uuid.NewString()), repositories.CreateDepositWalletParams{
			NetworkID: f.blockchainID, ExternalID: "queued-before-listing-" + uuid.NewString(),
			AssetIDs: []uuid.UUID{native}, RequestedBy: "listing-test",
		})
	if err != nil {
		t.Fatalf("queue the address: %v", err)
	}
	f.admitContract(t, "0x00000000000000000000000000000000000a77e1")

	allocation, err := walletallocation.NewSQLStore(runtimeRoleDB(t, f.db))
	if err != nil {
		t.Fatal(err)
	}
	job, err := allocation.Claim(ctx, "listing-test", []uuid.UUID{f.blockchainID}, time.Minute)
	if err != nil || job == nil || job.ID != queued.ResourceID {
		t.Fatalf("claim the queued address: %+v, %v", job, err)
	}
	// What the allocator derives before completing: the custody root and the address's wallet row.
	address, metaID := "0x"+strings.Repeat("e1", 20), uuid.New()
	if err := f.db.Omit(clause.Associations).Create(&models.WalletMeta{
		ID: metaID, MainWallet: "0x" + strings.Repeat("e0", 20), BlockchainID: f.blockchainID,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Omit(clause.Associations).Create(&models.Wallet{
		ID: job.ID, Address: address, MetaID: metaID, Index: 1, DerivationPath: "m/44'/60'/0'/0/1",
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := allocation.Complete(ctx, *job, walletallocation.Allocation{
		WalletID: job.ID, Address: address, ActualAddressType: "evm_hex",
	}); err != nil {
		t.Fatalf("an address queued before an unrelated listing did not activate: %v", err)
	}
}
