package credits

import (
	"context"
	"errors"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// grpc-go v1.85.0's error for TronGrid mainnet's keyless 429, recorded 2026-12-08 (GetTransactionInfoByBlockNum).
var keylessRefusal = status.Error(codes.Unavailable, "unexpected HTTP status code received from server: 429 (Too Many "+
	"Requests); transport: received unexpected content-type \"application/octet-stream\"\ndata: \"request credit rate "+
	"exceeded the allowed_credit(300 credits/s), and the query server is suspended for 5 s\\n\"")

// The owner's run of a key limited to 500 credits a second, 2026-12-03.
var errKeyedRefusal = errors.New("HTTP 429: The user exceeds the frequency limit(500), and the query server is suspended " +
	"for 30 s")

func TestARefusalNamesItsLimitAndSuspension(t *testing.T) {
	for _, test := range []struct {
		err       error
		limit     int
		suspended time.Duration
	}{
		{keylessRefusal, 300, 5 * time.Second},
		{errKeyedRefusal, 500, 30 * time.Second},
	} {
		refusal, ok := ParseRefusal(test.err)
		if !ok || refusal.Limit != test.limit || refusal.Suspended != test.suspended || refusal.Daily {
			t.Errorf("%v read as %+v, %t", test.err, refusal, ok)
		}
	}
	for _, err := range []error{
		status.Error(codes.Unavailable, "connection error: desc = \"transport: Error while dialing: dial tcp: i/o timeout\""),
		status.Error(codes.DeadlineExceeded, "context deadline exceeded"),
		status.Error(codes.Unavailable, "unexpected HTTP status code received from server: 429 (Too Many Requests)"),
		nil,
	} {
		if refusal, ok := ParseRefusal(err); ok {
			t.Errorf("%v names no limit, read as %+v", err, refusal)
		}
	}
}

// One refusal naming a limit below the call's cost settles the plan; one at or above it was a burst.
func TestOnlyALimitBelowTheCallsCostSettlesThePlan(t *testing.T) {
	for _, test := range []struct {
		limit, cost int
		settles     bool
	}{
		{300, BlockInfosCredits, true},
		{500, BlockInfosCredits, true},
		{999, BlockInfosCredits, true},
		{1000, BlockInfosCredits, false},
		{13500, BlockInfosCredits, false},
		{500, Cost(LogsMethod), false},
		{300, Cost(HeadMethod), false},
		// Below what cheap reads need: a hostile or misworded provider, never believed.
		{CheapFloor, BlockInfosCredits, true},
		{CheapFloor - 1, BlockInfosCredits, false},
		{88, BlockInfosCredits, false},
		{1, BlockInfosCredits, false},
	} {
		if got := (Refusal{Limit: test.limit}).SettlesCheap(test.cost); got != test.settles {
			t.Errorf("limit %d against a %d-credit call settles = %t, want %t", test.limit, test.cost, got, test.settles)
		}
	}
	if !(Refusal{Daily: true}).SettlesCheap(Cost(HeadMethod)) {
		t.Error("a spent day did not settle the plan")
	}
	if capacity(CheapFloor) < Cost(LogsMethod) || capacity(CheapFloor-1) >= Cost(LogsMethod) {
		t.Errorf("CheapFloor %d is not the least limit whose nine tenths hold eth_getLogs", CheapFloor)
	}
}

// A suspension past MaxSuspension, or past an int, holds every call MaxSuspension.
func TestANamedSuspensionIsHeldAtMostMaxSuspension(t *testing.T) {
	for text, want := range map[string]time.Duration{
		"frequency limit(500), and the query server is suspended for 30 s":                   30 * time.Second,
		"frequency limit(500), and the query server is suspended for 99999999 s":             MaxSuspension,
		"frequency limit(500), and the query server is suspended for 99999999999999999999 s": MaxSuspension,
	} {
		if refusal, _ := ParseRefusal(errors.New(text)); refusal.Suspended != want {
			t.Errorf("%q held %s, want %s", text, refusal.Suspended, want)
		}
	}
	pacer, clock, _ := pacerAt(t)
	start := clock.now
	pacer.Observe(HeadMethod, errors.New("frequency limit(500), and the query server is suspended for 99999999 s"))
	if err := pacer.Wait(Reserve(context.Background()), HeadMethod); err != nil || clock.now.Sub(start) != MaxSuspension {
		t.Fatalf("the next call went out %s after a suspension of 99999999 s (%v), want %s", clock.now.Sub(start), err,
			MaxSuspension)
	}
}

// A refusal's words read back as the same refusal, so a client can pass on what the pacer reads without the provider's
// own text.
func TestARefusalsWordsReadBackAsTheRefusal(t *testing.T) {
	for _, text := range []string{
		"frequency limit(500), and the query server is suspended for 30 s",
		"request credit rate exceeded the allowed_credit(300 credits/s), and the query server is suspended for 5 s",
		"frequency limit(00500)",
		"frequency limit(99999999999999999999)",
		"the daily limit is spent, suspended for 99999999 s",
		"Daily quota",
		"suspended for 30 s",
		"suspended for 0 s, frequency limit(0)",
		"connection refused",
	} {
		want, wantOK := ParseRefusal(errors.New(text))
		got, ok := ParseRefusal(errors.New(want.Words()))
		if got != want || ok != wantOK {
			t.Errorf("%q read %+v (%t), its words %q read %+v (%t)", text, want, wantOK, want.Words(), got, ok)
		}
	}
	if words := (Refusal{}).Words(); words != "" {
		t.Errorf("no refusal reads as %q", words)
	}
}

type fakeClock struct{ now time.Time }

func pacerAt(t *testing.T) (*Pacer, *fakeClock, *[]time.Duration) {
	t.Helper()
	clock := &fakeClock{now: time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)}
	var waits []time.Duration
	pacer := NewPacer()
	pacer.now = func() time.Time { return clock.now }
	pacer.wait = func(_ context.Context, d time.Duration) error {
		waits = append(waits, d)
		clock.now = clock.now.Add(d)
		return nil
	}
	return pacer, clock, &waits
}

