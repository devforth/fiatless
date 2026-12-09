package repositories_test

import (
	"context"
	"errors"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

func requireFieldError(t *testing.T, what string, err error, field string, class error) {
	t.Helper()
	var named *repositories.FieldError
	if !errors.As(err, &named) || named.Field != field || named.Message == "" || !errors.Is(err, class) {
		t.Fatalf("%s = %v, want a FieldError naming %s, of class %v", what, err, field, class)
	}
}

// A filter naming nothing is the caller's mistake: refused with the field named, never read as an empty page.
func TestAnUnknownFilterIsRefusedNamingItsField(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	store := repositoriestest.NewExternalStore(t, db, fixture.NetworkID)
	ctx := context.Background()
	unknown := uuid.New()

	for field, query := range map[string]repositories.TransactionListQuery{
		"wallet_id": {WalletID: &unknown, Limit: 10},
		"network":   {NetworkID: &unknown, Limit: 10},
		"asset":     {AssetID: &unknown, Limit: 10},
	} {
		_, err := store.ListTransactions(ctx, query)
		requireFieldError(t, "an unknown "+field, err, field, repositories.ErrExternalAPIInvalid)
	}
	for _, known := range []repositories.TransactionListQuery{
		{NetworkID: &fixture.NetworkID, Limit: 10}, {AssetID: &fixture.AssetID, Limit: 10},
	} {
		if records, err := store.ListTransactions(ctx, known); err != nil || len(records) != 0 {
			t.Fatalf("a known filter = %v, %v; want an empty page", records, err)
		}
	}
	_, err := store.GetLedgerBalances(ctx, unknown)
	requireFieldError(t, "balances of an unknown network", err, "network", repositories.ErrExternalAPIInvalid)

	// Every other list's id filter answers alike; a known id still reads its page.
	endpoint := uuid.New()
	testutil.MustExec(t, db, `INSERT INTO webhook_endpoints (id, url)
		VALUES (?, 'https://hooks.example.com/conventions')`, endpoint)
	for _, network := range []*uuid.UUID{&unknown, &fixture.NetworkID} {
		_, assetsErr := store.ListAssets(ctx, repositories.AssetListQuery{NetworkID: network, Limit: 10})
		_, walletsErr := store.ListDepositWallets(ctx, repositories.DepositWalletListQuery{NetworkID: network, Limit: 10})
		if *network == unknown {
			requireFieldError(t, "assets of an unknown network", assetsErr, "network", repositories.ErrExternalAPIInvalid)
			requireFieldError(t, "wallets of an unknown network", walletsErr, "network", repositories.ErrExternalAPIInvalid)
		} else if assetsErr != nil || walletsErr != nil {
			t.Fatalf("a known network = %v, %v", assetsErr, walletsErr)
		}
	}
	_, err = store.ListWebhookDeliveries(ctx, repositories.WebhookDeliveryListQuery{EndpointID: &unknown, Limit: 10})
	requireFieldError(t, "deliveries of an unknown endpoint", err, "endpoint_id", repositories.ErrExternalAPIInvalid)
	deliveries, err := store.ListWebhookDeliveries(ctx, repositories.WebhookDeliveryListQuery{EndpointID: &endpoint, Limit: 10})
	if err != nil || len(deliveries) != 0 {
		t.Fatalf("a known endpoint = %v, %v; want an empty page", deliveries, err)
	}
}

// The create calls name what they could not use: the network a wallet asks for, the asset a payout pays.
func TestACreateNamesTheReferenceItCannotUse(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	store := repositoriestest.NewExternalStore(t, db, fixture.NetworkID)
	ctx := context.Background()

	_, err := store.CreateDepositWallet(ctx, repositoriestest.ExternalClaim("unknown-network-"+uuid.NewString()),
		repositories.CreateDepositWalletParams{NetworkID: uuid.New(), ExternalID: "order-1",
			AssetIDs: []uuid.UUID{fixture.AssetID}, RequestedBy: "conventions-test"})
	requireFieldError(t, "a wallet on an unknown network", err, "network", repositories.ErrExternalAPINotFound)

	_, err = store.CreateDepositWallet(ctx, repositoriestest.ExternalClaim("unknown-asset-"+uuid.NewString()),
		repositories.CreateDepositWalletParams{NetworkID: fixture.NetworkID, ExternalID: "order-2",
			AssetIDs: []uuid.UUID{uuid.New()}, RequestedBy: "conventions-test"})
	requireFieldError(t, "a wallet for an unknown asset", err, "assets", repositories.ErrAssetUnavailable)

	_, err = store.GetWithdrawalDestinationDescriptor(ctx, uuid.New())
	requireFieldError(t, "a payout of an unknown asset", err, "asset", repositories.ErrAssetUnavailable)
	if errors.Is(err, repositories.ErrExternalAPINotFound) {
		t.Fatalf("a payout of an unknown asset still reads as a missing resource: %v", err)
	}
}

// No value is null, never an empty string.
func TestAnEmptyExplorerOrLogoIsNull(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	seedCountHead(t, db, fixture.NetworkID, 6)
	store := repositoriestest.NewExternalStore(t, db, fixture.NetworkID)
	ctx := context.Background()
	read := func() (*string, *string) {
		t.Helper()
		networks, err := store.ListNetworks(ctx, repositories.NetworkListQuery{Limit: 10})
		if err != nil || len(networks) != 1 {
			t.Fatalf("networks = %v, %v", networks, err)
		}
		assets, err := store.ListAssets(ctx, repositories.AssetListQuery{Limit: 10})
		if err != nil || len(assets) != 1 {
			t.Fatalf("assets = %v, %v", assets, err)
		}
		return networks[0].ExplorerURL, assets[0].LogoURL
	}
	for _, empty := range []any{"", nil} {
		testutil.MustExec(t, db, `UPDATE blockchains SET explorer_url = ? WHERE id = ?`, empty, fixture.NetworkID)
		testutil.MustExec(t, db, `UPDATE coins SET logo_url = ? WHERE id = ?`, empty, fixture.CoinID)
		if explorer, logo := read(); explorer != nil || logo != nil {
			t.Fatalf("%#v reads as explorer %v, logo %v; want null for none", empty, explorer, logo)
		}
	}
	testutil.MustExec(t, db, `UPDATE blockchains SET explorer_url = 'https://explorer.test/tx/{{tx_id}}' WHERE id = ?`,
		fixture.NetworkID)
	testutil.MustExec(t, db, `UPDATE coins SET logo_url = '/static/btc.svg' WHERE id = ?`, fixture.CoinID)
	if explorer, logo := read(); explorer == nil || *explorer != "https://explorer.test/tx/{{tx_id}}" ||
		logo == nil || *logo != "/static/btc.svg" {
		t.Fatalf("set values read as %v, %v", explorer, logo)
	}
}
