package core_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Before: a backup taken during an open recovery brought its floors back, recovery-accept passed on them, and the
// addresses handed out since went to other customers.
func TestABackupTakenDuringARecoveryAsksForItsFloorsAgain(t *testing.T) {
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
	begin := func(db *gorm.DB) {
		t.Helper()
		if _, err := ops.BeginRecovery(ctx, db, ops.BeginRecoveryRequest{
			RecoveryPoint: time.Now(), Operator: "bob", Reason: "a restore"}); err != nil {
			t.Fatal(err)
		}
	}
	floor := func(db *gorm.DB, index int64) {
		t.Helper()
		if _, err := ops.SetRecoveryIndexFloor(ctx, db, ops.SetRecoveryIndexFloorRequest{
			BlockchainID: network, Index: index, Operator: "alice", Reason: "the log"}); err != nil {
			t.Fatal(err)
		}
	}
	accept := func(db *gorm.DB) error {
		_, _, err := ops.AcceptRecovery(ctx, db, ops.AcceptRecoveryRequest{Operator: "alice", Reason: "checked"})
		return err
	}
	issue := func(db *gorm.DB) string {
		t.Helper()
		manager := newManager(repositories.NewRepositories(db), network, derive)
		if err := manager.Init(); err != nil {
			t.Fatal(err)
		}
		wallet, err := createWallet(db, manager, uuid.New())
		if err != nil {
			t.Fatal(err)
		}
		return wallet.address
	}
	issue(db)
	begin(db)
	floor(db, 1)
	restore := testutil.Dump(t, db)
	if err := accept(db); err != nil {
		t.Fatalf("accept the first recovery: %v", err)
	}
	given := []string{issue(db), issue(db)}

	restored := restore(t)
	begin(restored)
	var refusal *ops.RecoveryRefusal
	if err := accept(restored); !errors.As(err, &refusal) ||
		!strings.Contains(refusal.Message, "no deposit index floor is set") {
		t.Fatalf("accept = %v, want the refusal for a floor of this recovery", err)
	}
	// The same index as before the restore, then the one the lost database reached.
	floor(restored, 1)
	floor(restored, 3)
	if err := accept(restored); err != nil {
		t.Fatalf("accept with its own floor: %v", err)
	}
	if next := issue(restored); next == given[0] || next == given[1] {
		t.Fatalf("the restored database handed out %s again", next)
	}
}
