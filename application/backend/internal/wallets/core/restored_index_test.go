package core_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Before: a restored database handed out again the addresses the lost one had given to other customers. Whichever copies
// are restored in whichever order, the accept moves the counter past what every database before it can have given out.
func TestNoAddressIsHandedOutTwiceWhicheverCopiesAreRestored(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testutil.NewPostgresDB(t)
	network := seedBlockchains(t, db, 1)[0]
	mainAddress := "main-" + uuid.NewString()
	testutil.BindTreasury(t, db, network, mainAddress)
	derive := func(index uint32) string {
		if index == 0 {
			return mainAddress
		}
		return fmt.Sprintf("deposit-%d-%s", index, network)
	}
	given := map[string]string{}
	issue := func(database string, db *gorm.DB, addresses int) {
		t.Helper()
		manager := newManager(repositories.NewRepositories(db), network, derive)
		if err := manager.Init(); err != nil {
			t.Fatal(err)
		}
		for range addresses {
			wallet, err := createWallet(db, manager, uuid.New())
			if err != nil {
				t.Fatal(err)
			}
			if before, twice := given[wallet.address]; twice {
				t.Fatalf("%s handed out %s, which %s gave another customer", database, wallet.address, before)
			}
			given[wallet.address] = database
		}
	}
	restore := func(copied func(*testing.T) *gorm.DB) *gorm.DB {
		t.Helper()
		restored := copied(t)
		if _, err := ops.BeginRecovery(ctx, restored, ops.BeginRecoveryRequest{
			RecoveryPoint: time.Now(), Operator: "bob", Reason: "a restore"}); err != nil {
			t.Fatal(err)
		}
		if _, err := createWallet(restored, newManager(repositories.NewRepositories(restored), network, derive),
			uuid.New()); err == nil {
			t.Fatal("an address was handed out during the recovery")
		}
		if _, err := ops.AcceptRecovery(ctx, restored, ops.AcceptRecoveryRequest{Operator: "alice", Reason: "read"}); err != nil {
			t.Fatal(err)
		}
		return restored
	}
	// More seconds between two accepts, which stand minutes apart, than addresses: the counter's line follows the clock.
	pause := func() { time.Sleep(2100 * time.Millisecond) }

	issue("the lost database", db, 0)
	older := testutil.Dump(t, db)
	issue("the lost database", db, 3)
	first := restore(older)
	issue("the older copy", first, 1)
	newer := testutil.Dump(t, first)
	issue("the older copy", first, 1)
	pause()
	issue("the older copy again", restore(older), 1)
	pause()
	issue("the newer copy after the older", restore(newer), 1)
	pause()
	issue("the older copy after the newer", restore(older), 1)
	if len(given) != 8 {
		t.Fatalf("%d addresses handed out, want 8", len(given))
	}
}
