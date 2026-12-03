package schemaupgrade

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

const assetStateSlug = "_an_asset_carries_its_own_state."

// What an asset's row may change; every other column is its identity.
var assetStateColumns = []string{"deposit_enabled", "reason_code", "state", "updated_at", "verification",
	"verified_position", "withdraw_enabled"}

// The state shares the asset's row, so the row's guard is by column: each identity column refuses a write by the api's
// role, a deleted row is refused, and the state changes.
func TestAnAssetsIdentityStaysImmutableWhileItsStateChanges(t *testing.T) {
	t.Parallel()
	f := seedBalanceFixture(t, "tron", "2b6653dc", "TAssetIdentityTreasury00000000001")
	token := f.tokenCoin(t, "USDC")
	var columns []struct {
		Name string `gorm:"column:attname"`
		Type string `gorm:"column:type"`
	}
	if err := f.db.Raw(`
		SELECT attname, format_type(atttypid, NULL) AS type FROM pg_attribute
		 WHERE attrelid = 'public.chain_assets'::regclass AND attnum > 0 AND NOT attisdropped ORDER BY attname`).
		Scan(&columns).Error; err != nil {
		t.Fatal(err)
	}
	changed := map[string]string{"uuid": "gen_random_uuid()", "text": "%s || 'x'", "character varying": "%s || 'x'",
		"integer": "%s + 1", "bigint": "%s + 1", "jsonb": `'{"other": true}'`,
		"timestamp with time zone": "%s - interval '1 hour'"}
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		identity := 0
		for _, column := range columns {
			if slices.Contains(assetStateColumns, column.Name) {
				continue
			}
			identity++
			value := strings.ReplaceAll(changed[column.Type], "%s", column.Name)
			err := runtime.Exec(`UPDATE chain_assets SET `+column.Name+` = `+value+` WHERE id = ?`, token).Error
			testutil.RequireRefusal(t, err, "55000", "chain asset identity is immutable", "change "+column.Name)
		}
		if identity != 10 {
			t.Errorf("an asset has %d identity columns, want the 10 the guard names", identity)
		}
		err := runtime.Exec(`DELETE FROM chain_assets WHERE id = ?`, token).Error
		testutil.RequireRefusal(t, err, "55000", "chain asset identity is immutable", "delete the asset")
		mustExec(t, runtime, `
			UPDATE chain_assets SET state = 'active', reason_code = NULL, deposit_enabled = true, withdraw_enabled = true,
			       verified_position = 7, verification = '{"source": "test"}', updated_at = clock_timestamp()
			 WHERE id = ?`, token)
	})
}

// An upgrade and its rollback keep every asset's state, a quarantined one's reason included.
func TestTheAssetStateFoldKeepsEveryStateBothWays(t *testing.T) {
	t.Parallel()
	f := seedBalanceFixture(t, "tron", "2b6653dc", "TAssetStateFoldTreasury0000000001")
	token := f.tokenCoin(t, "USDC")
	mustExec(t, f.db, `UPDATE chain_assets SET state = 'quarantined', reason_code = 'operator_hold' WHERE id = ?`, token)
	const row = `concat_ws('|', state, reason_code, deposit_enabled, withdraw_enabled, verified_position, verification,
		created_at, updated_at)`
	read := func(tx *gorm.DB, query string) []string {
		t.Helper()
		var rows []string
		if err := tx.Raw(query, f.blockchainID).Scan(&rows).Error; err != nil {
			t.Fatal(err)
		}
		return rows
	}
	before := read(f.db, `SELECT id::text || `+row+` FROM chain_assets WHERE blockchain_id = ? ORDER BY id`)
	up, version := migrationFileBySlug(t, assetStateSlug, "up")
	err := f.db.Transaction(func(tx *gorm.DB) error {
		mustExec(t, tx, evidenceGuard.ReplaceAllString(testutil.ConcatenatedDownMigrationsFrom(t, uint64(version)), ""))
		if rolled := read(tx, `SELECT chain_asset_id::text || `+row+`
			FROM chain_asset_states WHERE blockchain_id = ? ORDER BY chain_asset_id`); !slices.Equal(rolled, before) {
			t.Errorf("rolled back the states read\n%v\nwant\n%v", rolled, before)
		}
		mustExec(t, tx, migrationBody(t, up))
		if after := read(tx, `SELECT id::text || `+row+`
			FROM chain_assets WHERE blockchain_id = ? ORDER BY id`); !slices.Equal(after, before) {
			t.Errorf("upgraded again the states read\n%v\nwant\n%v", after, before)
		}
		return errRolledBack
	})
	if !errors.Is(err, errRolledBack) {
		t.Fatalf("the round trip: %v", err)
	}
}
