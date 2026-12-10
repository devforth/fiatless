package repositories_test

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The start-over door and admitToken name a network with sqlfrag.NetworkName: every network listNetworks lists, mainnet,
// test network or one an operator added, carries that very name.
func TestTheNetworkListNamesEachNetworkAsTheDoorsDo(t *testing.T) {
	t.Parallel()
	db := seededCatalog(t)
	added := constants.DeriveBlockchainID("evm-80002")
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, 'evm-80002-native', 'POL', 'POL')`,
		constants.DeriveCoinID("evm-80002-native"))
	testutil.MustExec(t, db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, 'evm-80002', 'Polygon Amoy', 'AMOY', ?, true)`, constants.DeriveChainID("evm-80002"),
		constants.DeriveCoinID("evm-80002-native"))
	testutil.MustExec(t, db, `INSERT INTO blockchains (id, chain_id, name, symbol, network, meta)
		VALUES (?, ?, 'Polygon Amoy', 'AMOY', 'EVM', '{"environment": "testnet"}')`, added,
		constants.DeriveChainID("evm-80002"))
	var networks []uuid.UUID
	if err := db.Raw(`SELECT id FROM blockchains ORDER BY id`).Scan(&networks).Error; err != nil {
		t.Fatal(err)
	}
	for _, network := range networks {
		seedCountHead(t, db, network, 1)
	}
	store, err := repositories.NewSQLExternalAPIStore(db, networks, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	listed, err := store.ListNetworks(context.Background(), repositories.NetworkListQuery{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != len(networks) || len(listed) < 3 {
		t.Fatalf("listed %d of %d networks", len(listed), len(networks))
	}
	shapes := map[string]bool{}
	for _, network := range listed {
		var named, shape string
		if err := db.Raw(`SELECT `+sqlfrag.NetworkName("network")+`, COALESCE(network.network, '')
			  FROM blockchains AS network WHERE network.id = ?`, network.ID).Row().Scan(&named, &shape); err != nil {
			t.Fatal(err)
		}
		if named != network.Name {
			t.Fatalf("network %s: listNetworks says %q, the doors %q", network.ID, network.Name, named)
		}
		shapes[shape] = true
	}
	for _, shape := range []string{"MAINNET", "EVM", "SEPOLIA", "NILE"} {
		if !shapes[shape] {
			t.Fatalf("no listed network is %s: %v", shape, shapes)
		}
	}
}
