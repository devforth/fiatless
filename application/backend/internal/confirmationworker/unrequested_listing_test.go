package confirmationworker

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/depositrecon"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

var evmNetworks = []struct{ name, reference string }{{"ethereum", "11155111"}, {"bsc", "97"}}

// The listing-window attack: a payment of an admitted token is raised once enable-asset makes it active.
func TestAnArrivalDuringTheListingWindowIsRaisedOnceTheAssetIsEnabled(t *testing.T) {
	t.Parallel()
	for _, network := range evmNetworks {
		t.Run(network.name, func(t *testing.T) {
			f := seedUnrequestedOn(t, network.reference)
			f.admit(t, f.second)
			f.confirmPayment(t, f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
				erc20TransferLog(5, f.secondContract, f.stranger, f.customerC, 6_000_000)}, nil))
			f.raise(t)
			if got, series := f.arrivals(t), f.series(t); len(got) != 0 || series != "" {
				t.Fatalf("a pending token raised %q (series %q); nothing may be raised before enable-asset", got, series)
			}

			f.enable(t, f.second)
			// The worker alone: an unrelated payment confirms, and the earlier one stays unraised.
			f.confirmPayment(t, f.transferAt(t, 101, f.stranger, f.customerD, "10000000000000000"))
			if got, want := f.arrivals(t), []string{"customer-d4 native 0.01 open"}; !reflect.DeepEqual(got, want) {
				t.Fatalf("premise: the worker raises only what confirms, incidents = %q, want %q", got, want)
			}
			f.raise(t)
			want := []string{"customer-c3 second 6 open", "customer-d4 native 0.01 open"}
			if got, series := f.arrivals(t), f.series(t); !reflect.DeepEqual(got, want) || series != "2" {
				t.Fatalf("after the pass, incidents = %q (series %q), want %q (series 2)", got, series, want)
			}
			// The next cycle finds nothing to do.
			seen := f.scalar(t, `SELECT string_agg(last_seen_at::text, ',' ORDER BY id) FROM unrequested_arrival_incidents`)
			f.raise(t)
			if again := f.scalar(t, `SELECT string_agg(last_seen_at::text, ',' ORDER BY id) FROM unrequested_arrival_incidents`); again != seen || !reflect.DeepEqual(f.arrivals(t), want) {
				t.Fatalf("a second pass rewrote the incidents: %q, last seen %s then %s", f.arrivals(t), seen, again)
			}
		})
	}
}

// Active again after a quarantine: what arrived meanwhile is raised, and a reorg the worker skipped is followed.
func TestAnAssetActiveAgainRaisesWhatArrivedWhileItWasNot(t *testing.T) {
	t.Parallel()
	f := seedUnrequested(t)
	quarantine := func(state string) {
		t.Helper()
		if state == "active" {
			mustExec(t, f.db, `UPDATE chain_asset_states SET state = 'active', reason_code = NULL, deposit_enabled = true,
			                    withdraw_enabled = true WHERE chain_asset_id = ?`, f.second)
			return
		}
		mustExec(t, f.db, `UPDATE chain_asset_states SET state = 'quarantined', reason_code = 'delisted_by_operator',
		                    deposit_enabled = false, withdraw_enabled = false, sweep_enabled = false
		                    WHERE chain_asset_id = ?`, f.second)
	}
	quarantine("quarantined")
	payment := f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(5, f.secondContract, f.stranger, f.customerC, 6_000_000)}, nil)
	paymentID := f.confirmPayment(t, payment)
	f.raise(t)
	if got := f.arrivals(t); len(got) != 0 {
		t.Fatalf("a quarantined token raised %q", got)
	}
	quarantine("active")
	f.raise(t)
	if got, want := f.arrivals(t), []string{"customer-c3 second 6 open"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("active again, incidents = %q, want %q", got, want)
	}

	quarantine("quarantined")
	f.reorg(t, paymentID, payment.Block.Hash)
	if got, want := f.arrivals(t), []string{"customer-c3 second 6 open"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("premise: the worker follows active assets only, incidents = %q, want %q", got, want)
	}
	f.raise(t)
	if got, want, series := f.arrivals(t), []string{"customer-c3 second 6 resolved"}, f.series(t); !reflect.DeepEqual(got, want) || series != "" {
		t.Fatalf("after the pass, incidents = %q (series %q), want %q and no series", got, series, want)
	}
}

