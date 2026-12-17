package tron

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"
)

func readFailureReason(err error) string {
	if named, ok := errors.AsType[*scan.ReadFailure](err); ok {
		return named.Reason
	}
	return ""
}

// Nile's answers byte for byte, through the scanner's read and the history lane's.
func TestRealBlockAnswersStillReadUnderTheListChecks(t *testing.T) {
	block, infos := nileWireAnswers(t)
	source := nileSource(t, block, infos, RPCSourceConfig{})
	for name, read := range map[string]func(context.Context, uint64) (scan.BlockEnvelope[Observation], error){
		"the scanner": source.Block, "the history lane": source.History().Block,
	} {
		envelope, err := read(context.Background(), nileWireBlock)
		if err != nil || len(envelope.Observations) != 13 {
			t.Fatalf("%s read %d observations, err %v; want all 13", name, len(envelope.Observations), err)
		}
	}
}

// Only txTrieRoot binds the lists to the header: each list a header cannot carry is refused by name, on
// either read.
func TestListsTheHeaderCannotCarryAreRefusedByName(t *testing.T) {
	listed := transferTransaction(t, 0x31, 0x11, 0x22, 2_500_000)
	emptied := testBlock(7, 7, 6, listed)
	emptied.Transactions = nil
	unrooted := testBlock(7, 7, 6, listed)
	unrooted.BlockHeader.RawData.TxTrieRoot = make([]byte, 32)
	rootless := testBlock(7, 7, 6, listed)
	rootless.BlockHeader.RawData.TxTrieRoot = nil
	for name, test := range map[string]struct {
		block  *api.BlockExtention
		infos  []*core.TransactionInfo
		reason string
	}{
		"an info of a transaction the block does not list": {testBlock(7, 7, 6, listed),
			[]*core.TransactionInfo{successInfo(0x31, 1100), successInfo(0x32, 1100)}, NodeInfoUnlisted},
		"an info under an emptied body": {emptied, []*core.TransactionInfo{successInfo(0x31, 1100)}, NodeListUnrooted},
		"no transactions under a root":  {emptied, nil, NodeListUnrooted},
		"transactions under the zero root": {unrooted,
			[]*core.TransactionInfo{successInfo(0x31, 1100)}, NodeListUnrooted},
		"transactions under no root": {rootless, []*core.TransactionInfo{successInfo(0x31, 1100)}, NodeListUnrooted},
	} {
		source := newTestSource(t, &fakeTronRPC{
			blocks: map[int64]*api.BlockExtention{7: test.block},
			infos:  map[int64][]*core.TransactionInfo{7: test.infos},
		})
		for read, block := range map[string]func(context.Context, uint64) (scan.BlockEnvelope[Observation], error){
			"scanner": source.Block, "history": source.History().Block,
		} {
			if _, err := block(context.Background(), 7); readFailureReason(err) != test.reason {
				t.Fatalf("%s, %s read: %v, want %s", name, read, err, test.reason)
			}
		}
	}
	// An empty block under the zero root reads as empty.
	source := newTestSource(t, &fakeTronRPC{blocks: map[int64]*api.BlockExtention{7: testBlock(7, 7, 6)}})
	if envelope, err := source.Block(context.Background(), 7); err != nil || len(envelope.Observations) != 0 {
		t.Fatalf("an empty block = %d observations, err %v", len(envelope.Observations), err)
	}
}

// java-tron lists only the infos it stored (Manager.getTransactionInfoByBlockNum), which is none for a block it
// applied with storage.transHistory.switch off. At the head that is the node's setting, named; on a history read it
// may be a block applied before the switch came on, so it is refused as before, unnamed: read without its info, an old
// payment out of the wallet would post its credit side alone.
func TestAShortInfoListIsTheNodesSettingOnlyAtTheHead(t *testing.T) {
	block := testBlock(8, 8, 7, transferTransaction(t, 0x41, 0x11, 0x22, 1), transferTransaction(t, 0x42, 0x22, 0x11, 1))
	source := newTestSource(t, &fakeTronRPC{
		blocks: map[int64]*api.BlockExtention{8: block},
		infos:  map[int64][]*core.TransactionInfo{8: {successInfo(0x41, 1100)}},
	})
	_, err := source.Block(context.Background(), 8)
	if readFailureReason(err) != NodeInfosUnkept || !strings.Contains(err.Error(), "storage.transHistory.switch") {
		t.Fatalf("a short list at the head = %v, want %s naming storage.transHistory.switch", err, NodeInfosUnkept)
	}
	_, err = source.History().Block(context.Background(), 8)
	if err == nil || readFailureReason(err) != "" || !strings.Contains(err.Error(), "has no transaction info") {
		t.Fatalf("a short list on a history read = %v, want the unnamed refusal it always had", err)
	}
}
