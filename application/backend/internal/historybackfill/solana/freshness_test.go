package solana

import (
	"context"
	"errors"
	"testing"

	solanago "github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"

	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
)

type freshnessIndex struct{ slots []int64 }

func (f freshnessIndex) SlotsForAddress(context.Context, string, string, int) (DiscoveryPage, error) {
	return DiscoveryPage{Slots: f.slots, Exhausted: true}, nil
}
func (f freshnessIndex) FirstAvailableSlot(context.Context) (int64, error) { return 0, nil }

type freshnessBalance uint64

func (b freshnessBalance) GetBalance(context.Context, solanago.PublicKey, solanarpc.CommitmentType) (
	*solanarpc.GetBalanceResult, error) {
	return &solanarpc.GetBalanceResult{Value: uint64(b)}, nil
}

const freshnessFloor = 300_000_000

func TestASolanaAddressIsFreshOnlyWithNoSignatureOrUnexplainedAccountAtItsFloor(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		slots   []int64
		balance freshnessBalance
		want    string
	}{
		{name: "never used"},
		// A first deposit after the floor creates the account its signature explains.
		{name: "a deposit right after the floor", slots: []int64{freshnessFloor + 1}, balance: 5_000_000},
		{name: "a signature at the floor", slots: []int64{freshnessFloor + 9, freshnessFloor},
			want: historybackfill.UsedBeforeCode},
		{name: "an account no listed signature explains", balance: 890_880, want: historybackfill.UsedBeforeCode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe, err := NewFreshness(freshnessIndex{slots: tc.slots}, tc.balance)
			if err != nil {
				t.Fatal(err)
			}
			err = probe.Fresh(context.Background(), solanaTestOwner, freshnessFloor)
			var safe *historybackfill.SafeError
			switch {
			case tc.want == "":
				if err != nil {
					t.Fatalf("probe = %v, want fresh", err)
				}
			case !errors.As(err, &safe) || safe.Code != tc.want || safe.Retryable:
				t.Fatalf("probe = %v, want the permanent verdict %s", err, tc.want)
			}
		})
	}
}

const solanaTestOwner = "6dmNQ5jwLeLk5REvio1JcMshcbvkYMwy26sJ8pbkvStu"