// An address paid before its deposit wallet was active is raised once it is.
func TestAnAddressActivatedAfterItWasPaidIsRaised(t *testing.T) {
	t.Parallel()
	f := seedUnrequested(t)
	address := common.HexToAddress("0x" + strings.Repeat("e5", 20)).Hex()
	f.confirmPayment(t, f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(4, f.contract, f.stranger, address, 9_000_000)}, nil))
	f.raise(t)
	if got := f.arrivals(t); len(got) != 0 {
		t.Fatalf("an address no deposit wallet holds raised %q", got)
	}

	walletID, depositID := uuid.New(), uuid.New()
	mustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		SELECT ?, ?, id, 5, 'm/44''/60''/0''/0/5', now(), now() FROM wallet_meta WHERE blockchain_id = ?`,
		walletID, address, f.blockchainID)
	mustExec(t, f.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type,
			address, status, next_attempt_at, completed_at, requested_by
		) VALUES (?, ?, ?, 'customer-e5', 'evm_hex', 'evm_hex', ?, 'active', NULL, now(), 'listing-test')`,
		depositID, f.blockchainID, walletID, address)
	mustExec(t, f.db, `
		INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision)
		VALUES (?, ?, ?, 1)`, depositID, f.blockchainID, f.native)
	f.raise(t)
	if got, want := f.arrivals(t), []string{"customer-e5 token 9 open"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after the wallet is active, incidents = %q, want %q", got, want)
	}
}

// The first reconciliation cycle raises what changed while the process was down, whatever its reads do.
func TestTheFirstReconciliationCycleRaisesWhatChangedWhileTheProcessWasDown(t *testing.T) {
	t.Parallel()
	f := seedUnrequested(t)
	f.admit(t, f.second)
	f.confirmPayment(t, f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(5, f.secondContract, f.stranger, f.customerC, 6_000_000)}, nil))
	f.enable(t, f.second)
	// Due a reading, so the cycle reads and the read fails.
	mustExec(t, f.db, `UPDATE deposit_wallets SET history_sync_status = 'completed', history_sync_completed_at = now()
	                    WHERE id = ?`, f.depositC)

	down := errors.New("the node is down")
	var cycle error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		task := depositrecon.Task(runtime, f.blockchainID, func(context.Context, []depositrecon.Wallet) ([]depositrecon.Reading, error) {
			return nil, down
		})
		cycle = task.Do(t.Context())
	})
	if !errors.Is(cycle, down) {
		t.Fatalf("the cycle returned %v, want the read's own failure", cycle)
	}
	if got, want := f.arrivals(t), []string{"customer-c3 second 6 open"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after the first cycle, incidents = %q, want %q", got, want)
	}
}

// A pass over settled incidents takes no wallet's lock.
func TestAPassOverSettledIncidentsTakesNoLock(t *testing.T) {
	t.Parallel()
	f := seedUnrequested(t)
	f.confirmPayment(t, f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(4, f.contract, f.stranger, f.customerC, 4_000_000)}, etherTo(f.customerD, "30000000000000000")))
	if _, decided, err := f.resolve(t, f.incident(t, f.depositC, f.token, "open"), "dismiss"); err != nil || !decided {
		t.Fatalf("dismiss: decided %t, %v", decided, err)
	}
	if got, want := f.arrivals(t), []string{"customer-c3 token 4 dismissed", "customer-d4 native 0.03 open"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("premise: incidents = %q, want %q", got, want)
	}
	blocker := f.db.Begin()
	t.Cleanup(func() { blocker.Rollback() })
	for _, wallet := range []uuid.UUID{f.depositC, f.depositD} {
		if err := depositrecon.LockArrivals(blocker, wallet); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := depositrecon.RaiseArrivals(ctx, runtimeConnection(t, f.db), f.blockchainID); err != nil {
		t.Fatalf("the pass over settled incidents: %v (it waited on a wallet it had nothing to do for)", err)
	}
}