func TestFullModeSendsAtOnce(t *testing.T) {
	pacer, _, waits := pacerAt(t)
	for range 20 {
		if err := pacer.Wait(context.Background(), BlockInfosMethod); err != nil {
			t.Fatal(err)
		}
	}
	if len(*waits) != 0 {
		t.Fatalf("full mode waited %v", *waits)
	}
}

func TestCheapModeNeverSendsACallItsSecondCannotHold(t *testing.T) {
	pacer, _, _ := pacerAt(t)
	pacer.SetPlan(true, 500)
	for _, method := range []string{BlockInfosMethod, "/protocol.Wallet/GetAccountBalance"} {
		if err := pacer.Wait(context.Background(), method); !errors.Is(err, ErrOverPlan) {
			t.Errorf("%s in cheap mode = %v, want ErrOverPlan", method, err)
		}
	}
	// The plan check is the one exception, and it goes alone.
	if err := pacer.Wait(Probe(context.Background()), BlockInfosMethod); err != nil {
		t.Fatalf("the probe was refused: %v", err)
	}
}

// Within any 1.2 seconds cheap mode spends at most nine tenths of the second's limit.
func TestCheapModeKeepsEveryWindowUnderTheLimit(t *testing.T) {
	pacer, clock, waits := pacerAt(t)
	pacer.SetPlan(true, 500)
	start := clock.now
	var sent []spend
	for _, method := range []string{LogsMethod, BlockRangeMethod, InfoByIDMethod, LogsMethod, HeadMethod, LogsMethod} {
		if err := pacer.Wait(Reserve(context.Background()), method); err != nil {
			t.Fatal(err)
		}
		sent = append(sent, spend{at: clock.now, cost: Cost(method)})
	}
	for index, first := range sent {
		total := 0
		for _, later := range sent[index:] {
			if later.at.Sub(first.at) < window {
				total += later.cost
			}
		}
		if total > 450 {
			t.Fatalf("%d credits sent within %s of %s", total, window, first.at.Sub(start))
		}
	}
	if len(*waits) == 0 {
		t.Fatal("three 255-credit reads went out without a wait")
	}
}

func TestANamedSuspensionHoldsEveryCallInEitherMode(t *testing.T) {
	for _, cheap := range []bool{false, true} {
		pacer, clock, _ := pacerAt(t)
		pacer.SetPlan(cheap, 500)
		start := clock.now
		pacer.Observe(HeadMethod, errKeyedRefusal)
		if err := pacer.Wait(Reserve(context.Background()), "/protocol.Wallet/BroadcastTransaction"); err != nil {
			t.Fatal(err)
		}
		if held := clock.now.Sub(start); held < 30*time.Second {
			t.Fatalf("cheap %t: a broadcast went out %s into a 30 s suspension", cheap, held)
		}
	}
}

