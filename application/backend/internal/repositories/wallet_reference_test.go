package repositories_test

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

// The network and external_id replay a create at any age and without a key, as the address is now: it accepts every
// active asset of its network, one enabled later and one with deposits off too, and the balances list each.
func TestAWalletsNetworkAndReferenceReplayItsCreate(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "ethereum", new(18), ledger.AmountModelAtomicInteger)
	store := repositoriestest.NewExternalStore(t, db, fixture.NetworkID)
	ctx := context.Background()
	create := func() (repositories.StoredCommandResponse, []string) {
		t.Helper()
		response, err := store.CreateDepositWallet(ctx, repositories.IdempotencyClaim{}, repositories.CreateDepositWalletParams{
			NetworkID: fixture.NetworkID, ExternalID: "customer-1", RequestedBy: "key"})
		if err != nil {
			t.Fatal(err)
		}
		var body struct{ Assets []string }
		if err := json.Unmarshal(response.Body, &body); err != nil {
			t.Fatal(err)
		}
		return response, body.Assets
	}

	first, accepted := create()
	if first.StatusCode != 201 || first.Replayed || len(accepted) != 1 {
		t.Fatalf("create = %+v accepting %v, want 201 and the network's coin", first, accepted)
	}
	again, repeated := create()
	if again.StatusCode != 200 || !again.Replayed || again.ResourceID != first.ResourceID || !slices.Equal(repeated, accepted) {
		t.Fatalf("a repeat = %+v accepting %v; want the address with 200", again, repeated)
	}

	token, coin := uuid.New(), uuid.New()
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, 'later-token', 'Later', 'LTR')`, coin)
	testutil.MustExec(t, db, `INSERT INTO chain_assets (id, blockchain_id, coin_id, asset_key, standard, amount_model,
		decimals, identity, registered_revision, state, deposit_enabled, withdraw_enabled, verified_position)
		VALUES (?, ?, ?, 'evm:erc20:0x1212121212121212121212121212121212121212', 'evm_erc20', 'atomic_integer', 6,
		'{"contract_address": "0x1212121212121212121212121212121212121212"}', 1, 'active', false, true, 0)`,
		token, fixture.NetworkID, coin)
	if later, assets := create(); later.ResourceID != first.ResourceID || !slices.Contains(assets, "later-token") {
		t.Fatalf("the address after a token was enabled = %+v accepting %v; want it listed", later, assets)
	}
	balances, err := store.GetLedgerBalances(ctx, fixture.NetworkID)
	if err != nil || !slices.ContainsFunc(balances, func(row repositories.ExternalLedgerBalanceRecord) bool {
		return row.ChainAssetID == token && row.Asset == "later-token" && row.Network == "ethereum"
	}) {
		t.Fatalf("balances = %+v, %v; want the later token, which the address accepts", balances, err)
	}
}

// A create of the reference racing one still in flight, without a key, answers the winner's address once it commits:
// the unique (network, external_id) refusal is retried as a replay.
func TestACreateThatLostAReferenceRaceAnswersTheWinnersAddress(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "bitcoin", new(8), ledger.AmountModelAtomicInteger)
	ctx := context.Background()
	params := repositories.CreateDepositWalletParams{NetworkID: fixture.NetworkID, ExternalID: "order-race",
		RequestedBy: "key"}

	holder := db.Begin()
	t.Cleanup(func() { holder.Rollback() })
	first, err := repositoriestest.NewExternalStore(t, holder, fixture.NetworkID).CreateDepositWallet(ctx, repositories.IdempotencyClaim{}, params)
	if err != nil {
		t.Fatalf("the held create: %v", err)
	}
	store := repositoriestest.NewExternalStore(t, db, fixture.NetworkID)
	lost := make(chan error, 1)
	var loser repositories.StoredCommandResponse
	go func() {
		var err error
		loser, err = store.CreateDepositWallet(ctx, repositories.IdempotencyClaim{}, params)
		lost <- err
	}()
	for waits := 0; countRows(t, db, `SELECT count(*) FROM pg_locks AS lock JOIN pg_stat_activity AS session
	                                    ON session.pid = lock.pid
	                                   WHERE NOT lock.granted AND session.datname = current_database()`) == 0; waits++ {
		if waits == 1000 {
			t.Fatal("the losing create never waited behind the held one")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := holder.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-lost; err != nil || loser.StatusCode != 200 || !loser.Replayed || loser.ResourceID != first.ResourceID {
		t.Fatalf("the losing create = %+v, %v; want the winner's address", loser, err)
	}
	if wallets := countRows(t, db, `SELECT count(*) FROM deposit_wallets WHERE external_id = 'order-race'`); wallets != 1 {
		t.Fatalf("%d addresses, want one", wallets)
	}
}
