package scan

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/assets"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A network seeded at revision 1 whose scanner loaded its assets there and has no checkpoint yet.
type firstCheckpoint struct {
	owner, runtime *gorm.DB
	coinID         uuid.UUID
	blockchainID   uuid.UUID
	source         *fakeSource
	decoder        Decoder[testObservation]
	writer         Writer
	scanner        *Scanner[testObservation]
	reloads        []int64
}

func newFirstCheckpoint(t *testing.T) *firstCheckpoint {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Ether', 'ETH')`,
		coinID, "first-"+coinID.String())
	testutil.MustExec(t, db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, 'evm-98772', 'EVM', 'ETH', ?, true)`, chainID, coinID)
	testutil.MustExec(t, db, `INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'First checkpoint', 'ETH', 'testnet')`, blockchainID, chainID)
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "eip155", Reference: "98772",
		NativeDecimals: 18, RequiredConfirmations: 1,
		ProvisioningReason: "first checkpoint test", VerificationSource: "test",
		// Makes transferBlock's sender a tracked address.
		Signer: &provisioning.SignerBinding{Profile: "local", DerivationScheme: "bip44", CoinType: 60,
			MainAddress: testAddress(1), MainDerivationPath: "m/44'/60'/0'/0/0", ChangeReason: "first checkpoint test"},
	}}, "first-checkpoint-test"); err != nil {
		t.Fatalf("seed the network: %v", err)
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
	anchor := Head{Position: 1, Hash: testHash(1)}
	source := &fakeSource{
		heads:       Heads{Observed: anchor, Safe: &anchor, Finalized: &anchor, ObservedAt: time.Now().UTC()},
		blocks:      map[uint64]BlockEnvelope[testObservation]{1: emptyBlock(1, testHash(1), testHash(0))},
		blockErrors: map[uint64]error{}, headerCalls: map[uint64]int{}, blockCalls: map[uint64]int{},
	}
	f := &firstCheckpoint{owner: db, runtime: runtime, coinID: coinID, blockchainID: blockchainID,
		source: source, decoder: decoder, writer: writer}
	f.scanner = f.compose(t, 1)
	return f
}

// A scanner as a process composes one: pinned to the revision its assets loaded at, reloading on adoption.
func (f *firstCheckpoint) compose(t *testing.T, revision int64) *Scanner[testObservation] {
	t.Helper()
	scanner, err := NewScanner(f.runtime, Source[testObservation](f.source), f.decoder, f.writer, Config{
		Stream: testStream, BlockchainID: f.blockchainID, AllowlistRevision: revision,
		Owner: "first-checkpoint", Provider: "test-rpc", LeaseDuration: time.Minute,
		MaxReorgDepth: 8, AddressMode: canonical.AddressCaseInsensitive,
	})
	if err != nil {
		t.Fatal(err)
	}
	scanner.SetReloader(func(_ context.Context, revision int64) (Decoder[testObservation], error) {
		f.reloads = append(f.reloads, revision)
		return f.decoder, nil
	})
	return scanner
}

func (f *firstCheckpoint) admit() (provisioning.AdmissionResult, error) {
	asset, err := assets.NewEVMERC20("0x00000000000000000000000000000000000a77f1")
	if err != nil {
		return provisioning.AdmissionResult{}, err
	}
	return provisioning.AdmitCanonicalAsset(context.Background(), f.runtime, provisioning.AdmitAsset{
		BlockchainID: f.blockchainID, Asset: asset, AmountModel: ledger.AmountModelAtomicInteger,
		Decimals: 6, CoinID: f.coinID, Owner: "first-checkpoint-test",
	}, erc20Binding())
}

func (f *firstCheckpoint) checkpointRevision(t *testing.T) int64 {
	t.Helper()
	var revision int64
	if err := f.owner.Raw(`SELECT allowlist_revision FROM chain_sync_checkpoints WHERE blockchain_id = ? AND stream = ?`,
		f.blockchainID, testStream).Scan(&revision).Error; err != nil {
		t.Fatal(err)
	}
	return revision
}

// The first block after provisioning is decoded and stamped at the adopted revision, never the loaded one.
func (f *firstCheckpoint) requireFirstBlockAt(t *testing.T, revision int64) {
	t.Helper()
	f.source.setBlock(transferBlock(2, testHash(2), testHash(1), testHash(902)))
	f.source.setHeads(2, testHash(2))
	if result, err := f.scanner.RunOnce(context.Background()); err != nil || result.Outcome != OutcomeBlock {
		t.Fatalf("the first step after provisioning = %+v, %v; want a committed block", result, err)
	}
	var stamped []int64
	if err := f.owner.Model(&models.ChainEvent{}).Where("blockchain_id = ?", f.blockchainID).
		Pluck("allowlist_revision", &stamped).Error; err != nil {
		t.Fatal(err)
	}
	if len(stamped) == 0 || len(f.reloads) != 1 || f.reloads[0] != revision {
		t.Fatalf("events at %v after reloads %v; want the transfer stamped at %d after one reload to it",
			stamped, f.reloads, revision)
	}
	for _, got := range stamped {
		if got != revision {
			t.Fatalf("an event carries revision %d, want %d (all: %v)", got, revision, stamped)
		}
	}
}

// A session outside any transaction, holding advisory locks for a test.
func heldSession(t *testing.T, db *gorm.DB) func(query string, args ...any) {
	t.Helper()
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	session, err := pool.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return func(query string, args ...any) {
		t.Helper()
		if _, err := session.ExecContext(context.Background(), query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
}

// Returns once want backends of this database wait on a lock, or once done has an answer.
func waitForLockWaiters(t *testing.T, db *gorm.DB, want int64, done chan error, what string) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); len(done) == 0; time.Sleep(5 * time.Millisecond) {
		var waiting int64
		// pg_locks, not wait_event: the test's role cannot read another role's wait.
		if err := db.Raw(`SELECT count(DISTINCT held.pid) FROM pg_locks AS held
			JOIN pg_stat_activity AS activity ON activity.pid = held.pid
			WHERE NOT held.granted AND activity.datname = current_database()`).Scan(&waiting).Error; err != nil {
			t.Fatal(err)
		}
		if waiting >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never waited on a lock (%d waiting)", what, waiting)
		}
	}
}

// The transaction that writes the first checkpoint began before an admission committed revision 2: it must still
// read 2, so the checkpoint never starts one revision behind its network.
func TestTheFirstCheckpointReadsARevisionCommittedAfterItsTransactionBegan(t *testing.T) {
	f := newFirstCheckpoint(t)
	hold := heldSession(t, f.owner)
	key := f.blockchainID.String() + ":" + testStream
	hold(`SELECT pg_advisory_lock(hashtextextended($1, 0))`, key)
	provisioned := make(chan error, 1)
	go func() {
		_, err := ProvisionAll(context.Background(), f.scanner)
		provisioned <- err
	}()
	waitForLockWaiters(t, f.owner, 1, provisioned, "the provisioning transaction")
	var began time.Time
	if err := f.owner.Raw(`SELECT clock_timestamp()`).Scan(&began).Error; err != nil {
		t.Fatal(err)
	}

	admitted, err := f.admit()
	if err != nil || admitted.Revision != 2 {
		t.Fatalf("admission beside the provisioning = %+v, %v; want revision 2", admitted, err)
	}
	var activated time.Time
	if err := f.owner.Raw(`SELECT activated_at FROM asset_allowlist_revisions WHERE blockchain_id = ? AND revision = 2`,
		f.blockchainID).Scan(&activated).Error; err != nil {
		t.Fatal(err)
	}
	if !activated.After(began) {
		t.Fatalf("premise: revision 2 activated at %s, not after the provisioning transaction waited at %s",
			activated, began)
	}
	hold(`SELECT pg_advisory_unlock(hashtextextended($1, 0))`, key)
	if err := <-provisioned; err != nil {
		t.Fatalf("provision beside the admission: %v", err)
	}
	if got := f.checkpointRevision(t); got != 2 {
		t.Fatalf("the first checkpoint is at revision %d, want the admitted 2", got)
	}
	f.requireFirstBlockAt(t, 2)
}

// An admission reaching the network while its first checkpoint is written waits on the network, then adopts it.
func TestAnAdmissionRacingTheFirstCheckpointAdoptsIt(t *testing.T) {
	f := newFirstCheckpoint(t)
	const pause = 7_774_401
	testutil.MustExec(t, f.owner, fmt.Sprintf(`
		CREATE FUNCTION race_pause_checkpoint() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN PERFORM pg_advisory_xact_lock_shared(%d); RETURN NEW; END $$`, pause))
	testutil.MustExec(t, f.owner, `CREATE TRIGGER race_pause_checkpoint BEFORE INSERT ON chain_sync_checkpoints
		FOR EACH ROW EXECUTE FUNCTION race_pause_checkpoint()`)
	hold := heldSession(t, f.owner)
	hold(`SELECT pg_advisory_lock($1)`, pause)

	provisioned := make(chan error, 1)
	go func() {
		_, err := ProvisionAll(context.Background(), f.scanner)
		provisioned <- err
	}()
	waitForLockWaiters(t, f.owner, 1, provisioned, "the checkpoint insert")
	var admitted provisioning.AdmissionResult
	adopted := make(chan error, 1)
	go func() {
		var err error
		admitted, err = f.admit()
		adopted <- err
	}()
	waitForLockWaiters(t, f.owner, 2, adopted, "the admission")
	hold(`SELECT pg_advisory_unlock($1)`, pause)
	if err := <-provisioned; err != nil {
		t.Fatalf("provision beside the admission: %v", err)
	}
	if err := <-adopted; err != nil {
		t.Fatalf("admission beside the provisioning: %v", err)
	}
	if got := f.checkpointRevision(t); got != 2 || admitted.Revision != 2 || admitted.Adoption.CheckpointsMoved != 1 {
		t.Fatalf("checkpoint at revision %d after admission %+v; want 2, adopted by the admission", got, admitted)
	}
	f.requireFirstBlockAt(t, 2)
}

// A restart loads its assets at revision 1; an admission adopts 2 on the stored checkpoint before the restart reads
// it. The process still provisions the network, and its first claim adopts 2.
func TestARestartProvisionsACheckpointAnAdmissionMovedOn(t *testing.T) {
	f := newFirstCheckpoint(t)
	if _, err := ProvisionAll(context.Background(), f.scanner); err != nil {
		t.Fatalf("provision the network: %v", err)
	}
	restarted := f.compose(t, 1)
	admitted, err := f.admit()
	if err != nil || admitted.Revision != 2 || admitted.Adoption.CheckpointsMoved != 1 {
		t.Fatalf("admission during the restart = %+v, %v; want revision 2 adopted on the checkpoint", admitted, err)
	}
	// One that cannot reload would decode 2 with 1's decoder; one past the checkpoint has a revision it never adopted.
	bare := f.compose(t, 1)
	bare.SetReloader(nil)
	for _, refused := range []struct {
		scanner *Scanner[testObservation]
		want    string
	}{{bare, "revision is 2, configured 1"}, {f.compose(t, 3), "revision is 2, configured 3"}} {
		if _, err := ProvisionAll(context.Background(), refused.scanner); !errors.Is(err, ErrInvalidConfiguration) ||
			!strings.Contains(err.Error(), refused.want) {
			t.Fatalf("provisioning = %v; want refused with %q", err, refused.want)
		}
	}
	if _, err := ProvisionAll(context.Background(), restarted); err != nil {
		t.Fatalf("the restart provisions = %v; want the network up at the revision the admission adopted", err)
	}
	f.scanner = restarted
	f.requireFirstBlockAt(t, 2)
}
