package chains

import (
	"errors"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The chain while the freshness checks of its wallets get no turn.
type historyLate struct{ TaskProvider }

func (c historyLate) Tasks() (rest []tasks.Task) {
	for _, task := range c.TaskProvider.Tasks() {
		if !strings.Contains(task.Name, "-history-") {
			rest = append(rest, task)
		}
	}
	return rest
}

// The shop sent a customer's first payment back before the address was checked. That send is the install's own: the
// address is fresh all the same, and the next payment there, released, is swept to the treasury. One more transaction
// from the address is someone else's, and it is not swept. Another address's send vouches for nobody.
func TestAnEVMAddressStaysFreshAfterItsPaymentWasSentBack(t *testing.T) {
	for name, usedBefore := range map[string]bool{"sent back": false, "used before Fiatless and sent back": true} {
		t.Run(name, func(t *testing.T) {
			holdPayments(t)
			owner := testutil.NewPostgresDB(t)
			db := runtimeRoleDB(t, owner)
			node := newEVMLedgerNode(t, addedChainID)
			network := addEVMNetwork(t, addedChainID, node.url, nil)
			for name, value := range addedFeeLimits {
				t.Setenv("EVM_80002_"+name, value)
			}
			chain, err := provisionEVMChain(t, db, "", map[string]string{"EVM_OUTBOUND_ENABLED": "true",
				"EVM_MAX_REORG_DEPTH": "4"})
			if err != nil {
				t.Fatalf("start the network: %v, left out %v", err, chain.NetworkFailures())
			}
			t.Cleanup(func() { _ = chain.Close() })
			enterEVMNativeSweepPolicy(t, owner, network)
			testutil.NextVersionOfThePolicy(t, owner, network, 2)
			a := &sweepAcceptance{db: owner, node: node, network: network, chain: historyLate{chain},
				store: publicAPIStore(t, db, []Chain{chain})}
			deposit := a.address(t)
			if usedBefore {
				node.pending[common.HexToAddress(deposit)] = evmNodeAccount{nonce: 1}
			}
			other := a.address(t)
			node.pending[common.HexToAddress(other)] = evmNodeAccount{nonce: 1}
			a.round(t)

			node.pay(t, deposit, evmWei(3_000))
			a.answer(t, a.waiting(t, deposit, 1)[0], &repositories.HeldPaymentDestination{
				Address: "0x742d35Cc6634C0532925a3b844Bc454e4438f44e"})
			a.until(t, "sweep:confirmed")

			a.chain = chain
			const used = "failed history_evm_node_state_nonce_nonzero"
			want := map[string]string{deposit: "completed", other: used}
			if usedBefore {
				want[deposit] = used
			}
			node.mine()
			var refused error
			// Each turn checks one address.
			for range want {
				a.run(func(task string, err error) {
					if strings.Contains(task, "-history-") {
						refused = errors.Join(refused, err)
					} else if err != nil {
						t.Fatalf("%s: %v", task, err)
					}
				})
			}
			for address, want := range want {
				var history string
				if err := owner.Raw(`SELECT concat_ws(' ', history_sync_status, history_sync_failure_code) FROM deposit_wallets
					WHERE address = ?`, address).Row().Scan(&history); err != nil || history != want {
					t.Fatalf("the check of %s says %q (%v, %v), want %s", address, history, err, refused, want)
				}
			}
			node.pay(t, deposit, evmWei(2_000))
			a.answer(t, a.waiting(t, deposit, 1)[0], nil)
			moves := []string{"sweep:confirmed", "sweep:confirmed"}
			if usedBefore {
				moves = moves[:1]
				for range 6 {
					a.round(t)
				}
			}
			a.until(t, moves...)
			a.requireLedgerIsTheChain(t)
		})
	}
}
