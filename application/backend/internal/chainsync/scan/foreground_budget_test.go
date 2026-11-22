package scan

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// N-01: a step's own read kept every decoded transaction of its block, so a node's answer of any size became heap.
// It keeps at most the family's foreground budget, and past it the block is refused by the family's name; a block
// at the budget is read whole, with or without a prefetch ahead of it.
func TestAStepsReadKeepsAtMostItsForegroundBudget(t *testing.T) {
	const transfers = 50
	// Each transfer weighs four: itself, its two balance effects and its fee.
	weight := 4 * transfers
	for _, depth := range []int{0, 2} {
		for _, test := range []struct {
			budget  int
			refused bool
		}{{weight, false}, {weight - 1, true}, {0, false}} {
			t.Run(fmt.Sprintf("depth %d budget %d", depth, test.budget), func(t *testing.T) {
				prefetch, scanner, inner := newPrefetchFixture(t, depth)
				heavy := BlockEnvelope[testObservation]{Position: 7, Hash: hashAt(7), ParentHash: hashAt(6)}
				to := testAddress(2)
				for index := range transfers {
					heavy.Observations = append(heavy.Observations, testObservation{
						TxHash: fmt.Sprintf("0x%064x", index), BlockHash: heavy.Hash, BlockNumber: 7,
						TransactionIndex: uint64(index), From: testAddress(1), To: &to, ValueAtomic: "1", FeeAtomic: "1",
						Succeeded: true,
					})
				}
				inner.setBlock(heavy)
				scanner.config.ForegroundBudget, scanner.config.ForegroundRefusal = test.budget, "test_node_response_too_large"
				if depth > 0 {
					scanner.prefetch = prefetch
					// Served 6, so 7 is prefetched under the prefetch's own budget and read again by its step.
					if _, err := scanner.readBlock(context.Background(), 6, Heads{Observed: Head{Position: 20}}); err != nil {
						t.Fatal(err)
					}
				}
				block, err := scanner.readBlock(context.Background(), 7, Heads{Observed: Head{Position: 20}})
				var named *ReadFailure
				if !test.refused {
					if err != nil || len(block.transactions) != transfers {
						t.Fatalf("read %d of %d transactions at a budget of %d, err %v", len(block.transactions),
							transfers, test.budget, err)
					}
					return
				}
				if !errors.As(err, &named) || named.Reason != "test_node_response_too_large" ||
					readFailureCode(err) != "test_node_response_too_large" || len(block.transactions) != 0 ||
					!strings.Contains(err.Error(), fmt.Sprintf("more than %d transactions and effects", test.budget)) {
					t.Fatalf("a block of weight %d under a budget of %d = %d transactions, %v; want it refused by name",
						weight, test.budget, len(block.transactions), err)
				}
			})
		}
	}
}
