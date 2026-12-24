package chains

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Two POST /wallets on one network at once, through the family's own manager: the second waits on the first's index
// reservation and takes the next index, so two customers are never answered one address.
func TestTwoRacingWalletCreationsNeverShareAnIndex(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	chain := composedEVMChain(t, db)
	modules := []Chain{chain.module}
	sources, err := CollectDepositAddressSources(modules)
	if err != nil {
		t.Fatal(err)
	}
	reserved, release := make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseOnce)
	var first sync.Once
	source := sources[chain.networkID]
	issue := source.Create
	source.Create = func(ctx context.Context, tx *gorm.DB, id uuid.UUID) (string, error) {
		address, err := issue(ctx, tx, id)
		winner := false
		first.Do(func() { winner = true })
		if winner {
			// The winner keeps its reservation uncommitted until the loser is parked on it.
			close(reserved)
			<-release
		}
		return address, err
	}
	sources[chain.networkID] = source
	capabilities, err := CollectPublicAssetCapabilities(modules)
	if err != nil {
		t.Fatal(err)
	}
	store, err := repositories.NewExternalAPIStore(repositories.NewRepositories(db).Blockchain,
		EnabledBlockchainIDs(modules), sources, capabilities)
	if err != nil {
		t.Fatal(err)
	}

	type answer struct {
		response repositories.StoredCommandResponse
		err      error
	}
	answers := make(chan answer, 2)
	create := func(label string) {
		response, err := store.CreateDepositWallet(context.Background(), repositories.CreateDepositWalletParams{
			NetworkID: chain.networkID, ExternalID: label, RequestedBy: "race-test"})
		answers <- answer{response, err}
	}
	go create("race-winner-" + uuid.NewString())
	select {
	case <-reserved:
	case got := <-answers:
		t.Fatalf("the first creation ended before it reserved an index: %+v, %v", got.response, got.err)
	case <-time.After(10 * time.Second):
		t.Fatal("the first creation never reserved an index")
	}
	go create("race-loser-" + uuid.NewString())
	// Parked on the lock of the seed's deposit counter, which every network on the seed shares.
	awaitBlockedInsert(t, db, "fiatless:deposit_index")
	releaseOnce()

	addresses := map[string]bool{}
	for range 2 {
		got := <-answers
		var body struct {
			Address string `json:"address"`
		}
		if got.err != nil || got.response.StatusCode != 201 || json.Unmarshal(got.response.Body, &body) != nil {
			t.Fatalf("a racing creation = %+v, %v; want both answered 201", got.response, got.err)
		}
		addresses[body.Address] = true
	}
	// Each at its own wallets row's address, on the same network: the one the scanner tracks and the seed signs for.
	var indexes []int64
	if err := db.Raw(`
		SELECT wallet.derivation_index FROM deposit_wallets AS deposit
		  JOIN wallets AS wallet ON wallet.id = deposit.wallet_id AND wallet.address = deposit.address
		  JOIN wallet_meta AS meta ON meta.id = wallet.meta_id AND meta.blockchain_id = deposit.blockchain_id
		 WHERE deposit.blockchain_id = ? ORDER BY 1`, chain.networkID).Scan(&indexes).Error; err != nil {
		t.Fatal(err)
	}
	if len(addresses) != 2 || len(indexes) != 2 || indexes[0] == indexes[1] {
		t.Fatalf("two customers were answered %d address(es) at indexes %v, want two at distinct indexes",
			len(addresses), indexes)
	}
}
