package chains

import (
	"context"
	"encoding/json"
	"math/big"
	"slices"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/repositories"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A fake node that starts with no money of ours: what an address holds is what the blocks it included moved there.
type acceptanceNode interface {
	// Closes a block over everything sent since the last one.
	mine()
	// What address holds at the node's head, atomic; token "" is the native coin.
	balance(address, token string) *big.Int
}

// A composed chain, run by its own schedule on such a node, as the role the binary connects with.
type sweepAcceptance struct {
	db      *gorm.DB
	node    acceptanceNode
	chain   TaskProvider
	store   *repositories.SQLExternalAPIStore
	network uuid.UUID
	// The native coin an operator sent the treasury, atomic: the ledger holds it only once it is Counted.
	uncounted int64
}

// The schedule a deposit passes through: the scanner, the confirmations, the wallets' freshness, every money lane and
// the planner. Custody, reconciliation and retention run beside it.
func (a *sweepAcceptance) round(t *testing.T) {
	t.Helper()
	a.node.mine()
	for _, task := range a.chain.Tasks() {
		if !slices.ContainsFunc([]string{"-live-", "-confirmation-", "-history-", "-withdrawal-", "-sweep-planner"},
			func(part string) bool { return strings.Contains(task.Name, part) }) {
			continue
		}
		if err := task.Do(context.Background()); err != nil {
			t.Fatalf("%s: %v", task.Name, err)
		}
	}
}

// Rounds until the network's sweeps and gas top-ups read want, one kind:status per row in the order they were queued.
func (a *sweepAcceptance) until(t *testing.T, want ...string) {
	t.Helper()
	var rows []string
	for range 30 {
		a.round(t)
		if rows = a.moves(t); slices.Equal(rows, want) {
			return
		}
	}
	var waits []string
	if err := a.db.Raw(`SELECT kind || ' ' || status || ' ' || COALESCE(failure_code, last_error, '-')
		FROM withdrawals WHERE blockchain_id = ? ORDER BY created_at`, a.network).Scan(&waits).Error; err != nil {
		t.Fatal(err)
	}
	t.Fatalf("after 30 blocks the network's moves are %v (%v), want %v", rows, waits, want)
}

// What address holds on the chain, atomic.
func (a *sweepAcceptance) requireHeld(t *testing.T, address, token string, want int64) {
	t.Helper()
	if held := a.node.balance(address, token); held.Cmp(big.NewInt(want)) != 0 {
		t.Fatalf("%s holds %s (token %q) on the chain, want %d", address, held, token, want)
	}
}

// The network's moves posted want, each line once, and the ledger counts what the chain holds; more blocks change none
// of it and queue no other move.
func (a *sweepAcceptance) requireSettled(t *testing.T, names map[string]string, want ...string) {
	t.Helper()
	before := a.moves(t)
	for range 4 {
		if posted, moves := a.posted(t, names), a.moves(t); !slices.Equal(posted, want) || !slices.Equal(moves, before) {
			t.Fatalf("the moves %v posted %q, want %v and %q, each once", moves, posted, before, want)
		}
		a.requireLedgerIsTheChain(t)
		a.round(t)
	}
}

func (a *sweepAcceptance) moves(t *testing.T) []string {
	t.Helper()
	var rows []string
	if err := a.db.Raw(`SELECT kind || ':' || status FROM withdrawals WHERE blockchain_id = ?
		ORDER BY created_at, after_withdrawal_id NULLS FIRST`, a.network).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

// A customer's address through POST /wallets' own store, for the assets listed or, with none, for every asset.
func (a *sweepAcceptance) address(t *testing.T, assets ...uuid.UUID) string {
	t.Helper()
	label := "sweep-acceptance-" + uuid.NewString()
	created, err := a.store.CreateDepositWallet(context.Background(), admissionClaim(label),
		repositories.CreateDepositWalletParams{NetworkID: a.network, ExternalID: label, AssetIDs: assets,
			AllAssets: len(assets) == 0, RequestedBy: "sweep-acceptance"})
	var wallet struct {
		Address string `json:"address"`
	}
	if err == nil {
		err = json.Unmarshal(created.Body, &wallet)
	}
	if err != nil || wallet.Address == "" {
		t.Fatalf("create the customer's address: %q %v", wallet.Address, err)
	}
	return wallet.Address
}

// Every posting of the transactions that carried the network's moves, "<kind> <address> <asset> <amount>" each, so one
// posted twice shows twice. names stands in for the addresses.
func (a *sweepAcceptance) posted(t *testing.T, names map[string]string) []string {
	t.Helper()
	var lines []string
	if err := a.db.Raw(`
		SELECT move.kind || ' ' || effect.address || ' ' || asset.asset_key || ' ' ||
		       trim_scale(CASE posting.direction WHEN 'debit' THEN -posting.amount ELSE posting.amount END)::text
		  FROM withdrawals AS move
		  JOIN chain_transactions AS landed ON landed.blockchain_id = move.blockchain_id AND landed.tx_hash = move.tx_hash
		  JOIN chain_events AS event ON event.chain_transaction_id = landed.id
		  JOIN chain_effects AS effect ON effect.event_id = event.id
		  JOIN ledger_postings AS posting ON posting.chain_effect_id = effect.id
		  JOIN chain_assets AS asset ON asset.id = posting.chain_asset_id
		 WHERE move.blockchain_id = ?`, a.network).Scan(&lines).Error; err != nil {
		t.Fatal(err)
	}
	for address, name := range names {
		for index := range lines {
			lines[index] = strings.Replace(lines[index], address, name, 1)
		}
	}
	slices.Sort(lines)
	return lines
}

// What the ledger counts of each asset is what the node shows at the install's own addresses, to the last unit.
func (a *sweepAcceptance) requireLedgerIsTheChain(t *testing.T) {
	t.Helper()
	var assets []struct{ AssetKey, Token, Posted string }
	if err := a.db.Raw(`
		SELECT asset.asset_key, COALESCE(asset.identity ->> 'contract_address', asset.identity ->> 'mint', '') AS token,
		       trim_scale(power(10::numeric, asset.decimals) *
		           sum(CASE posting.direction WHEN 'debit' THEN -posting.amount ELSE posting.amount END))::text AS posted
		  FROM ledger_postings AS posting
		  JOIN chain_assets AS asset ON asset.id = posting.chain_asset_id
		 WHERE posting.blockchain_id = ? GROUP BY asset.id`, a.network).Scan(&assets).Error; err != nil {
		t.Fatal(err)
	}
	if len(assets) == 0 {
		t.Fatal("the ledger holds no asset: the deposit was never credited")
	}
	var own []string
	if err := a.db.Raw(`SELECT wallet.address FROM wallets AS wallet JOIN wallet_meta AS meta ON meta.id = wallet.meta_id
		WHERE meta.blockchain_id = ?`, a.network).Scan(&own).Error; err != nil {
		t.Fatal(err)
	}
	for _, asset := range assets {
		held := new(big.Int)
		if asset.Token == "" {
			held.SetInt64(-a.uncounted)
		}
		for _, address := range own {
			held.Add(held, a.node.balance(address, asset.Token))
		}
		if held.String() != asset.Posted {
			t.Errorf("the ledger counts %s of %s, the node shows %s at the install's addresses", asset.Posted,
				asset.AssetKey, held)
		}
	}
}
