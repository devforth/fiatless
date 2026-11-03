package repositories_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
)

const unansweredPlanProbe = "the token's treasury probe at its sweep's block went unanswered"

// The issuer froze the treasury from the block the plan observes, and the node answers nothing the treasury asks there,
// while the wallet's own simulation passes (USDT checks the sender alone). The wallet waits, named and uncharged, and
// nothing is recorded as a refusal: at the plan's block when the pass asked an older one (the race), at the pass when
// it asked that block itself (the control). Once the node answers, the wait's end is named and the wallet planned.
func TestATokenWhosePlanBlockProbeGoesUnansweredWaits(t *testing.T) {
	for _, race := range []bool{false, true} {
		t.Run(map[bool]string{false: "control", true: "race"}[race], func(t *testing.T) {
			f := newDrainFixture(t, time.Second, "FOR UPDATE")
			f.planAll(t)
			f.holdRaceLane(t, 20*time.Millisecond)
			f.holdRaceSetup(t, false)
			freeze := f.reference(t) + 1
			treasury := common.HexToAddress(sweepTreasuryAddress)
			stepped := false
			f.world.refuseTransfers(f.freezeFrom(freeze, false, errors.New("429 Too Many Requests"),
				func(call ethereum.CallMsg, _ int64) {
					if race && !stepped && call.From == treasury {
						stepped = true
						f.scanner.step(time.Millisecond, 0)
					}
				}))
			if !race {
				f.scanner.step(time.Millisecond, 0)
			}
			logs := captureSweepLaneLog(t)
			before := len(f.probeBlocks())
			passErr := f.sweeps.ReserveNext(context.Background())
			asked, observed := f.probeBlocks()[before:], f.observedAt(t)
			atPlan := len(observed) != 0 && observed[0] >= freeze && slices.Contains(asked, observed[0])
			atPass := len(observed) == 0 && len(asked) != 0 && asked[0] >= freeze
			if race && !atPlan || !race && !atPass {
				t.Fatalf("the pass asked at %v and observed at %v: want the plan's block (at or above %d) asked, at "+
					"the observation in the race and at the pass in the control, or this proves nothing",
					asked, observed, freeze)
			}
			waits := func(when string) {
				item := f.tokenItem(t, f.tokenWallet.ID)
				if f.held(t) || item.Status != "queued" || item.Attempts != 0 || item.Tried {
					t.Fatalf("%s the token is held=%t with item %+v; want no refusal recorded and the wallet queued "+
						"and never charged:\n%s", when, f.held(t), item, f.sweepReport(t))
				}
				if err := f.walletUntouched(t, f.tokenWallet.ID); err != nil {
					t.Fatalf("%s %v:\n%s", when, err, f.sweepReport(t))
				}
			}
			waits("after the pass")
			if passErr != nil {
				t.Fatalf("the pass failed on a wait: %v", passErr)
			}
			f.scanner.start()
			tally := f.run(3*time.Second, nil, func() bool { return false })
			f.scanner.halt()
			waits("after the lanes ran")
			if sends := f.tokenSendsToTreasury(); len(sends) != 0 {
				t.Fatalf("the token moved %v into a treasury its block shows frozen; tally:\n%s", sends, tally)
			}
			logged := logs.String()
			if strings.Count(logged, unansweredPlanProbe) != 1 || !strings.Contains(logged, "DepositsNotSwept") ||
				!strings.Contains(logged, "symbol=") {
				t.Fatalf("logged %s; want the wait named once with its token and next step", logged)
			}

			// The node answers, the issuer has lifted the freeze: the wallet is planned and the wait's end is named.
			f.world.refuseTransfers(nil)
			mark := logs.Len()
			if err := f.sweeps.ReserveNext(context.Background()); err != nil {
				t.Fatal(err)
			}
			if item := f.tokenItem(t, f.tokenWallet.ID); f.held(t) || item.Status != "reserved" ||
				!strings.Contains(logs.String()[mark:], "the token's treasury probe at its sweep's block answers again") {
				t.Fatalf("answered, the token is held=%t with item %+v, logging %s; want it reserved and the wait's end "+
					"named:\n%s", f.held(t), item, logs.String()[mark:], f.sweepReport(t))
			}
		})
	}
}
