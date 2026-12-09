package repositories_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// X3: XRPL rows keep rippled's spelling (bare, upper case), so the merchant's tx_hash filter matches the value as sent
// or in that spelling; a hash spelled as stored still matches only itself.
func TestTheTransactionHashFilterFindsAnXRPLHashInAnySpelling(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	store := repositoriestest.NewExternalStore(t, db, fixture.BlockchainID)
	policyID, version := seedAmountsConfirmationPolicy(t, db, fixture.BlockchainID)
	seed := func(hash string) uuid.UUID {
		id := seedAmountsTransaction(t, db, fixture.BlockchainID, policyID, version, hash)
		seedTransactionRole(t, db, fixture.BlockchainID, id, "deposit")
		return id
	}
	lower := strings.Repeat("ab12", 16)
	xrpl := seed(strings.ToUpper(lower))
	evm := seed("0x" + strings.Repeat("cd34", 16))
	signature := "5VERv8NMvzbJMEkV8xnrLkEaWRtSz9CosKDYjCJjBRnbJLgp8uirBgmQpjKhoR4tjF3ZpRzrFmBV6UjKdiSZkQUW"
	base58 := seed(signature)

	for query, want := range map[string][]uuid.UUID{
		strings.ToUpper(lower):            {xrpl},
		lower:                             {xrpl},
		"0x" + lower:                      {xrpl},
		"0X" + strings.ToUpper(lower):     {xrpl},
		"0x" + strings.Repeat("cd34", 16): {evm},
		strings.ToUpper(strings.Repeat("cd34", 16)): nil,
		signature:    {base58},
		"not-a-hash": nil,
	} {
		records, err := store.ListTransactions(context.Background(), repositories.TransactionListQuery{
			Limit: 10, TxHash: query,
		})
		if err != nil {
			t.Fatalf("tx_hash %s: %v", query, err)
		}
		var got []uuid.UUID
		for _, record := range records {
			got = append(got, record.ID)
		}
		if len(got) != len(want) || (len(want) == 1 && got[0] != want[0]) {
			t.Errorf("tx_hash %s found %v, want %v", query, got, want)
		}
	}
}
