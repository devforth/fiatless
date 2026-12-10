package scan

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
)

// A testnet reset leaves the network halted with the reset node's lower head as its observed head (an XRPL Testnet
// reset: 159,187 under a checkpoint of 22,614,753): the next start composes it halted, scanning nothing, and starting
// it over anchors at the node's head, from where it scans on.
func TestAHaltedNetworkComposesAtItsNextStartAndStartsOverFromTheNodesHead(t *testing.T) {
	ctx := context.Background()
	fixture := scannedToTen(t)
	fixture.source.setHeads(3, testHash(0xdead))
	if _, err := fixture.scanner.RunOnce(ctx); !errors.Is(err, ErrHalted) {
		t.Fatalf("a node reset below the checkpoint = %v, want the halt", err)
	}
	halted := fixture.checkpoint(t)
	if halted.HaltReason == nil || *halted.HaltReason != NodeHeadBelowCheckpoint || halted.ObservedPosition == nil ||
		*halted.ObservedPosition != 3 || halted.NextPosition != 11 {
		t.Fatalf("premise: the halt keeps the reset node's head 3 under next position 11, got %+v", halted)
	}

	// The next start provisions every network it composes, this one as it stands.
	restarted := fixture.replacementScanner(t, "scanner-b", fixture.writer)
	results, err := ProvisionAll(ctx, restarted)
	if err != nil {
		t.Fatalf("the halted network did not compose at its next start: %v", err)
	}
	assertProvisionResult(t, results[0], 10)
	if _, err := restarted.RunOnce(ctx); !errors.Is(err, ErrHalted) {
		t.Fatalf("a halted network's scan at its next start = %v, want the halt", err)
	}
	if after := fixture.checkpoint(t); after.HaltedAt == nil || after.NextPosition != 11 || after.Version != halted.Version {
		t.Fatalf("composing it moved the halted checkpoint: %+v", after)
	}

	// Started over (the door's purge): the start after it anchors at the reset node's head and scans on.
	var removed string
	if err := fixture.db.Raw(`SELECT public.purge_network_data(?, true)::text`, fixture.blockchainID).
		Scan(&removed).Error; err != nil {
		t.Fatalf("start the network over: %v", err)
	}
	head := Head{Position: 5, Hash: testHash(0xd005)}
	fixture.source.mu.Lock()
	fixture.source.heads = Heads{Observed: head, Safe: &head, Finalized: &head, ObservedAt: halted.UpdatedAt}
	fixture.source.blocks[5] = emptyBlock(5, head.Hash, testHash(0xd004))
	fixture.source.blocks[6] = emptyBlock(6, testHash(0xd006), head.Hash)
	fixture.source.mu.Unlock()
	again := fixture.replacementScanner(t, "scanner-c", fixture.writer)
	results, err = ProvisionAll(ctx, again)
	if err != nil {
		t.Fatalf("the network started over did not compose: %v", err)
	}
	assertProvisionResult(t, results[0], 5)
	fixture.source.setHeads(6, testHash(0xd006))
	if _, err := again.RunOnce(ctx); err != nil {
		t.Fatalf("the first scan after starting over: %v", err)
	}
	var positions []int64
	if err := fixture.db.Model(&models.ChainBlock{}).Where("blockchain_id = ?", fixture.blockchainID).
		Order("position").Pluck("position", &positions).Error; err != nil {
		t.Fatal(err)
	}
	if len(positions) != 2 || positions[0] != 5 || positions[1] != 6 {
		t.Fatalf("blocks after starting over: %v, want the node's head 5 and the next block 6", positions)
	}
}

// Without a halt, an observed head under the anchor is a broken checkpoint: the network still refuses to compose.
func TestAnUnhaltedCheckpointUnderItsAnchorStillRefusesToCompose(t *testing.T) {
	fixture := scannedToTen(t)
	if err := fixture.db.Exec(`UPDATE chain_sync_checkpoints SET observed_position = 3 WHERE blockchain_id = ?`,
		fixture.blockchainID).Error; err != nil {
		t.Fatal(err)
	}
	_, err := ProvisionAll(context.Background(), fixture.replacementScanner(t, "scanner-b", fixture.writer))
	if !errors.Is(err, ErrInvalidConfiguration) || !strings.Contains(err.Error(), "no valid H/H+1 anchor") {
		t.Fatalf("an unhalted checkpoint under its anchor composed: %v", err)
	}
}

// A network whose checkpoint reached block 10 on a node at 10, with the rewind depth 2.
func scannedToTen(t *testing.T) scannerFixture {
	t.Helper()
	fixture := newScannerFixture(t, 2, nil)
	for position := uint64(2); position <= 10; position++ {
		fixture.source.setBlock(emptyBlock(position, testHash(int(position)), testHash(int(position)-1)))
		fixture.source.setHeads(position, testHash(int(position)))
		if _, err := fixture.scanner.RunOnce(context.Background()); err != nil {
			t.Fatalf("scan block %d: %v", position, err)
		}
	}
	return fixture
}
