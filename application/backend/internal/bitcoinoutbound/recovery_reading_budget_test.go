package bitcoinoutbound

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"
)

// Answers this many pages a reading, then holds until the reading's deadline cuts it: a slow node over a large treasury.
type pagingMempoolNode struct {
	mempoolNode
	pages, answered int
}

func (n *pagingMempoolNode) MempoolSpenders(ctx context.Context, outpoints []Outpoint) ([]string, error) {
	if n.answered == n.pages {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	n.answered++
	return n.mempoolNode.MempoolSpenders(ctx, outpoints)
}

// The recovery's mempool reading takes its share of the payout lane's cycle, at most half of what is left of it: a
// treasury too large to read in that is read on across cycles from the last page read, each coin asked once, and the
// reading is recorded when the last page is; a stranger's spender found after a resumption still keeps the recovery
// open, and the next reading starts at the top.
func TestARecoveryMempoolReadingItsShareCutsReadsOnNextCycle(t *testing.T) {
	coins := 5 * mempoolReadingPage
	f := newOutboundFixture(t)
	ctx := context.Background()
	f.treasuryCoins(t, coins)
	if _, err := ops.BeginRecovery(ctx, f.db, ops.BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
	f.ingest(t)
	f.pastTheRecoveryWindow(t)
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	node := &pagingMempoolNode{pages: 2}
	worker := f.worker(t, node, &stubFees{rate: 10})
	readings := func() string { return f.scalar(t, `SELECT count(tip_hash)::text FROM recovery_send_readings`) }
	cycle := func() time.Duration {
		t.Helper()
		node.answered = 0
		run, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		worker.readRecoveryMempool(run)
		deadline, _ := run.Deadline()
		return time.Until(deadline)
	}
	for read, asked := range []int{2, 4} {
		left := cycle()
		if node.asked != asked*mempoolReadingPage || readings() != "0" || left < 500*time.Millisecond ||
			!strings.Contains(logs.String(), "used its share of the cycle; the next cycle reads on from where it stopped") {
			t.Fatalf("cycle %d: %d coins asked, %s readings, %s of the cycle left, logged %q", read+1, node.asked,
				readings(), left, logs.String())
		}
	}
	cycle()
	if node.asked != coins || readings() != "1" {
		t.Fatalf("the third cycle: %d of %d coins asked, %s readings", node.asked, coins, readings())
	}

	// A stranger spends a coin of the fourth page: found once the reading reads on to it, and the next starts over.
	mustExec(t, f.db, `DELETE FROM recovery_send_readings`)
	fourth := f.scalar(t, `SELECT txid || ':' || vout FROM bitcoin_utxos WHERE address = ?
		ORDER BY amount_sat DESC, id OFFSET ? LIMIT 1`, f.treasury, 3*mempoolReadingPage+7)
	stranger := strings.Repeat("e2", 32)
	node.spenders, node.asked = map[string]string{fourth: stranger}, 0
	cycle()
	cycle()
	cycle()
	if node.asked != coins || readings() != "0" ||
		!strings.Contains(logs.String(), "txid="+stranger) {
		t.Fatalf("a stranger in the fourth page: %d coins asked, %s readings, logged %q", node.asked, readings(),
			logs.String())
	}
	node.asked = 0
	cycle()
	if node.asked != 2*mempoolReadingPage {
		t.Fatalf("the reading after the stranger asked %d coins, want it to start at the top", node.asked)
	}
}