func TestPayoutsReadOnAfterDepositsSpentTheirDay(t *testing.T) {
	pacer, clock, _ := pacerAt(t)
	pacer.SetPlan(true, 500)
	// The deposit side's day, spent to the last credit.
	pacer.dayTokens, pacer.dayAt = 0, clock.now
	before := clock.now
	if err := pacer.Wait(Reserve(context.Background()), InfoByIDMethod); err != nil {
		t.Fatal(err)
	}
	if waited := clock.now.Sub(before); waited > window {
		t.Fatalf("a payout's read waited %s behind the deposits' day", waited)
	}
	before = clock.now
	if err := pacer.Wait(context.Background(), LogsMethod); err != nil {
		t.Fatal(err)
	}
	// At the deposit side's rate, 255 credits take about 8.8 s of the day to come back.
	if waited := clock.now.Sub(before); waited < 5*time.Second {
		t.Fatalf("a deposit read went out %s after the deposit side spent its burst", waited)
	}
}

// On a clock that wakes exactly when asked, every call waits for its credits and takes them: a wait truncated to 0 ns
// would send a call untaken and uncounted, and every call after it free.
func TestACallWokenExactlyOnTimeTakesItsCredits(t *testing.T) {
	for _, held := range []float64{0, 0.5, 1, 77.7, 254.9999} {
		pacer, clock, _ := pacerAt(t)
		pacer.SetPlan(true, 500)
		pacer.dayTokens, pacer.dayAt = held, clock.now
		start := clock.now
		const calls = 20
		for call := range calls {
			if err := pacer.Wait(context.Background(), LogsMethod); err != nil {
				t.Fatal(err)
			}
			if sent := pacer.sent; len(sent) == 0 || !sent[len(sent)-1].at.Equal(clock.now) {
				t.Fatalf("holding %v credits, call %d went out uncounted", held, call+1)
			}
		}
		// The day refills at the deposit side's rate, the balance checks' share being full.
		least := time.Duration((float64(calls*Cost(LogsMethod)) - held - 1) / depositRate * float64(time.Second))
		if took := clock.now.Sub(start); took < least {
			t.Fatalf("holding %v credits, %d calls of %d went out in %s, the day refills them in %s", held, calls,
				Cost(LogsMethod), took, least)
		}
	}
}

func TestOnlyARefusalThatSettlesThePlanIsPassedOn(t *testing.T) {
	pacer, _, _ := pacerAt(t)
	var told []Refusal
	pacer.OnRefusal(func(_ string, refusal Refusal) { told = append(told, refusal) })
	pacer.Observe(HeadMethod, errKeyedRefusal)
	pacer.Observe(LogsMethod, keylessRefusal)
	pacer.Observe(BlockInfosMethod, status.Error(codes.DeadlineExceeded, "context deadline exceeded"))
	pacer.Observe(BlockInfosMethod, errors.New("The user exceeds the frequency limit(1), and the query server is "+
		"suspended for 1 s"))
	if len(told) != 0 {
		t.Fatalf("bursts, a timeout and a limit below cheap reads' were passed on: %+v", told)
	}
	pacer.Observe(BlockInfosMethod, keylessRefusal)
	if len(told) != 1 || told[0].Limit != 300 {
		t.Fatalf("a block's infos refused at 300 a second were passed on as %+v", told)
	}
}

// The balance checks' share is theirs: a scanner that spent its own share takes none of it, and the checks take none
// of the scanner's.
func TestTheBalanceChecksAndTheScannerEachKeepTheirShare(t *testing.T) {
	check := BalanceCheck(context.Background())
	pacer, clock, _ := pacerAt(t)
	pacer.SetPlan(true, 500)
	pacer.dayTokens, pacer.dayAt = 0, clock.now
	before := clock.now
	for range 10 {
		if err := pacer.Wait(check, "/protocol.WalletSolidity/GetAccount"); err != nil {
			t.Fatal(err)
		}
	}
	if waited := clock.now.Sub(before); waited > 3*window {
		t.Fatalf("ten balance reads took %s behind the scanner's spent share", waited)
	}
	before = clock.now
	if err := pacer.Wait(context.Background(), LogsMethod); err != nil {
		t.Fatal(err)
	}
	// At the scanner's share of the day, 255 credits take about 11 s to come back.
	if waited := clock.now.Sub(before); waited < 5*time.Second {
		t.Fatalf("the scanner read went out %s after it spent its share: it took the balance checks'", waited)
	}

	pacer, clock, _ = pacerAt(t)
	pacer.SetPlan(true, 500)
	pacer.dayTokens, pacer.checkTokens, pacer.dayAt = 50_000, 0, clock.now
	if err := pacer.Wait(check, SolidifiedHeadMethod); err != nil {
		t.Fatal(err)
	}
	if pacer.dayTokens < 50_000 {
		t.Fatalf("a balance check on its spent share took the scanner's: %.0f left of 50000", pacer.dayTokens)
	}
}

