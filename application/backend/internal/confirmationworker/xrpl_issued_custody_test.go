package confirmationworker

import (
	"context"
	"testing"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/routes/publicapi"
	"fiatless/internal/xrploutbound"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// The treasury at ledger 999: 100 XRP, and 1000 USD on its line to the issuer.
type issuedTreasuryNode struct{}

func (issuedTreasuryNode) AccountState(context.Context, string) (xrploutbound.AccountState, error) {
	return xrploutbound.AccountState{Sequence: 7, ValidatedLedger: 999, BalanceDrops: 100_000_000, OwnerCount: 1}, nil
}

func (issuedTreasuryNode) NetworkReserve(context.Context) (xrploutbound.NetworkReserve, error) {
	return xrploutbound.NetworkReserve{BaseDrops: 1_000_000, IncrementDrops: 200_000}, nil
}

func (issuedTreasuryNode) TrustLine(context.Context, string, string, string) (xrploutbound.TrustLine, error) {
	return xrploutbound.TrustLine{Present: true, Balance: "1000", Limit: "1000000", ObservedLedger: 999}, nil
}

// The walk cannot prove the treasury's opening XRP, so no issued currency's gate opens by itself: the Count is the
// way in, and it needs the currency read into custody.
func TestAnIssuedCurrencyOnAnUnprovenXRPLTreasuryCanBeCounted(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, xrplTreasury)
	issuer := f.network.foreign
	usd := provisioning.DeriveCanonicalAssetID(f.blockchainID, "xrpl:USD:"+issuer)
	mustExec(t, f.db, `
		INSERT INTO xrpl_supported_issuers (blockchain_id, issuer_address, requires_authorization, approved_by, reason)
		VALUES (?, ?, false, 'treasury-funding-test', 'fixture')`, f.blockchainID, issuer)
	mustExec(t, f.db, `
		INSERT INTO chain_assets (
			id, blockchain_id, coin_id, asset_key, standard, amount_model, decimals, identity, registered_revision
		) VALUES (?, ?, ?, ?, 'xrpl_issued', 'xrpl_decimal', NULL,
		          jsonb_build_object('currency', 'USD', 'issuer', ?::text), 1)`,
		usd, f.blockchainID, f.coinID, "xrpl:USD:"+issuer, issuer)
	mustExec(t, f.db, `
		INSERT INTO chain_asset_states (
			chain_asset_id, blockchain_id, state, deposit_enabled, withdraw_enabled, allowlist_revision,
			verified_position, verification
		) VALUES (?, ?, 'active', true, true, 1, 0, '{"source": "test"}')`, usd, f.blockchainID)

	// XRP arrived before the oldest ledger the node returns; the walk found only the later 400 spent.
	f.record(t, treasuryTransaction{position: 30, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "-400"}, {address: f.network.foreign, amount: "400"},
	}})
	// The owner funds payouts: 1000 USD from outside.
	funding, _ := f.record(t, treasuryTransaction{position: 40, effects: []treasuryEffect{
		{address: f.network.foreign, amount: "-1000", asset: usd}, {address: f.network.treasury, amount: "1000", asset: usd},
	}})
	f.completeHistory(t, 1, f.assetID, usd)

	store, err := xrploutbound.NewStore(f.db)
	if err != nil {
		t.Fatal(err)
	}
	observer, err := xrploutbound.NewReserveObserver(store, issuedTreasuryNode{}, f.network.treasury,
		[]uuid.UUID{f.blockchainID})
	if err != nil {
		t.Fatal(err)
	}
	if err := observer.Refresh(t.Context()); err != nil {
		t.Fatalf("observer: %v", err)
	}
	for range 3 {
		f.drain(t)
	}
	f.requireReason(t, usd, "history_unproven")
	if _, gate := f.gate(t, usd); gate || len(f.posted(t, funding)) != 0 {
		t.Fatal("the unproven treasury's USD gate opened by itself; the fixture proves nothing")
	}

	count, err := f.countTreasury(t, usd, 999, "1000")
	if err != nil {
		t.Fatalf("the USD Count: %v", err)
	}
	if count.Gap != "1000" || count.TreasuryCustody != "1000" {
		t.Fatalf("count = %+v, want the 1000 USD read on chain credited", count)
	}
	if position, opened := f.gate(t, usd); !opened || position != 999 {
		t.Fatalf("USD gate = %d/%t, want opened at the reading's 999", position, opened)
	}
	if status := f.status(t, usd); !status.Counted {
		t.Fatalf("USD funding = %+v, want counted", status)
	}
	if got := f.balance(t, usd); !got.Equal(decimal.NewFromInt(1000)) {
		t.Fatalf("USD ledger = %s, want the 1000 the treasury holds", got)
	}
	f.drain(t)
	if got := f.posted(t, funding); len(got) != 0 {
		t.Fatalf("the funding the Count covered also posted: %q", got)
	}
	overview := overviewAsset(t, publicapi.NewTreasuryHandler(f.db, nil, PostingPaths()), usd)
	if overview.Custody == nil || overview.Custody.Treasury != "1000" || overview.Custody.Position != 999 {
		t.Fatalf("overview custody = %+v, want the treasury's 1000 USD at 999", overview.Custody)
	}
}
