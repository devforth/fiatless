package bitcoin

import (
	"context"
	"errors"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
)

type freshnessIndex struct {
	tip   int64
	hash  string
	pages []DiscoveryPage
}

func (f freshnessIndex) Transactions(_ context.Context, _, lastSeen string) (DiscoveryPage, error) {
	for index, page := range f.pages {
		if index == 0 && lastSeen == "" {
			return page, nil
		}
		if index > 0 && lastSeen == f.pages[index-1].Transactions[len(f.pages[index-1].Transactions)-1].TxID {
			return page, nil
		}
	}
	return DiscoveryPage{Exhausted: true}, nil
}
func (f freshnessIndex) ConfirmedCount(context.Context, string) (int64, error) { return 0, nil }
func (f freshnessIndex) TipHeight(context.Context) (int64, error)              { return f.tip, nil }
func (f freshnessIndex) BlockHashAt(context.Context, int64) (string, error)    { return f.hash, nil }

type freshnessNode string

func (n freshnessNode) BlockHash(context.Context, uint64) (string, error) { return string(n), nil }

const freshnessFloor = 200_000

func TestABitcoinAddressIsFreshOnlyWithNoTransactionAtOrBelowItsFloor(t *testing.T) {
	t.Parallel()
	confirmed := func(id string, height int64) DiscoveredTransaction {
		return DiscoveredTransaction{TxID: id, Height: height, Confirmed: true}
	}
	full := make([]DiscoveredTransaction, esploraPageSize)
	for index := range full {
		full[index] = confirmed(string(rune('a'+index)), freshnessFloor+100)
	}
	for _, tc := range []struct {
		name  string
		pages []DiscoveryPage
		tip   int64
		want  string
		waits bool
	}{
		{name: "never used", pages: nil, tip: freshnessFloor},
		// A first deposit lands above the floor, or waits in the mempool.
		{name: "a deposit right after the floor", tip: freshnessFloor + 1, pages: []DiscoveryPage{
			{Transactions: []DiscoveredTransaction{confirmed("d", freshnessFloor+1), {TxID: "m"}}, Exhausted: true}}},
		{name: "a transaction at the floor", tip: freshnessFloor + 1, want: historybackfill.UsedBeforeCode,
			pages: []DiscoveryPage{{Transactions: []DiscoveredTransaction{confirmed("u", freshnessFloor)}, Exhausted: true}}},
		{name: "one on the second page", tip: freshnessFloor + 100, want: historybackfill.UsedBeforeCode,
			pages: []DiscoveryPage{{Transactions: full},
				{Transactions: []DiscoveredTransaction{confirmed("old", 10)}, Exhausted: true}}},
		{name: "an index below the floor", tip: freshnessFloor - 1, waits: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe, err := NewFreshness(freshnessIndex{tip: tc.tip, hash: "00ab", pages: tc.pages}, freshnessNode("00AB"))
			if err != nil {
				t.Fatal(err)
			}
			err = probe.Fresh(context.Background(), "tb1qexample", freshnessFloor)
			var safe *historybackfill.SafeError
			switch {
			case tc.waits:
				if !errors.As(err, &safe) || !safe.BackPressure {
					t.Fatalf("probe = %v, want a wait that spends nothing", err)
				}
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

// Another network's index lists nothing for any address, so it must not certify one.
func TestABitcoinIndexOfAnotherNetworkCertifiesNothing(t *testing.T) {
	t.Parallel()
	probe, err := NewFreshness(freshnessIndex{tip: freshnessFloor, hash: "00ab"}, freshnessNode("00cd"))
	if err != nil {
		t.Fatal(err)
	}
	var safe *historybackfill.SafeError
	if err := probe.Fresh(context.Background(), "tb1qexample", freshnessFloor); !errors.As(err, &safe) ||
		!safe.BackPressure {
		t.Fatalf("probe against another network's index = %v, want a wait", err)
	}
}
