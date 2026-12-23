package runtime_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	chainbitcoin "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin"
	bitcoinruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/routes/blockchains"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

// A signet network at the defaults (6 confirmations, depth 5) with one customer address, run as the runtime role.
type deepReorg struct {
	t       *testing.T
	owner   *gorm.DB
	db      *gorm.DB
	node    *fakeNode
	network bitcoinruntime.Network
	bundle  *bitcoinruntime.Bundle
	paidTo  string
}

func (r *deepReorg) compose(depth uint64) error {
	config := testConfig("deep-reorg")
	config.RequiredConfirmations, config.MaxReorgDepth = 6, depth
	bundle, err := bitcoinruntime.New(r.db, r.node, r.network, config)
	if err != nil {
		return err
	}
	r.bundle = bundle
	return bundle.Provision(context.Background())
}

func (r *deepReorg) mustCompose(depth uint64, when string) {
	r.t.Helper()
	if err := r.compose(depth); err != nil {
		r.t.Fatalf("a start at depth %d %s is refused: %v", depth, when, err)
	}
}

func (r *deepReorg) scan() error {
	return tasksByName(r.t, r.bundle, r.network.BlockchainID)["canonical-bitcoin-live"](context.Background())
}

func (r *deepReorg) run(runs int) {
	r.t.Helper()
	confirm := tasksByName(r.t, r.bundle, r.network.BlockchainID)["canonical-bitcoin-confirmation"]
	for range runs {
		if err := r.scan(); err != nil {
			r.t.Fatalf("live: %v\n%s", err, r.states())
		}
		if err := confirm(context.Background()); err != nil {
			r.t.Fatalf("confirmation: %v\n%s", err, r.states())
		}
	}
}

// Every payment by its number, with its count so far until it confirms, and the count it needs; then the checkpoint.
func (r *deepReorg) states() string {
	r.t.Helper()
	var state string
	if err := r.owner.Raw(`
		SELECT COALESCE(string_agg(ltrim(right(tx_hash, 2), '0') || ' ' || state || ' ' ||
		           CASE WHEN state <> 'confirmed' THEN current_confirmation_count || '/' ELSE '' END ||
		           required_confirmation_count, ', ' ORDER BY tx_hash), 'none') || ' | next ' ||
		       (SELECT next_position || ' halt ' || COALESCE(halt_reason, '-') FROM chain_sync_checkpoints WHERE stream = ?)
		  FROM chain_transactions`, chainbitcoin.Stream).Scan(&state).Error; err != nil {
		r.t.Fatal(err)
	}
	return state
}

func (r *deepReorg) requireStates(when, want string) {
	r.t.Helper()
	if got := r.states(); got != want {
		r.t.Fatalf("%s:\n got %s\nwant %s", when, got, want)
	}
}

// Payment n of n/10 BTC to the customer.
func (r *deepReorg) payment(n int) string {
	return fmt.Sprintf(`{"txid":%q,"vin":[{"txid":%q,"vout":0,"prevout":{"value":8.14115487,"scriptPubKey":{"address":%q}}}],
		"vout":[{"value":0.%d0000000,"n":0,"scriptPubKey":{"address":%q}}]}`,
		fmt.Sprintf("%064x", n), txHash(0x200+uint64(n)), spenderAddress, n, r.paidTo)
}

// The chain to the given height from block from on, each block of the given branch holding its payments.
func (r *deepReorg) mine(branch, from, to uint64, payments map[uint64]int) {
	for position := from; position <= to; position++ {
		body := strings.Replace(branchJSON(position, hashOf(r.node.blocks[position-1])),
			fmt.Sprintf("%064x", 0x2000+position), fmt.Sprintf("%064x", branch<<16+position), 1)
		if n, ok := payments[position]; ok {
			body = strings.TrimSuffix(body, "]}") + "," + r.payment(n) + "]}"
		}
		r.node.blocks[position] = body
	}
	r.node.head = to
}

func (r *deepReorg) raiseCount(count int64) {
	r.t.Helper()
	id := r.network.BlockchainID.String()
	request := httptest.NewRequest(http.MethodPost, "/api/v1/networks/"+id+"/confirmation-policy", strings.NewReader(
		testutil.ConsoleBoundBody(r.t, r.owner, "admin_console.confirmation_policy.configure", "blockchain", id,
			fmt.Sprintf(`{"required_confirmation_count":%d,"change_reason":"a deeper reorg"}`, count))))
	request.Header.Set("Content-Type", "application/json")
	request.SetPathValue("network_id", id)
	handler := blockchains.NewHandler(repositories.NewRepositories(r.db), nil, 0, config.ModeMainnet)
	if err := handler.SetConfirmationPolicy(httptest.NewRecorder(), testutil.AsAPIKey(r.t, request, "console")); err != nil {
		r.t.Fatalf("raise the count to %d: %v", count, err)
	}
}

func (r *deepReorg) clearHalt() {
	r.t.Helper()
	reason := "the replaced blocks were counted on an explorer"
	if _, err := ops.ClearHalt(context.Background(), r.db, ops.ClearHaltRequest{NetworkID: r.network.BlockchainID,
		Operator: "console", Reason: reason, ConsoleAuditEventID: testutil.ConsoleAuditEvent(
			r.t, r.owner, "admin_console.scanners.clear_halt", "blockchain", r.network.BlockchainID.String(),
			map[string]any{"reason": reason})}); err != nil {
		r.t.Fatalf("clear the halt: %v", err)
	}
}

