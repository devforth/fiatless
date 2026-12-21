package tronoutbound

import (
	"context"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/assets"
	tronaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/address"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	tronruntimeassets "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtimeassets"
	"github.com/devforth/fiatless/application/backend/internal/ledger"

	"github.com/google/uuid"
)

// Admitting a token moves the checkpoint to a new revision; a payout queued before it keeps its asset, so it is
// claimed, reserved and sent like any other.
func TestAPayoutQueuedBeforeATokenAdmissionIsStillPaid(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	node := &treasuryNode{trx: 0, tokens: plentySun}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) { f.cycle(t, worker, 1) })
	if got := f.text(t, withdrawalState, f.withdrawalID); !strings.HasPrefix(got, "queued - - attempts=0") ||
		!f.short(t, f.withdrawalID) {
		t.Fatalf("the payout before the admission is %q, want it waiting on the treasury", got)
	}

	raw := make([]byte, 21)
	raw[0] = 0x41
	for index := 1; index < len(raw); index++ {
		raw[index] = 0x44
	}
	contract, err := tronaddress.NewTronAddressFromBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	token, err := assets.NewTronTRC20(contract.String())
	if err != nil {
		t.Fatal(err)
	}
	var coinID uuid.UUID
	if err := f.db.Raw(`SELECT chain.native_coin_id FROM chains AS chain
		JOIN blockchains AS network ON network.chain_id = chain.id WHERE network.id = ?`,
		f.blockchainID).Row().Scan(&coinID); err != nil {
		t.Fatal(err)
	}
	admitted, err := provisioning.AdmitCanonicalAsset(context.Background(), f.db, provisioning.AdmitAsset{
		BlockchainID: f.blockchainID, Asset: token, AmountModel: ledger.AmountModelAtomicInteger,
		Decimals: 6, CoinID: coinID, Owner: "tron-admission-test",
	}, tronruntimeassets.Binding())
	if err != nil {
		t.Fatalf("admit a token: %v", err)
	}
	if admitted.Revision != 2 || admitted.Adoption.CheckpointsMoved != 1 {
		t.Fatalf("admission %+v did not move the checkpoint to revision 2", admitted)
	}

	node.trx = plentySun
	f.asRuntime(t, node, func(_ *Store, worker *Worker) { f.cycle(t, worker, 1) })
	if got := f.text(t, withdrawalState, f.withdrawalID); !strings.HasPrefix(got, "broadcast ") || node.sent != 1 {
		t.Fatalf("the payout queued before the admission is %q after %d sends, want broadcast after 1", got, node.sent)
	}
}
