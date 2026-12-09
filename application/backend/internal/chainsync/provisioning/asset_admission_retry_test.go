package provisioning_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/assets"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

func (f admissionFixture) coinCode(t *testing.T) string {
	t.Helper()
	var code string
	if err := f.db.Raw(`SELECT code FROM coins WHERE id = ?`, f.coinID).Scan(&code).Error; err != nil {
		t.Fatal(err)
	}
	return code
}

// The console's Add token admission, as the api's runtime role runs it; the revision it published.
func (f admissionFixture) consoleAdmit(db *gorm.DB, contract, coin string) (int64, error) {
	result, err := ops.AdmitAsset(context.Background(), db, ops.AdmitAssetRequest{
		BlockchainID: f.blockchainID, Standard: models.AssetStandardEVMERC20, Contract: contract, Decimals: 6,
		Describer: testutil.TokenContract{Decimals: 6}, Coin: coin, Operator: "operator:console", Reason: "listing test",
	})
	return result.Revision, err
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

// The console's admission began, then reached the network lock only after another admission published: it reads that
// revision under the lock and admits on top of it.
func TestAnAdmissionThatBeganBeforeAnotherPublishedAdmitsOnTopOfIt(t *testing.T) {
	t.Parallel()
	f := newAdmissionFixture(t)
	checkpoint := f.seedCheckpoint(t, "live:evm:canonical:v1")
	coin := f.coinCode(t)
	slow := testutil.RuntimeRoleDB(t, f.db)
	reached, proceed := make(chan struct{}), make(chan struct{})
	var once sync.Once
	if err := slow.Callback().Row().Before("gorm:row").Register("test:hold-network-lock", func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "FOR NO KEY UPDATE") {
			once.Do(func() { close(reached); <-proceed })
		}
	}); err != nil {
		t.Fatal(err)
	}

	type admitted struct {
		revision int64
		err      error
	}
	console := make(chan admitted, 1)
	go func() {
		revision, err := f.consoleAdmit(slow, "0x00000000000000000000000000000000000a77a1", coin)
		console <- admitted{revision, err}
	}()
	select {
	case <-reached:
	case done := <-console:
		t.Fatalf("the console's admission ended before the network lock: %v", done.err)
	}
	if _, err := provisioning.AdmitCanonicalAsset(context.Background(), testutil.RuntimeRoleDB(t, f.db),
		f.erc20Admission(t, "0x00000000000000000000000000000000000a77a2"), admissionERC20Binding()); err != nil {
		t.Fatalf("the later admission: %v", err)
	}
	close(proceed)
	if done := <-console; done.err != nil || done.revision != 3 {
		t.Fatalf("an admission that began before another published = revision %d, %v; want revision 3", done.revision,
			done.err)
	}
	if got := f.checkpointRevision(t, checkpoint); got != 3 {
		t.Fatalf("checkpoint revision = %d, want 3", got)
	}
}

// A scanner tick holds the checkpoint lease for a moment; the console's admission waits it out.
func TestTheConsolesAdmissionWaitsOutAScannerTick(t *testing.T) {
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

	if _, err := f.consoleAdmit(testutil.RuntimeRoleDB(t, f.db), "0x00000000000000000000000000000000000a77b1",
		f.coinCode(t)); err != nil {
		t.Fatalf("the admission did not wait out a scanner tick: %v", err)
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
	// Each attempt's wait on the checkpoint, by its transaction's start: query_start moves from Bind to Execute of one
	// statement, and wait_event is read live beside a snapshot, so one wait could read as two.
	var waits []time.Time
	deadline := time.Now().Add(10 * time.Second)
	for len(waits) < 3 && time.Now().Before(deadline) {
		var started []time.Time
		if err := runtime.Raw(`
			SELECT xact_start FROM pg_stat_activity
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