// halted-scanner.md#reorg-past-depth, to the letter, with payments of ours in every state near the tip: the count raised
// in the console, the depth raised and the api recreated, the halt cleared. A later restart at that depth starts too.
func TestTheRunbookBringsBitcoinBackFromAReorgDeeperThanTheDepth(t *testing.T) {
	for _, tc := range []struct {
		count int64
		depth uint64
	}{
		{7, 6},
		{21, 20}, // past payments the reorg left alone, confirmed under 6
	} {
		t.Run(fmt.Sprintf("count %d depth %d", tc.count, tc.depth), func(t *testing.T) {
			t.Parallel()
			owner := testutil.NewPostgresDB(t)
			r := &deepReorg{t: t, owner: owner, db: testutil.RuntimeRoleDB(t, owner), node: newFakeNode()}
			r.network = bitcoinruntime.Network{BlockchainID: seedNetwork(t, owner),
				Reference: bitcoinruntime.SignetReference, TestBlocksWithoutProof: true}
			r.mine(1, 1, 2, nil)
			r.mustCompose(5, "at the defaults")
			customer := testutil.SeedDepositWallet(t, owner, r.network.BlockchainID, "customer",
				provisioning.DeriveCanonicalAssetID(r.network.BlockchainID, "native"))
			if err := owner.Raw(`SELECT address FROM deposit_wallets WHERE id = ?`, customer).
				Scan(&r.paidTo).Error; err != nil {
				t.Fatal(err)
			}
			testutil.MustExec(t, owner, `INSERT INTO webhook_endpoints (id, url)
					VALUES (gen_random_uuid(), 'https://merchant.example.com/deep-reorg')`)

			// Payment 9 was taken back by an ordinary reorg and never landed again.
			r.mine(1, 3, 4, map[uint64]int{4: 9})
			r.run(1)
			r.mine(2, 4, 13, nil)
			r.run(2)
			// 1 and 2 are in blocks that stay; 3 (confirmed), 4 and 5 are in the six that go.
			r.mine(2, 14, 20, map[uint64]int{14: 2, 15: 3, 16: 4, 17: 5})
			r.run(2)
			before := "2 confirmed 6, 3 confirmed 6, 4 confirming 5/6, 5 confirming 4/6, 9 reverted 0/6"
			r.requireStates("before the reorg", before+" | next 21 halt -")

			// 3 and 5 land again; 4 never does.
			r.mine(3, 15, 22, map[uint64]int{16: 3, 18: 5})
			if err := r.scan(); err == nil || !strings.Contains(err.Error(), "reorg_depth_exceeded") {
				t.Fatalf("a reorg of six blocks at depth 5 = %v, want the halt", err)
			}
			r.requireStates("halted", before+" | next 21 halt reorg_depth_exceeded")
			if err := r.compose(tc.depth); err == nil || !strings.Contains(err.Error(), "must be below the 6 confirmations") {
				t.Fatalf("the depth raised before the count = %v, want the refusal", err)
			}

			r.raiseCount(tc.count)
			r.requireStates("the count raised", fmt.Sprintf(
				"2 confirmed 6, 3 confirmed 6, 4 confirming 5/%[1]d, 5 confirming 4/%[1]d, 9 reverted 0/6"+
					" | next 21 halt reorg_depth_exceeded", tc.count))
			r.mustCompose(tc.depth, "over the halt")
			if err := r.scan(); !errors.Is(err, scan.ErrHalted) {
				t.Fatalf("the recreated api before the clear = %v, want the halt still", err)
			}
			r.clearHalt()
			r.mustCompose(tc.depth, "between the clear and the rewind")
			if err := r.scan(); err != nil {
				t.Fatalf("the rewind: %v\n%s", err, r.states())
			}
			r.mustCompose(tc.depth, "after the repair")
			r.run(1)
			state := map[bool]string{true: "confirmed ", false: "confirming 7/"}[tc.count == 7]
			r.requireStates("after the repair", fmt.Sprintf("2 confirmed 6, 3 %[2]s%[1]d, 4 reverted 0/%[1]d, "+
				"5 confirming 5/%[1]d, 9 reverted 0/6 | next 23 halt -", tc.count, state))

			// 9 lands after all, under the count in force.
			r.mine(3, 23, 45, map[uint64]int{24: 9})
			r.run(3)
			r.requireStates("23 blocks later", fmt.Sprintf("2 confirmed 6, 3 confirmed %[1]d, 4 reverted 0/%[1]d, "+
				"5 confirmed %[1]d, 9 confirmed %[1]d | next 46 halt -", tc.count))
			// Each confirmation credited once, 3's taken back and credited again, and announced once.
			var posted, announced string
			if err := owner.Raw(`SELECT trim_scale(sum(CASE direction WHEN 'credit' THEN amount ELSE -amount END)) || ' in ' ||
				count(*) FROM ledger_postings`).Scan(&posted).Error; err != nil {
				t.Fatal(err)
			}
			if err := owner.Raw(`SELECT string_agg(ltrim(right(ct.tx_hash, 2), '0') || ' ' ||
					split_part(event.event_type, '.', 2) || ' ' || (event.payload->>'generation'), ', '
					ORDER BY ct.tx_hash, event.created_at, event.id)
				  FROM outbox_events AS event JOIN chain_transactions AS ct ON ct.id::text = event.aggregate_id
				 WHERE event.event_type <> 'transaction.detected'`).Scan(&announced).Error; err != nil {
				t.Fatal(err)
			}
			if want := "1.9 in 6"; posted != want {
				t.Errorf("posted %s, want %s", posted, want)
			}
			if want := "2 confirmed 1, 3 confirmed 1, 3 reverted 2, 3 confirmed 3, 4 reverted 1, 5 reverted 1, 5 confirmed 2, " +
				"9 reverted 1, 9 confirmed 2"; announced != want {
				t.Errorf("announced:\n got %s\nwant %s", announced, want)
			}
		})
	}
}
