package solana

import (
	"context"
	"errors"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/scan"
	chainsolana "fiatless/internal/chainsync/solana"
	"fiatless/internal/historybackfill"
	"fiatless/internal/solanaoutbound"
)

func slotWith(observations ...chainsolana.Observation) *stubBlocks {
	return &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainsolana.Observation]{
		900: {
			Position: 900, Hash: blockhash(0x11), BlockTime: time.Now().UTC(),
			Observations: observations,
		},
	}}
}

// TestAStrangersMalformedObservationDoesNotFailTheWallet: a slot named for
// this wallet carries everyone's transactions, and one stranger's undecodable
// transaction used to fail the wallet permanently.
func TestAStrangersMalformedObservationDoesNotFailTheWallet(t *testing.T) {
	stranger := transferObservation(900, otherAddress, thirdAddress, 0x22)
	stranger.PostBalances = stranger.PostBalances[:1]
	ours := transferObservation(900, otherAddress, walletAddress, 0x21)
	discovery := &stubDiscovery{pages: map[string][]DiscoveryPage{
		walletAddress: {{Slots: []int64{900}, Exhausted: true}},
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, slotWith(stranger, ours), nil)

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
	broken := transferObservation(900, otherAddress, walletAddress, 0x21)
	broken.PostBalances = broken.PostBalances[:1]
	discovery := &stubDiscovery{pages: map[string][]DiscoveryPage{
		walletAddress: {{Slots: []int64{900}, Exhausted: true}},
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, slotWith(broken), nil)

	_, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || safe.Retryable || safe.Code != "history_solana_malformed_observation" {
		t.Fatalf("got %v, want a permanent history_solana_malformed_observation", err)
	}
}

// TestObservationNamesTheWalletOrItsTokenAccounts pins the raw relevance check
// to every place the decoder could attribute an effect: an account key, a
// token balance owner, and the associated token account the SPL walk is keyed
// on — whose owner old ledger data omits.
func TestObservationNamesTheWalletOrItsTokenAccounts(t *testing.T) {
	tokenAccount, err := solanaoutbound.AssociatedTokenAccount(walletAddress, usdcMint)
	if err != nil {
		t.Fatalf("derive the token account: %v", err)
	}
	watched := []string{walletAddress, tokenAccount}
	owner := walletAddress
	tests := []struct {
		name        string
		observation chainsolana.Observation
		names       bool
	}{
		{"account key", chainsolana.Observation{AccountKeys: []string{otherAddress, walletAddress}}, true},
		{"token balance owner", chainsolana.Observation{
			AccountKeys:       []string{otherAddress, thirdAddress},
			PostTokenBalances: []chainsolana.TokenBalance{{Owner: &owner}},
		}, true},
		{"token account without an owner", chainsolana.Observation{
			AccountKeys: []string{otherAddress, tokenAccount},
		}, true},
		{"unreadable key counts", chainsolana.Observation{AccountKeys: []string{"not base58!"}}, true},
		{"strangers only", chainsolana.Observation{AccountKeys: []string{otherAddress, thirdAddress}}, false},
	}
	for _, test := range tests {
		if got := observationNames(test.observation, watched); got != test.names {
			t.Errorf("%s: observationNames = %v, want %v", test.name, got, test.names)
		}
	}
}
