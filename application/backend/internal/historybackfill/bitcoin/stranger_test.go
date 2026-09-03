package bitcoin

import (
	"context"
	"errors"
	"testing"
	"time"

	chainbitcoin "fiatless/internal/chainsync/bitcoin"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/historybackfill"
)

// TestAStrangersMalformedObservationDoesNotFailTheWallet: a block the index
// named for this wallet carries everyone's transactions, and one stranger's
// undecodable transaction used to fail the wallet permanently.
func TestAStrangersMalformedObservationDoesNotFailTheWallet(t *testing.T) {
	stranger := chainbitcoin.Observation{
		TxID: testHash(7), TransactionIndex: 2,
		BlockHash: "0x" + testHash(144), BlockNumber: 900,
		BlockTime: time.Unix(1700000000, 0).UTC(),
		Inputs: []chainbitcoin.Input{{
			PrevTxID: testHash(60), PrevVout: 0, Address: foreignAddress, ValueSat: 900_000,
		}},
		// No outputs: a truncated observation the decoder refuses.
	}
	discovery := &stubDiscovery{claimed: 1, tip: 2000, pages: []DiscoveryPage{{
		Transactions: []DiscoveredTransaction{{TxID: testHash(1), Height: 900, Confirmed: true}},
		Exhausted:    true,
	}}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainbitcoin.Observation]{
		900: blockWith(900, deposit(900, 1, 700_000), stranger),
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, blocks)

	page, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	if err != nil {
		t.Fatalf("a stranger's malformed transaction failed the wallet: %v", err)
	}
	if batch := batchOf(t, page); len(batch.Transactions) != 1 || batch.Transactions[0].TxHash != "0x"+testHash(1) {
		t.Fatalf("imported %+v, want exactly this wallet's deposit", batch.Transactions)
	}
}

// TestAMalformedObservationNamingTheWalletFailsPermanently: the skip must not
// swallow this wallet's own undecodable transaction — here a spend of its coin
// with no outputs, which is precisely the shape that would otherwise leave the
// wallet appearing to hold money the chain already took.
func TestAMalformedObservationNamingTheWalletFailsPermanently(t *testing.T) {
	broken := spend(900, 2, 1, 500_000)
	broken.Outputs = nil
	discovery := &stubDiscovery{claimed: 1, tip: 2000, pages: []DiscoveryPage{{
		Transactions: []DiscoveredTransaction{{TxID: testHash(2), Height: 900, Confirmed: true}},
		Exhausted:    true,
	}}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainbitcoin.Observation]{
		900: blockWith(900, broken),
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, blocks)

	_, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || safe.Retryable || safe.Code != "history_bitcoin_malformed_observation" {
		t.Fatalf("got %v, want a permanent history_bitcoin_malformed_observation", err)
	}
}

// TestObservationNamesTheWalletOnEitherSide pins the raw relevance check to
// both places the decoder attributes an effect: a spent input and a created
// output.
func TestObservationNamesTheWalletOnEitherSide(t *testing.T) {
	tests := []struct {
		name        string
		observation chainbitcoin.Observation
		names       bool
	}{
		{"spent input", chainbitcoin.Observation{
			Inputs:  []chainbitcoin.Input{{Address: walletAddress}},
			Outputs: []chainbitcoin.Output{{Address: foreignAddress}},
		}, true},
		{"created output", chainbitcoin.Observation{
			Inputs:  []chainbitcoin.Input{{Address: foreignAddress}},
			Outputs: []chainbitcoin.Output{{Address: walletAddress}},
		}, true},
		{"strangers only", chainbitcoin.Observation{
			Inputs:  []chainbitcoin.Input{{Address: foreignAddress}},
			Outputs: []chainbitcoin.Output{{Address: treasuryAddress}},
		}, false},
	}
	for _, test := range tests {
		if got := observationNames(test.observation, walletAddress); got != test.names {
			t.Errorf("%s: observationNames = %v, want %v", test.name, got, test.names)
		}
	}
}
