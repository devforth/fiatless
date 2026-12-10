package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/tokenmeta"
)

type unreadableContract struct{ err error }

func (c unreadableContract) Describe(context.Context, string) (tokenmeta.Description, error) {
	return tokenmeta.Description{}, c.err
}

type listingState struct{ revisions, assets, audits int64 }

func listingStateOf(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) listingState {
	t.Helper()
	var state listingState
	if err := db.Raw(`
		SELECT (SELECT count(*) FROM asset_allowlist_revisions WHERE blockchain_id = ?) AS revisions,
		       (SELECT count(*) FROM chain_assets WHERE blockchain_id = ?) AS assets,
		       (SELECT count(*) FROM audit_events WHERE action = 'chain_asset.admit') AS audits
	`, blockchainID, blockchainID).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	return state
}

// The console's add-token door's admission, as the api's runtime role runs it.
func admitUSDT(t *testing.T, db *gorm.DB, describer tokenmeta.Describer, blockchainID uuid.UUID, coin string, decimals int) error {
	t.Helper()
	var err error
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		_, err = AdmitAsset(context.Background(), runtime, AdmitAssetRequest{
			BlockchainID: blockchainID, Standard: models.AssetStandardTronTRC20, Contract: usdtNile, Decimals: decimals,
			Describer: describer, Coin: coin, Operator: "operator:console", Reason: "launch USDT",
		})
	})
	return err
}

// A manifest is immutable: a typo in the decimals would be permanent, so only the contract's own are listed.
func TestATokenIsListedOnlyWithTheDecimalsItsContractReports(t *testing.T) {
	db := testutilDB(t)
	blockchainID, coin := tronNetwork(t, db)
	before := listingStateOf(t, db, blockchainID)
	usdt := testutil.TokenContract{Decimals: 6}

	err := admitUSDT(t, db, usdt, blockchainID, coin, 18)
	if !errors.Is(err, ErrDecimalsMismatch) ||
		!strings.Contains(err.Error(), "the contract reports 6 decimals, the request says 18") {
		t.Fatalf("decimals 18 for a 6-decimal contract: %v, want ErrDecimalsMismatch naming both", err)
	}
	if after := listingStateOf(t, db, blockchainID); after != before {
		t.Fatalf("a refused listing wrote: %+v -> %+v", before, after)
	}

	if err := admitUSDT(t, db, usdt, blockchainID, coin, 6); err != nil {
		t.Fatalf("decimals 6 for a 6-decimal contract: %v", err)
	}
	var stored []int
	if err := db.Raw(`
		SELECT (entry->>'decimals')::int FROM asset_allowlist_revisions revision,
		       jsonb_array_elements(revision.manifest) entry
		 WHERE revision.blockchain_id = ? AND entry->>'standard' = 'tron_trc20'
	`, blockchainID).Scan(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if len(stored) != 1 || stored[0] != 6 {
		t.Fatalf("the manifest carries USDT with decimals %v, want [6]", stored)
	}
}

// What cannot be read cannot be confirmed: each cause is named and nothing is listed.
func TestNothingIsListedWhenTheContractCannotBeRead(t *testing.T) {
	db := testutilDB(t)
	blockchainID, coin := tronNetwork(t, db)
	before := listingStateOf(t, db, blockchainID)

	for name, test := range map[string]struct {
		describer tokenmeta.Describer
		cause     string
	}{
		"no reader in this process": {nil, "nothing in this process reads tron_trc20 contracts"},
		"no token at the address": {unreadableContract{
			fmt.Errorf("%w: no contract at %s", tokenmeta.ErrNotAToken, usdtNile)}, "no contract at"},
		"the node does not answer": {unreadableContract{
			errors.New("tron node: get contract: deadline exceeded")}, "deadline exceeded"},
	} {
		t.Run(name, func(t *testing.T) {
			err := admitUSDT(t, db, test.describer, blockchainID, coin, 6)
			if !errors.Is(err, ErrContractUnreadable) || !strings.Contains(err.Error(), test.cause) {
				t.Fatalf("admission = %v, want ErrContractUnreadable naming %q", err, test.cause)
			}
			if after := listingStateOf(t, db, blockchainID); after != before {
				t.Fatalf("a refused listing wrote: %+v -> %+v", before, after)
			}
		})
	}
}
