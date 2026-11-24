package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/testutil"
	"fiatless/internal/tokenmeta"
)

type unreadableContract struct{ err error }

func (c unreadableContract) Describe(context.Context, string) (tokenmeta.Description, error) {
	return tokenmeta.Description{}, c.err
}

func readersOf(describer tokenmeta.Describer, err error) TokenReaders {
	return func(context.Context, uuid.UUID) (tokenmeta.Describer, func(), error) {
		if err != nil {
			return nil, nil, err
		}
		return describer, func() {}, nil
	}
}

type listingState struct{ revisions, assets, tokens, audits int64 }

func listingStateOf(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) listingState {
	t.Helper()
	var state listingState
	if err := db.Raw(`
		SELECT (SELECT count(*) FROM asset_allowlist_revisions WHERE blockchain_id = ?) AS revisions,
		       (SELECT count(*) FROM chain_asset_states WHERE blockchain_id = ?) AS assets,
		       (SELECT count(*) FROM tokens WHERE blockchain_id = ?) AS tokens,
		       (SELECT count(*) FROM audit_events WHERE action = 'chain_asset.admit') AS audits
	`, blockchainID, blockchainID, blockchainID).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	return state
}

func admitAtTheCLI(t *testing.T, db *gorm.DB, readers TokenReaders, blockchainID uuid.UUID, coin, decimals string) (string, error) {
	t.Helper()
	var out strings.Builder
	var err error
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		err = Run(context.Background(), runtime, Dependencies{TokenReaders: readers}, &out, []string{"admit-asset",
			"-chain", blockchainID.String(), "-standard", "tron_trc20", "-contract", usdtNile,
			"-decimals", decimals, "-coin", coin, "-operator", "listing@example.com", "-reason", "pilot USDT"})
	})
	return out.String(), err
}

// Mainnet lists at the CLI only, and a manifest is immutable: a typo in -decimals would be permanent.
func TestTheCLIListsATokenOnlyWithTheDecimalsItsContractReports(t *testing.T) {
	db := testutilDB(t)
	blockchainID, coin := tronNetwork(t, db)
	before := listingStateOf(t, db, blockchainID)
	usdt := readersOf(testutil.TokenContract{Decimals: 6}, nil)

	_, err := admitAtTheCLI(t, db, usdt, blockchainID, coin, "18")
	if !errors.Is(err, ErrDecimalsMismatch) ||
		!strings.Contains(err.Error(), "the contract reports 6 decimals, the request says 18") {
		t.Fatalf("-decimals 18 for a 6-decimal contract: %v, want ErrDecimalsMismatch naming both", err)
	}
	if after := listingStateOf(t, db, blockchainID); after != before {
		t.Fatalf("a refused listing wrote: %+v -> %+v", before, after)
	}

	output, err := admitAtTheCLI(t, db, usdt, blockchainID, coin, "6")
	if err != nil || !strings.Contains(output, "admitted asset") {
		t.Fatalf("-decimals 6 for a 6-decimal contract: %v\n%s", err, output)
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
func TestTheCLIListsNothingWhenTheContractCannotBeRead(t *testing.T) {
	db := testutilDB(t)
	blockchainID, coin := tronNetwork(t, db)
	before := listingStateOf(t, db, blockchainID)

	for name, test := range map[string]struct {
		readers TokenReaders
		cause   string
	}{
		"no reader in this process": {nil, "nothing in this process reads tron_trc20 contracts"},
		"no node for the network": {readersOf(nil, errors.New("TRON_NODE_ADDRESS: connection refused")),
			"TRON_NODE_ADDRESS: connection refused"},
		"no token at the address": {readersOf(unreadableContract{
			fmt.Errorf("%w: no contract at %s", tokenmeta.ErrNotAToken, usdtNile)}, nil), "no contract at"},
		"the node does not answer": {readersOf(unreadableContract{
			errors.New("tron node: get contract: deadline exceeded")}, nil), "deadline exceeded"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := admitAtTheCLI(t, db, test.readers, blockchainID, coin, "6")
			if !errors.Is(err, ErrContractUnreadable) || !strings.Contains(err.Error(), test.cause) {
				t.Fatalf("admit-asset = %v, want ErrContractUnreadable naming %q", err, test.cause)
			}
			if after := listingStateOf(t, db, blockchainID); after != before {
				t.Fatalf("a refused listing wrote: %+v -> %+v", before, after)
			}
		})
	}
}
