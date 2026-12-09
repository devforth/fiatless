package evmoutbound

import (
	"context"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The production retry delay: a payout tick waits at most a third of it, 5 s, for the scanner.
const productionRetryDelay = 15 * time.Second

// Runs a worker with the production retry delay as the lane's production role.
func asRuntimeAtProductionDelay(t *testing.T, fixture preparationFixture, node NodeRPC, run func(*Worker)) {
	t.Helper()
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		worker, err := newWorker(store, "evm-scanner-wait", 2*time.Minute, productionRetryDelay,
			map[uuid.UUID]Network{fixture.blockchainID: {
				Provider: preparationProviderID, Node: node,
				Signer: testWallet(t, strings.Repeat("1", 64)), Policy: testOutboundPolicy(),
			}})
		if err != nil {
			t.Fatal(err)
		}
		run(worker)
	})
}

// The treasury's balance read, before the claim, runs hook once.
type treasuryReadHookNode struct {
	*fakeOutboundNode
	once sync.Once
	hook func()
}

func (n *treasuryReadHookNode) BalanceAtCanonicalHash(
	ctx context.Context, account common.Address, block common.Hash,
) (*big.Int, error) {
	n.once.Do(n.hook)
	return n.fakeOutboundNode.BalanceAtCanonicalHash(ctx, account, block)
}

// Without a count policy the lag must stay under 1.
func setScannerLag(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, lag int64) {
	t.Helper()
	testutil.MustExec(t, db, `UPDATE chain_sync_checkpoints SET scanner_lag = ? WHERE blockchain_id = ?`,
		lag, blockchainID)
}

// The scanner falls past its count after the treasury was read and catches up a second later: the claim's own gate
// holds the payout, the tick waits that out, named, and the payout goes out in the same tick on its one attempt.
func TestAPayoutTheScannerHoldsAtTheClaimGoesOutInTheSameTick(t *testing.T) {
	fixture := seedPreparationFixture(t)
	payout := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	healed := make(chan error, 1)
	node := &treasuryReadHookNode{fakeOutboundNode: &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000)}}
	node.hook = func() {
		setScannerLag(t, fixture.db, fixture.blockchainID, 1)
		go func() {
			time.Sleep(time.Second)
			healed <- fixture.db.Exec(`UPDATE chain_sync_checkpoints SET scanner_lag = 0 WHERE blockchain_id = ?`,
				fixture.blockchainID).Error
		}()
	}
	logs := captureLaneLog(t)
	var took time.Duration
	asRuntimeAtProductionDelay(t, fixture, node, func(worker *Worker) {
		began := time.Now()
		if err := worker.ProcessNext(t.Context()); err != nil {
			t.Fatal(err)
		}
		took = time.Since(began)
	})
	if err := <-healed; err != nil {
		t.Fatal(err)
	}
	if got := payoutState(t, fixture, payout); !strings.HasPrefix(got, "broadcast/1/") || len(node.sent) != 1 ||
		took > 4*time.Second {
		t.Fatalf("the payout is %s after %d sends in %s, want sent once in the same tick", got, len(node.sent), took)
	}
	waited := `msg="an EVM payout waits for the scanner inside its tick" network_id=` + fixture.blockchainID.String() +
		` gate=scanner_lag required=1 scanner_lag=1 step=claim`
	if !strings.Contains(logs.String(), waited) {
		t.Fatalf("the wait was not named %q:\n%s", waited, logs.String())
	}
}

// A payout the treasury cannot fund finds nothing to claim on a healthy scanner: the tick does not wait for it.
func TestAPayoutHeldBackByTheTreasuryDoesNotWaitForAHealthyScanner(t *testing.T) {
	fixture := seedPreparationFixture(t)
	payout := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "2.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000), native: big.NewInt(oneEther)}
	logs := captureLaneLog(t)
	var took time.Duration
	asRuntimeAtProductionDelay(t, fixture, node, func(worker *Worker) {
		began := time.Now()
		if err := worker.ProcessNext(t.Context()); err != nil {
			t.Fatal(err)
		}
		took = time.Since(began)
	})
	// The wait would take its 5 s budget; 3 s leaves a loaded host room.
	if got := payoutState(t, fixture, payout); got != "queued/0/"+treasuryHeldBackCode+"/0/0" ||
		took > 3*time.Second || strings.Contains(logs.String(), "waits for the scanner") {
		t.Fatalf("the payout is %s after %s, want held back by the treasury at once, no wait:\n%s", got, took,
			logs.String())
	}
}

