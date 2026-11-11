package evm

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// Each row carries its call data, a few cents of BSC gas for megabytes: a page past 32 MiB was cut, read as
// malformed, and spent the wallet's attempts. It fails the wallet at once, by name.
func TestATxListPagePastTheCeilingFailsTheWalletByName(t *testing.T) {
	chain := newNodeChain(t)
	calldata := "0x" + strings.Repeat("00", 7<<20)
	adapter, _ := testAdapter(t, chain, StreamTxList, 10, nativeSnapshot(),
		func(w http.ResponseWriter, _ *http.Request) {
			rows := make([]string, 0, 5)
			for index := range 5 {
				rows = append(rows, fmt.Sprintf(`{"blockNumber":"99","hash":"0x%064x","input":%q}`, index+1, calldata))
			}
			writeEnvelope(w, "["+strings.Join(rows, ",")+"]")
		})

	_, err := adapter.FetchPage(context.Background(), testJob(t, chain, StreamTxList))
	if safe := safeFailure(t, err); safe.Retryable || safe.Code != "history_evm_response_too_large" {
		t.Fatalf("got %+v, want a permanent history_evm_response_too_large", safe)
	}
}

// Rows past the page are refused before they decode, as the same page would be on every attempt.
func TestATxListPageLongerThanAskedFailsTheWalletByName(t *testing.T) {
	chain := newNodeChain(t)
	adapter, _ := testAdapter(t, chain, StreamTxList, 10, nativeSnapshot(),
		func(w http.ResponseWriter, _ *http.Request) {
			writeEnvelope(w, "["+strings.TrimSuffix(strings.Repeat(`{"blockNumber":"99"},`, 11), ",")+"]")
		})

	_, err := adapter.FetchPage(context.Background(), testJob(t, chain, StreamTxList))
	if safe := safeFailure(t, err); safe.Retryable || safe.Code != "history_evm_response_too_large" {
		t.Fatalf("got %+v, want a permanent history_evm_response_too_large", safe)
	}
}
