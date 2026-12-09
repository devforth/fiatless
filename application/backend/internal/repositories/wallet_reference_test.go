package repositories_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

// WALLETS-2: the network and external_id replay a create at any age and without a key, as the address is now; other
// assets, or every asset against a list, are refused naming the address. An asset an operator accepted later is not
// part of the request.
func TestAWalletsNetworkAndReferenceReplayItsCreate(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "ethereum", durablePtr(18), ledger.AmountModelAtomicInteger)
	store := repositoriestest.NewExternalStore(t, db, fixture.NetworkID)
	ctx := context.Background()
	create := func(external string, all bool, assets ...uuid.UUID) (repositories.StoredCommandResponse, error) {
		return store.CreateDepositWallet(ctx, repositories.IdempotencyClaim{}, repositories.CreateDepositWalletParams{
			NetworkID: fixture.NetworkID, ExternalID: external, AssetIDs: assets, AllAssets: all, RequestedBy: "key"})
	}
	assetsOf := func(response repositories.StoredCommandResponse) []string {
		var body struct{ Assets []string }
		if err := json.Unmarshal(response.Body, &body); err != nil {
			t.Fatal(err)
		}
		return body.Assets
	}

	first, err := create("listed", false, fixture.AssetID)
	if err != nil || first.StatusCode != 201 || first.Replayed {
		t.Fatalf("create = %+v, %v", first, err)
	}
	listed := assetsOf(first)
	again, err := create("listed", false, fixture.AssetID)
	if err != nil || again.StatusCode != 200 || !again.Replayed || again.ResourceID != first.ResourceID ||
		!slices.Equal(assetsOf(again), listed) {
		t.Fatalf("a repeat = %+v, %v; want the address with 200", again, err)
	}
	for name, call := range map[string]func() (repositories.StoredCommandResponse, error){
		"every asset": func() (repositories.StoredCommandResponse, error) { return create("listed", true) },
	} {
		if _, err := call(); !errors.Is(err, repositories.ErrExternalAPIConflict) {
			t.Errorf("%s against a list: %v, want a conflict", name, err)
		}
	}

	all, err := create("all", true)
	if err != nil || all.StatusCode != 201 || len(assetsOf(all)) == 0 {
		t.Fatalf("an all-assets create = %+v, %v; want the network's deposit assets", all, err)
	}
	if _, err := create("all", false, fixture.AssetID); !errors.Is(err, repositories.ErrExternalAPIConflict) {
		t.Errorf("a list against every asset: %v, want a conflict", err)
	}
	if again, err := create("all", true); err != nil || again.StatusCode != 200 || again.ResourceID != all.ResourceID {
		t.Fatalf("an all-assets repeat = %+v, %v", again, err)
	}

	// A token the network starts taking later: the all-assets address accepts it at once (a mode, not a snapshot).
	token, coin := uuid.New(), uuid.New()
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, 'later-token', 'Later', 'LTR')`, coin)
	testutil.MustExec(t, db, `INSERT INTO chain_assets (id, blockchain_id, coin_id, asset_key, standard, amount_model,
		decimals, identity, registered_revision, state, deposit_enabled, withdraw_enabled, verified_position)
		VALUES (?, ?, ?, 'evm:erc20:0x1212121212121212121212121212121212121212', 'evm_erc20', 'atomic_integer', 6,
		'{"contract_address": "0x1212121212121212121212121212121212121212"}', 1, 'active', true, true, 0)`,
		token, fixture.NetworkID, coin)
	if later, err := create("all", true); err != nil || !slices.Contains(assetsOf(later), "later-token") {
		t.Fatalf("the all-assets address after a token was turned on = %+v, %v; want it listed", later, err)
	}
	if again, err := create("listed", false, fixture.AssetID); err != nil || slices.Contains(assetsOf(again), "later-token") {
		t.Fatalf("a listed address = %+v, %v; want the later token not listed", again, err)
	}
	// GET /balances lists every asset an address accepts, the all-assets one's included.
	balances, err := store.GetLedgerBalances(ctx, fixture.NetworkID)
	if err != nil || !slices.ContainsFunc(balances, func(row repositories.ExternalLedgerBalanceRecord) bool {
		return row.ChainAssetID == token && row.Asset == "later-token" && row.Network == "ethereum"
	}) {
		t.Fatalf("balances = %+v, %v; want the later token, which the all-assets address accepts", balances, err)
	}

	// An operator accepts the token at the listed address: the address lists it, and the first request still replays.
	testutil.MustExec(t, db, `INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id,
		chain_asset_id, created_at) VALUES (?, ?, ?, clock_timestamp())`,
		first.ResourceID, fixture.NetworkID, token)
	accepted, err := create("listed", false, fixture.AssetID)
	if err != nil || accepted.StatusCode != 200 || !slices.Contains(assetsOf(accepted), "later-token") ||
		len(assetsOf(accepted)) != len(listed)+1 {
		t.Fatalf("a repeat after an acceptance = %+v, %v; want 200 listing the accepted asset too", accepted, err)
	}
}

// A create of the reference racing one still in flight, without a key, answers the winner's address once it commits:
// the unique (network, external_id) refusal is retried as a replay.
func TestACreateThatLostAReferenceRaceAnswersTheWinnersAddress(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	ctx := context.Background()
	params := repositories.CreateDepositWalletParams{NetworkID: fixture.NetworkID, ExternalID: "order-race",
		AssetIDs: []uuid.UUID{fixture.AssetID}, RequestedBy: "key"}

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