// Each clause that holds the lanes back is named, with the stored lag and the bound it must stay under; read as the
// lanes' production role.
func TestTheScannerGateNamesTheClauseThatHoldsTheLanes(t *testing.T) {
	fixture := seedPreparationFixture(t)
	second := seedPreparationNetwork(t, fixture.db, "8454")
	network, unprovisioned := fixture.blockchainID.String(), uuid.New()
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		name     string
		state    string
		networks []uuid.UUID
		want     []string
		ctx      context.Context
	}{
		{"healthy", `scanner_lag = 0`, []uuid.UUID{fixture.blockchainID},
			[]string{`network_id=` + network + ` gate=none required=1 scanner_lag=0 step=test`}, nil},
		// A wait the task's own deadline ended is still named.
		{"past the count, the task's context ended", `scanner_lag = 1`, []uuid.UUID{fixture.blockchainID},
			[]string{`network_id=` + network + ` gate=scanner_lag required=1 scanner_lag=1 step=test`}, cancelled},
		{"past the count", `scanner_lag = 1`, []uuid.UUID{fixture.blockchainID},
			[]string{`network_id=` + network + ` gate=scanner_lag required=1 scanner_lag=1 step=test`}, nil},
		{"fenced for a reorg", `scanner_stale = true, scanner_lag = NULL, last_error = 'reorg_projection_pending'`,
			[]uuid.UUID{fixture.blockchainID},
			[]string{`network_id=` + network + ` gate=scanner_stale required=1 last_error=reorg_projection_pending step=test`},
			nil},
		{"halted", `scanner_stale = true, scanner_lag = NULL, halted_at = clock_timestamp(),
			halt_reason = 'canonical_content_conflict', last_error = 'canonical_content_conflict'`,
			[]uuid.UUID{fixture.blockchainID},
			[]string{`network_id=` + network + ` gate=halted required=1 last_error=canonical_content_conflict step=test`},
			nil},
		{"a failed step's code alone", `scanner_lag = 0, last_error = 'read_block_failed'`,
			[]uuid.UUID{fixture.blockchainID},
			[]string{`network_id=` + network + ` gate=scanner_error required=1 scanner_lag=0 last_error=read_block_failed step=test`},
			nil},
		{"one of two networks held", `scanner_lag = 1`, []uuid.UUID{fixture.blockchainID, second.blockchainID},
			[]string{`network_id=` + network + ` gate=scanner_lag`, `!network_id=` + second.blockchainID.String()}, nil},
		// Every line names its networks, so each network's lines can be told apart.
		{"neither of two held", `scanner_lag = 0`, []uuid.UUID{fixture.blockchainID, second.blockchainID},
			[]string{`msg=test network_ids="[` + network + ` ` + second.blockchainID.String() + `]" gate=none step=test`},
			nil},
		{"no checkpoint", `scanner_lag = 0`, []uuid.UUID{unprovisioned},
			[]string{`msg=test network_ids=[` + unprovisioned.String() + `] gate=unprovisioned step=test`}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testutil.MustExec(t, fixture.db, `UPDATE chain_sync_checkpoints
				SET scanner_stale = false, scanner_lag = 0, halted_at = NULL, halt_reason = NULL, last_error = NULL
				WHERE blockchain_id = ?`, fixture.blockchainID)
			testutil.MustExec(t, fixture.db, `UPDATE chain_sync_checkpoints SET `+tc.state+` WHERE blockchain_id = ?`,
				fixture.blockchainID)
			ctx := tc.ctx
			if ctx == nil {
				ctx = t.Context()
			}
			logs := captureLaneLog(t)
			testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				LogScannerGate(ctx, runtime, tc.networks, "test", "step", "test")
			})
			for _, want := range tc.want {
				if absent, ok := strings.CutPrefix(want, "!"); ok {
					if strings.Contains(logs.String(), absent) {
						t.Fatalf("logged %q:\n%s", absent, logs.String())
					}
				} else if !strings.Contains(logs.String(), want) {
					t.Fatalf("did not log %q:\n%s", want, logs.String())
				}
			}
			if lines := strings.Count(logs.String(), "level=INFO"); lines != 1 {
				t.Fatalf("%d lines, want one:\n%s", lines, logs.String())
			}
		})
	}
}