// A share left full spills its refill into the other: an idle side's credits are the busy side's.
func TestEachShareTakesWhatTheOtherLeaves(t *testing.T) {
	pacer, clock, _ := pacerAt(t)
	pacer.SetPlan(true, 500)
	pacer.dayTokens, pacer.dayAt = 0, clock.now
	before := clock.now
	if err := pacer.Wait(context.Background(), LogsMethod); err != nil {
		t.Fatal(err)
	}
	// At the whole deposit side's rate, 255 credits come back in about 8.8 s; at the scanner's share alone in 11 s.
	if waited := clock.now.Sub(before); waited > 9500*time.Millisecond {
		t.Fatalf("with the balance checks idle the scanner waited %s for 255 credits", waited)
	}

	pacer, clock, _ = pacerAt(t)
	pacer.SetPlan(true, 500)
	pacer.checkTokens, pacer.dayAt = 0, clock.now
	before = clock.now
	if err := pacer.Wait(BalanceCheck(context.Background()), SolidifiedHeadMethod); err != nil {
		t.Fatal(err)
	}
	// About 2.8 s at the deposit side's rate, 13.8 s at the checks' share alone.
	if waited := clock.now.Sub(before); waited > 4*time.Second {
		t.Fatalf("with the scanner idle a balance check waited %s for 80 credits", waited)
	}
}

// A balance read leaves its share the head read that closes its run, so a run never waits for credits at its end.
func TestABalanceReadLeavesItsShareTheClosingHead(t *testing.T) {
	check := BalanceCheck(context.Background())
	pacer, clock, _ := pacerAt(t)
	pacer.SetPlan(true, 500)
	pacer.dayTokens, pacer.checkTokens, pacer.dayAt = 50_000, 160, clock.now
	for read, wantWait := range []bool{false, true} {
		before := clock.now
		if err := pacer.Wait(check, "/protocol.WalletSolidity/TriggerConstantContract"); err != nil {
			t.Fatal(err)
		}
		if waited := clock.now.Sub(before) > 0; waited != wantWait {
			t.Fatalf("balance read %d waited %s, want a wait %t: each leaves a head's credits", read+1,
				clock.now.Sub(before), wantWait)
		}
	}
	before := clock.now
	if err := pacer.Wait(check, SolidifiedHeadMethod); err != nil {
		t.Fatal(err)
	}
	if waited := clock.now.Sub(before); waited != 0 {
		t.Fatalf("the closing head waited %s after the balance reads", waited)
	}
}

// The balance checks' calls cost what TronGrid's table names, read 2026-12-16, never the unknown method's 300.
func TestTheBalanceChecksCallsCostWhatTheTableNames(t *testing.T) {
	for _, method := range []string{SolidifiedHeadMethod, "/protocol.WalletSolidity/GetAccount",
		"/protocol.WalletSolidity/TriggerConstantContract"} {
		if cost := Cost(method); cost != 80 {
			t.Errorf("%s costs %d, TronGrid charges 80", method, cost)
		}
	}
}

// The balance checks run each minute between two reads of the head: their share pays both and a balance at least, or
// beside a busy scanner a run would read nothing and a gap would stay unseen.
func TestTheBalanceChecksShareOfAMinutePaysAReadBetweenTwoHeads(t *testing.T) {
	run := 2*Cost(SolidifiedHeadMethod) + Cost("/protocol.WalletSolidity/TriggerConstantContract")
	if minute := BalanceCheckCredits / (24 * 60); minute < run {
		t.Fatalf("the balance checks' share is %d credits a minute, and a run of one read costs %d", minute, run)
	}
}
