package evmsweep

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/scan"
	"fiatless/internal/chainsync/tron"
	"fiatless/internal/confirmationworker"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A Tron scanner back from downtime reaches each sweep leg already past the count, and the confirmation worker
// confirms it on its first visit, before the lane's link task. Each leg's transaction.confirmed still says the
// install's funds moved nothing, and says what getTransaction does once the lane has linked and settled it.
func TestTronLegsACatchingUpScannerConfirmsOnItsFirstVisitCarryTheirLinkedAmounts(t *testing.T) {
	t.Parallel()
	c := newCatchingUpTron(t)
	gasHash := c.broadcastNext(t, "gas_top_up")
	c.confirmOnFirstVisit(t, c.topUp(gasHash))
	c.requireConfirmedOnce(t, gasHash, c.nativeAsset)
	if result := c.settle(t); !result.Settled || result.ItemSettled || result.Failed {
		t.Fatalf("the top-up settled as %+v, want settled with the item still open", result)
	}

	deposit, contract := c.deposit.Address(), trc20SweepFixtureContract
	c.node.trx[deposit] = big.NewInt(trc20FixtureTokenCeilingSun)
	tokenHash := c.broadcastNext(t, "token_transfer")
	c.confirmOnFirstVisit(t, tron.Observation{
		TxHash: tokenHash, ContractType: tron.ContractTypeTriggerSmart, From: deposit, To: &contract,
		ValueSun: "0", FeeSun: fmt.Sprint(trc20FixtureTokenCeilingSun), Succeeded: true,
		Logs: []tron.LogObservation{{ContractAddress: contract, Data: fmt.Sprintf("0x%064x", 100_000_000),
			Topics: []string{tron.TRC20TransferTopic, tronKeyTopic(c.deposit), tronKeyTopic(c.treasury)}}},
	})
	c.requireConfirmedOnce(t, tokenHash, c.tokenAsset)
	if result := c.settle(t); !result.Settled || !result.ItemSettled || result.Failed {
		t.Fatalf("the token leg settled as %+v, want the item settled", result)
	}
	store, err := repositories.NewSQLExternalAPIStore(c.db, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, hash := range []string{gasHash, tokenHash} {
		reported, err := store.GetTransaction(context.Background(), c.transactionID(t, hash))
		if err != nil {
			t.Fatalf("getTransaction: %v", err)
		}
		amounts := []map[string]string{}
		for _, amount := range reported.Amounts {
			amounts = append(amounts, map[string]string{
				"asset_id": amount.ChainAssetID.String(), "amount": amount.Amount.String()})
		}
		if events := c.confirmedEvents(t, hash); len(events) != 1 || !reflect.DeepEqual(events[0], amounts) {
			t.Fatalf("leg %s: transaction.confirmed amounts %v after the lane settled it, getTransaction %v",
				hash, events, amounts)
		}
	}
}

// A top-up whose send the node answered ambiguously lands and confirms before its lane adopts it, so no link can be
// made then: the confirmation does not wait on it, and the lane's own link task, the backstop, posts its legs once.
func TestATronLegItsLaneHasNotAdoptedConfirmsAndItsLaneLinksItAfter(t *testing.T) {
	t.Parallel()
	c := newCatchingUpTron(t)
	c.broadcaster.accepted, c.broadcaster.code = false, "DUP_TRANSACTION_ERROR"
	gasHash := sendAmbiguously(t, c.consolidationCore, c.worker.ProcessNext)
	c.confirmOnFirstVisit(t, c.topUp(gasHash))
	if links := c.scalar(t, `SELECT count(*) FROM evm_sweep_transaction_links WHERE tx_hash = ?`, gasHash); links != 0 {
		t.Fatalf("%d links to a leg awaiting adoption, want its lane to make it", links)
	}

	if moved, err := movedBy(c.worker.AdoptLanded); err != nil || !moved {
		t.Fatalf("adopt the landed top-up (moved %t): %v", moved, err)
	}
	if result := c.settle(t); !result.Linked {
		t.Fatalf("the backstop's settlement = %+v, want it to link the top-up", result)
	}
	c.drainConfirmations(t)
	if result := c.settle(t); !result.Settled {
		t.Fatalf("the top-up settled as %+v", result)
	}
	for _, leg := range []struct{ address, amount string }{
		{c.treasury.Address(), "-0.40042"}, {c.deposit.Address(), "0.40042"}, {c.treasury.Address(), "-0.1"},
	} {
		if got := c.scalar(t, `
			SELECT count(*) FROM project_asset_postings AS posting
			  JOIN chain_effects AS effect ON effect.id = posting.chain_effect_id
			  JOIN chain_events AS event ON event.id = effect.event_id
			  JOIN chain_transactions AS transaction ON transaction.id = event.chain_transaction_id
			 WHERE transaction.tx_hash = ? AND effect.address = ? AND effect.amount = ?::numeric`,
			gasHash, leg.address, leg.amount); got != 1 {
			t.Fatalf("the top-up's %s at %s posted %d times, want once", leg.amount, leg.address, got)
		}
	}
}

// The TRC-20 fixture, its token listed, behind the production Tron scanner and a count of three.
type catchingUpTron struct {
	*tronTRC20SweepFixture
	chain   *tronChain
	scanner *scan.Scanner[tron.Observation]
}

func newCatchingUpTron(t *testing.T) *catchingUpTron {
	t.Helper()
	f := newTronTRC20SweepFixture(t)
	deepenCountPolicy(t, f.db, f.blockchainID, 3)
	// Listed as an admission lists it: the scanner writes only the revision's assets.
	testutil.WithTriggersDisabled(t, f.db, "asset_allowlist_revisions", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			UPDATE asset_allowlist_revisions
			   SET manifest = manifest || jsonb_build_array(jsonb_build_object('asset_id', ?::text)),
			       asset_count = asset_count + 1
			 WHERE blockchain_id = ? AND revision = 1`, f.tokenAsset, f.blockchainID)
	})
	chain := &tronChain{blocks: map[uint64]scan.BlockEnvelope[tron.Observation]{}, head: 1}
	chain.blocks[1] = scan.BlockEnvelope[tron.Observation]{
		Position: 1, Hash: f.text(t, `SELECT block_hash FROM chain_blocks WHERE id = ?`, f.blockID),
		ParentHash: f.seed.blockHash(t, "cd"), BlockTime: time.Now().UTC(),
	}
	projector, err := confirmationworker.NewProcessor(f.db, "tron-confirmations")
	if err != nil {
		t.Fatal(err)
	}
	c := &catchingUpTron{tronTRC20SweepFixture: f, chain: chain, scanner: tronCanonicalScanner(t, f, chain, projector)}
	for range 3 {
		chain.mine(t, "aa")
	}
	scanAll(t, c.scanner)
	f.reserve(t)
	return c
}

// The scanner is away while the leg lands and the chain moves past the count; back, it catches up in one go and the
// confirmation worker, as the runtime role, confirms the leg on its first visit.
func (c *catchingUpTron) confirmOnFirstVisit(t *testing.T, leg tron.Observation) {
	t.Helper()
	c.chain.mine(t, "aa", leg)
	for range 3 {
		c.chain.mine(t, "aa")
	}
	scanAll(t, c.scanner)
	testutil.WithPostgresRole(t, c.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		processor, err := confirmationworker.NewProcessor(runtime, "tron-runtime-confirmations")
		if err != nil {
			t.Fatal(err)
		}
		for {
			err := processor.ProcessNext(context.Background(), c.blockchainID, tron.Stream)
			if errors.Is(err, confirmationworker.ErrNoTransaction) {
				return
			}
			if err != nil {
				t.Fatalf("confirm: %v", err)
			}
		}
	})
	if state := c.text(t, `SELECT state FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`,
		c.blockchainID, leg.TxHash); state != "confirmed" {
		t.Fatalf("premise: the leg %s is %s, want confirmed on the first visit", leg.TxHash, state)
	}
}

// The treasury's gas top-up of the token leg's ceiling, as the node carries it.
func (c *catchingUpTron) topUp(hash string) tron.Observation {
	deposit := c.deposit.Address()
	return tron.Observation{
		TxHash: hash, ContractType: tron.ContractTypeTransfer, From: c.treasury.Address(), To: &deposit,
		ValueSun: fmt.Sprint(trc20FixtureTokenCeilingSun), FeeSun: "100000", Succeeded: true,
	}
}

func (c *catchingUpTron) transactionID(t *testing.T, hash string) uuid.UUID {
	t.Helper()
	return uuid.MustParse(c.text(t, `SELECT id::text FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`,
		c.blockchainID, hash))
}

// One transaction.confirmed, which says the install's funds moved nothing in asset.
func (c *catchingUpTron) requireConfirmedOnce(t *testing.T, hash string, asset uuid.UUID) {
	t.Helper()
	want := []map[string]string{{"asset_id": asset.String(), "amount": "0"}}
	if events := c.confirmedEvents(t, hash); len(events) != 1 || !reflect.DeepEqual(events[0], want) {
		t.Fatalf("leg %s: transaction.confirmed amounts %v, want one event carrying %v", hash, events, want)
	}
}

// Each transaction.confirmed's amounts, oldest first.
func (c *catchingUpTron) confirmedEvents(t *testing.T, hash string) [][]map[string]string {
	t.Helper()
	var payloads []string
	if err := c.db.Raw(`
		SELECT payload::text FROM outbox_events
		 WHERE aggregate_type = 'chain_transaction' AND aggregate_id = ? AND event_type = 'transaction.confirmed'
		 ORDER BY occurred_at, id`, c.transactionID(t, hash).String()).Scan(&payloads).Error; err != nil {
		t.Fatal(err)
	}
	events := make([][]map[string]string, 0, len(payloads))
	for _, payload := range payloads {
		var decoded struct {
			Amounts []map[string]string `json:"amounts"`
		}
		if err := json.Unmarshal([]byte(payload), &decoded); err != nil {
			t.Fatalf("decode transaction.confirmed %s: %v", payload, err)
		}
		events = append(events, decoded.Amounts)
	}
	return events
}

// The key's address as a TRC-20 Transfer topic.
func tronKeyTopic(key *tronSweepKey) string {
	return "0x" + strings.Repeat("0", 24) + strings.TrimPrefix(
		strings.ToLower(crypto.PubkeyToAddress(key.key.PublicKey).Hex()), "0x")
}
