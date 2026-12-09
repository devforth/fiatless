package confirmationworker

import (
	"fmt"
	"reflect"
	"testing"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

// The dismiss-reorg attack: once a reorg takes the dismissed 10, a new 3 opens an incident and a dismissal of it
// covers exactly the 3.
func TestADismissalStopsCountingOnceAReorgTakesWhatItCovered(t *testing.T) {
	t.Parallel()
	for _, network := range evmNetworks {
		t.Run(network.name, func(t *testing.T) {
			f := seedUnrequestedOn(t, network.reference)
			first := f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
				erc20TransferLog(4, f.contract, f.stranger, f.customerC, 10_000_000)}, nil)
			firstID := f.confirmPayment(t, first)
			if _, decided, err := f.resolve(t, f.incident(t, f.depositC, f.token, "open"), ops.ArrivalDismiss); err != nil || !decided {
				t.Fatalf("dismiss: decided %t, %v", decided, err)
			}
			f.reorg(t, firstID, first.Block.Hash)
			if got, want, series := f.arrivals(t), []string{"customer-c3 token 10 dismissed"}, f.series(t); !reflect.DeepEqual(got, want) || series != "" {
				t.Fatalf("after the reorg, incidents = %q (series %q), want %q and no series", got, series, want)
			}

			f.confirmPayment(t, f.payAt(t, 101, f.stranger, []chainevm.LogObservation{
				erc20TransferLog(4, f.contract, f.stranger, f.customerC, 3_000_000)}, nil))
			if got, want, series := f.arrivals(t), []string{"customer-c3 token 10 dismissed", "customer-c3 token 3 open"}, f.series(t); !reflect.DeepEqual(got, want) || series != "1" {
				t.Fatalf("after a new 3, incidents = %q (series %q), want %q (series 1)", got, series, want)
			}
			if dismissed, decided, err := f.resolve(t, f.incident(t, f.depositC, f.token, "open"), ops.ArrivalDismiss); err != nil || !decided || dismissed.Amount != "3" {
				t.Fatalf("dismissing the 3 = %+v, decided %t, %v; want 3 covered", dismissed, decided, err)
			}
			f.confirmPayment(t, f.payAt(t, 102, f.stranger, []chainevm.LogObservation{
				erc20TransferLog(4, f.contract, f.stranger, f.customerC, 5_000_000)}, nil))
			want := []string{"customer-c3 token 10 dismissed", "customer-c3 token 3 dismissed", "customer-c3 token 5 open"}
			if got := f.arrivals(t); !reflect.DeepEqual(got, want) {
				t.Fatalf("after a 5, incidents = %q, want %q", got, want)
			}
			f.raise(t)
			if got := f.arrivals(t); !reflect.DeepEqual(got, want) {
				t.Fatalf("the pass changed the incidents to %q, want %q", got, want)
			}

			if accepted, _, err := f.resolve(t, f.incident(t, f.depositC, f.token, "open"), ops.ArrivalAccept); err != nil || accepted.Amount != "8" {
				t.Fatalf("accept = %+v, %v; want the 3 and the 5", accepted, err)
			}
			f.drain(t, f.block(t, 102))
			if got, want := f.tokenPostings(t), []string{"3 credit", "5 credit"}; !reflect.DeepEqual(got, want) {
				t.Fatalf("token postings = %q, want %q", got, want)
			}
		})
	}
}

// A dismissed payment the chain includes again stays dismissed; nothing is covered twice.
func TestADismissedPaymentIncludedAgainStaysDismissed(t *testing.T) {
	t.Parallel()
	f := seedUnrequested(t)
	observation := chainevm.Observation{TxHash: fmt.Sprintf("0x%064x", 0xd15), From: f.stranger, To: new(f.caller),
		ValueAtomic: "0", FeeAtomic: "21000000000000", Input: "0x", Succeeded: true,
		Logs: []chainevm.LogObservation{erc20TransferLog(4, f.contract, f.stranger, f.customerC, 10_000_000)}}
	first := f.observedAt(t, 100, fmt.Sprintf("0x%064x", 100+0xa11), observation)
	firstID := f.confirmPayment(t, first)
	if _, decided, err := f.resolve(t, f.incident(t, f.depositC, f.token, "open"), ops.ArrivalDismiss); err != nil || !decided {
		t.Fatalf("dismiss: decided %t, %v", decided, err)
	}
	f.reorg(t, firstID, first.Block.Hash)
	f.confirmPayment(t, f.payAt(t, 101, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(4, f.contract, f.stranger, f.customerC, 3_000_000)}, nil))

	if again := f.confirmPayment(t, f.observedAt(t, 102, fmt.Sprintf("0x%064x", 102+0xa11), observation)); again != firstID {
		t.Fatalf("premise: the chain included the same transaction again, got %s want %s", again, firstID)
	}
	want := []string{"customer-c3 token 10 dismissed", "customer-c3 token 3 open"}
	if got, series := f.arrivals(t), f.series(t); !reflect.DeepEqual(got, want) || series != "1" {
		t.Fatalf("after the 10 is included again, incidents = %q (series %q), want %q (series 1)", got, series, want)
	}
	if dismissed, _, err := f.resolve(t, f.incident(t, f.depositC, f.token, "open"), ops.ArrivalDismiss); err != nil || dismissed.Amount != "3" {
		t.Fatalf("dismissing the 3 = %+v, %v; want exactly the 3 covered", dismissed, err)
	}
	f.raise(t)
	if got, series := f.arrivals(t), f.series(t); !reflect.DeepEqual(got, []string{"customer-c3 token 10 dismissed",
		"customer-c3 token 3 dismissed"}) || series != "" {
		t.Fatalf("incidents = %q (series %q), want both dismissed and nothing open", got, series)
	}
}

// What a dismissal covered is evidence: not even the runtime role rewrites or erases it.
func TestADismissalsCoverIsNeverRewritten(t *testing.T) {
	t.Parallel()
	f := seedUnrequested(t)
	f.confirmPayment(t, f.transferAt(t, 100, f.stranger, f.customerD, "1000000000000000000"))
	if _, decided, err := f.resolve(t, f.incident(t, f.depositD, f.native, "open"), ops.ArrivalDismiss); err != nil || !decided {
		t.Fatalf("dismiss: decided %t, %v", decided, err)
	}
	if covered := f.scalar(t, `SELECT count(*)::text FROM unrequested_arrival_dismissals`); covered != "1" {
		t.Fatalf("the dismissal covered %s effects, want 1", covered)
	}
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		err := runtime.Exec(`UPDATE unrequested_arrival_dismissals SET incident_id = incident_id`).Error
		testutil.RequireRefusal(t, err, "42501", "permission denied for table unrequested_arrival_dismissals",
			"rewrite what a dismissal covered")
	})
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		err := runtime.Exec(`DELETE FROM unrequested_arrival_dismissals`).Error
		testutil.RequireRefusal(t, err, "42501", "permission denied for table unrequested_arrival_dismissals",
			"erase what a dismissal covered")
	})
}
