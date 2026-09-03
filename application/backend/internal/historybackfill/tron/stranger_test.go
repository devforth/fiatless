package tron

import (
	"context"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/scan"
	chaintron "fiatless/internal/chainsync/tron"
	"fiatless/internal/historybackfill"
	tronaddress "fiatless/pkg/blockchains/tron/address"
)

// TestAStrangersMalformedObservationDoesNotFailTheWallet is the P1 regression
// for the decode-before-filter defect: a block Tronscan named for this wallet
// carries everyone's transactions, and one stranger's undecodable transaction
// used to write history_sync_status='failed' on a wallet it never touched.
func TestAStrangersMalformedObservationDoesNotFailTheWallet(t *testing.T) {
	stranger := transferObservation(otherAddress, thirdAddress, "not-a-number")
	stranger.TxHash = "0x" + repeat("ef", 32)
	ours := transferObservation(otherAddress, walletAddress, "5000000")
	discovery := &stubDiscovery{trx: map[int][]int64{0: {900}}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{
		900: {
			Position: 900, Hash: "0x" + repeat("11", 32), BlockTime: time.Now().UTC(),
			Observations: []chaintron.Observation{stranger, ours},
		},
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, blocks, nil)

	page, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	if err != nil {
		t.Fatalf("a stranger's malformed transaction failed the wallet: %v", err)
	}
	batch, ok := page.Payload.(canonical.Batch)
	if !ok || len(batch.Transactions) != 1 || batch.Transactions[0].TxHash != ours.TxHash {
		t.Fatalf("imported %+v, want exactly this wallet's transaction", page.Payload)
	}
}

// TestAMalformedObservationNamingTheWalletFailsPermanently is the other half:
// the skip above must not swallow this wallet's own undecodable transaction,
// which would import its history as silently incomplete.
func TestAMalformedObservationNamingTheWalletFailsPermanently(t *testing.T) {
	broken := transferObservation(otherAddress, walletAddress, "not-a-number")
	discovery := &stubDiscovery{trx: map[int][]int64{0: {900}}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{
		900: {
			Position: 900, Hash: "0x" + repeat("11", 32), BlockTime: time.Now().UTC(),
			Observations: []chaintron.Observation{broken},
		},
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, blocks, nil)

	_, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || safe.Retryable || safe.Code != "history_tron_malformed_observation" {
		t.Fatalf("got %v, want a permanent history_tron_malformed_observation", err)
	}
}

// TestObservationNamesTheWalletInEverySpelling pins the raw relevance check to
// every place the decoder could attribute an effect: sender, recipient in hex
// or base58check, and a TRC-20 Transfer topic.
func TestObservationNamesTheWalletInEverySpelling(t *testing.T) {
	parsed, err := tronaddress.NewTronAddressFromBase58(walletAddress)
	if err != nil {
		t.Fatalf("parse the wallet: %v", err)
	}
	raw := parsed.Bytes()
	topic := "0x" + strings.Repeat("00", 12) + hex.EncodeToString(raw[len(raw)-20:])
	recipient := func(to string) *string { return &to }
	tests := []struct {
		name        string
		observation chaintron.Observation
		names       bool
	}{
		{"sender", chaintron.Observation{From: walletAddress, To: recipient(otherAddress)}, true},
		{"recipient base58", chaintron.Observation{From: otherAddress, To: recipient(walletAddress)}, true},
		{"recipient hex", chaintron.Observation{From: otherAddress, To: recipient(parsed.Hex())}, true},
		{"transfer topic", chaintron.Observation{From: otherAddress, Logs: []chaintron.LogObservation{{
			Topics: []string{chaintron.TRC20TransferTopic, topic, topic},
		}}}, true},
		{"unreadable sender counts", chaintron.Observation{From: "not an address", To: recipient(otherAddress)}, true},
		{"strangers only", chaintron.Observation{From: otherAddress, To: recipient(thirdAddress)}, false},
	}
	for _, test := range tests {
		if got := observationNames(test.observation, walletAddress); got != test.names {
			t.Errorf("%s: observationNames = %v, want %v", test.name, got, test.names)
		}
	}
}
