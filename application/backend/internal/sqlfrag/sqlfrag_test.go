package sqlfrag_test

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm/clause"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintf(os.Stderr, "start shared postgres: %v\n", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

// The sweep gates read a network's native funds whatever its native ledger rows: jsonb_object_agg keeps one value of a
// repeated key, so a second row, which today's constraints refuse, would have hidden the other's funds.
func TestANetworksNativeHoldableSumsEveryNativeLedgerRow(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	fixture.Credit(t, db, fixture.NativeAssetID, "1")
	testutil.MustExec(t, db, `ALTER TABLE chain_assets DROP CONSTRAINT ck_chain_assets_native_key`)
	var native models.CanonicalAsset
	if err := db.Where("id = ?", fixture.NativeAssetID).Take(&native).Error; err != nil {
		t.Fatal(err)
	}
	second := native
	second.ID, second.AssetKey, second.CreatedAt, second.UpdatedAt = uuid.New(), "native-2", time.Time{}, time.Time{}
	if err := db.Omit(clause.Associations).Create(&second).Error; err != nil {
		t.Fatalf("seed a second native asset: %v", err)
	}
	fixture.Credit(t, db, second.ID, "2")
	// A token pays no fee.
	fixture.Credit(t, db, fixture.TokenAssetID, "5")
	holdable := func(network uuid.UUID) string {
		t.Helper()
		var atomic string
		if err := db.Raw(`SELECT trim_scale(`+sqlfrag.NativeHoldableOf("?::uuid")+`)::text`, network).
			Scan(&atomic).Error; err != nil {
			t.Fatal(err)
		}
		return atomic
	}
	if got := holdable(fixture.BlockchainID); got != "3000000000000000000" {
		t.Fatalf("two native rows of 1 and 2 hold %s atomic, want both: 3000000000000000000", got)
	}
	if got := holdable(uuid.New()); got != "0" {
		t.Fatalf("a network with no native row holds %s, want 0", got)
	}
}
