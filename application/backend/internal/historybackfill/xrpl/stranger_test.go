package xrpl

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/scan"
	chainxrpl "fiatless/internal/chainsync/xrpl"
	"fiatless/internal/historybackfill"
)

func ledgerWith(observations ...chainxrpl.Observation) *stubLedgers {
	return &stubLedgers{ledgers: map[uint64]scan.BlockEnvelope[chainxrpl.Observation]{
		900: {
			Position: 900, Hash: "0x" + strings.ToLower(testHash(9)), BlockTime: time.Now().UTC(),
			Observations: observations,
		},
	}}
}

// TestAStrangersMalformedObservationDoesNotFailTheWallet: a ledger named for
// this account carries everyone's transactions, and one stranger's undecodable
// transaction used to fail the wallet permanently.
func TestAStrangersMalformedObservationDoesNotFailTheWallet(t *testing.T) {
	stranger := payment(900, otherAddress, thirdAddress, 0x22)
	stranger.AffectedNodes[1].Balance = nil
	ours := payment(900, otherAddress, walletAddress, 0x21)
	discovery := &stubDiscovery{pages: []DiscoveryPage{{Ledgers: []int64{900}}}}
	adapter, blockchainID := newTestAdapter(t, discovery, ledgerWith(stranger, ours))

	page, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	if err != nil {
		t.Fatalf("a stranger's malformed transaction failed the wallet: %v", err)
	}
	batch, ok := page.Payload.(canonical.Batch)
	if !ok || len(batch.Transactions) != 1 {
		t.Fatalf("imported %+v, want exactly this wallet's transaction", page.Payload)
	}
}

// TestAMalformedObservationNamingTheWalletFailsPermanently: the skip must not
// swallow this wallet's own undecodable transaction.
func TestAMalformedObservationNamingTheWalletFailsPermanently(t *testing.T) {
	broken := payment(900, otherAddress, walletAddress, 0x21)
	broken.AffectedNodes[1].Balance = nil
	discovery := &stubDiscovery{pages: []DiscoveryPage{{Ledgers: []int64{900}}}}
	adapter, blockchainID := newTestAdapter(t, discovery, ledgerWith(broken))

	_, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || safe.Retryable || safe.Code != "history_xrpl_malformed_observation" {
		t.Fatalf("got %v, want a permanent history_xrpl_malformed_observation", err)
	}
}

// TestObservationNamesTheWalletInEveryField pins the raw relevance check to
// every place the decoder could attribute an effect.
func TestObservationNamesTheWalletInEveryField(t *testing.T) {
	destination := walletAddress
	tests := []struct {
		name        string
		observation chainxrpl.Observation
		names       bool
	}{
		{"signer", chainxrpl.Observation{Account: walletAddress}, true},
		{"destination", chainxrpl.Observation{Account: otherAddress, Destination: &destination}, true},
		{"affected account root", chainxrpl.Observation{Account: otherAddress,
			AffectedNodes: []chainxrpl.AffectedNode{{Account: walletAddress}}}, true},
		{"trust line side", chainxrpl.Observation{Account: otherAddress,
			AffectedNodes: []chainxrpl.AffectedNode{{LowAccount: thirdAddress, HighAccount: walletAddress}}}, true},
		{"strangers only", chainxrpl.Observation{Account: otherAddress,
			AffectedNodes: []chainxrpl.AffectedNode{{Account: thirdAddress}}}, false},
	}
	for _, test := range tests {
		if got := observationNames(test.observation, walletAddress); got != test.names {
			t.Errorf("%s: observationNames = %v, want %v", test.name, got, test.names)
		}
	}
}
