package ops

import (
	"testing"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A block whose answer passes the EVM client's ceiling is one no node the client can read serves: the same door, on
// the same archive proof, moves the scanner past it.
func TestReanchorMovesAScannerWaitingOnAnAnswerPastTheCeiling(t *testing.T) {
	f := seedReanchor(t)
	testutil.MustExec(t, f.db, `UPDATE chain_sync_checkpoints SET last_error = ? WHERE id = ?`,
		chainevm.NodeResponseTooLarge, f.checkpoint)
	result, err := f.reanchor(t, f.db, reanchorAnchor, f.chain.ArchiveURL())
	if err != nil || result.WaitedOn != chainevm.NodeResponseTooLarge {
		t.Fatalf("re-anchor of a scanner waiting on %s = %+v, %v", chainevm.NodeResponseTooLarge, result, err)
	}
	if state := f.state(t); state.NextPosition != reanchorAnchor+1 || state.LastError != nil {
		t.Fatalf("checkpoint after the re-anchor = %+v", state)
	}
}
