package evmoutbound

import (
	"context"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
)

// The claim saw a healthy scanner and no freeze; the scanner falls a block behind, opens its reorg fence or a
// reorg case freezes the account while the payout estimates. Ordinary on BSC, so it must not spend the attempt:
// twelve such claims leave the payout queued with nothing spent, and the first clean one pays it.
func TestBackPressureBetweenAClaimAndItsSigningSpendsNoAttempt(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, statement, code string
	}{
		{"the scanner falls a block behind", `UPDATE chain_sync_checkpoints SET scanner_lag = 1,
			updated_at = clock_timestamp() WHERE blockchain_id = ?`, checkpointUnavailableCode},
		{"the scanner opens its reorg fence", `UPDATE chain_sync_checkpoints SET scanner_stale = TRUE,
			scanner_lag = NULL, updated_at = clock_timestamp() WHERE blockchain_id = ?`, checkpointUnavailableCode},
		{"a reorg case freezes the account", `UPDATE ledger_accounts SET status = 'frozen',
			status_reason_code = 'operator_frozen', lock_version = lock_version + 1,
			updated_at = clock_timestamp() WHERE blockchain_id = ?`, outbound.AccountFrozenCode},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := seedPreparationFixture(t)
			withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
			fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
			// Healthy and thawed again before every claim, as the scanner and the reorg case leave it.
			heal := func() {
				testutil.MustExec(t, fixture.db, `UPDATE chain_sync_checkpoints
					SET scanner_lag = 0, scanner_stale = FALSE, updated_at = clock_timestamp()
					WHERE blockchain_id = ?`, fixture.blockchainID)
				testutil.MustExec(t, fixture.db, `UPDATE ledger_accounts SET status = 'active',
					status_reason_code = NULL, lock_version = lock_version + 1, updated_at = clock_timestamp()
					WHERE blockchain_id = ? AND status = 'frozen'`, fixture.blockchainID)
			}
			node := &actingNode{fakeOutboundNode: &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000)}}
			want := "queued/0/" + test.code + "/0/0"
			asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
				worker.retryDelay = time.Microsecond
				for tick := range 12 {
					// At the estimate's head read, after the claim: the pending nonce is read before it.
					node.onHead = func() { testutil.MustExec(t, fixture.db, test.statement, fixture.blockchainID) }
					if err := worker.ProcessNext(t.Context()); err != nil {
						t.Fatalf("tick %d: %v", tick, err)
					}
					if got := payoutState(t, fixture, withdrawalID); got != want {
						t.Fatalf("after %d claims that met back-pressure the payout is %s, want %s", tick+1, got, want)
					}
					heal()
				}
				if err := worker.ProcessNext(t.Context()); err != nil {
					t.Fatal(err)
				}
			})
			if got := payoutState(t, fixture, withdrawalID); !strings.HasPrefix(got, "broadcast/1/") ||
				len(node.sent) != 1 {
				t.Fatalf("once the scanner kept up the payout is %s after %d sends, want broadcast/1 once", got,
					len(node.sent))
			}
		})
	}
}

// The admission saw the scanner inside the count, and a step past it lands before the reservation guard reads the
// checkpoint again, in the same transaction. That refusal is the same back-pressure: nothing spent, paid on a later claim.
func TestTheReservationGuardRefusingAfterTheAdmissionSpendsNoAttempt(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	stop := testutil.FallBehindAtReservation(t, fixture.db)
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000)}
	want := "queued/0/" + checkpointUnavailableCode + "/0/0"
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
		worker.retryDelay = time.Microsecond
		for tick := range 12 {
			if err := worker.ProcessNext(t.Context()); err != nil {
				t.Fatalf("tick %d: %v", tick, err)
			}
			if got := payoutState(t, fixture, withdrawalID); got != want {
				t.Fatalf("after %d claims the reservation guard refused the payout is %s, want %s", tick+1, got, want)
			}
		}
		stop()
		if err := worker.ProcessNext(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
	if got := payoutState(t, fixture, withdrawalID); !strings.HasPrefix(got, "broadcast/1/") || len(node.sent) != 1 {
		t.Fatalf("once the guard admitted it the payout is %s after %d sends, want broadcast/1 once", got,
			len(node.sent))
	}
}

// The scanner or an operator acts while the lane reads the node, between a claim and its signing: onHead once, at the
// first head read.
type actingNode struct {
	*fakeOutboundNode
	onHead func()
}

func (n *actingNode) HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error) {
	if n.onHead != nil {
		n.onHead()
		n.onHead = nil
	}
	return n.fakeOutboundNode.HeaderByNumber(ctx, number)
}
