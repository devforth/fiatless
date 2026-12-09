package chains

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan/scantest"
	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"
	solanaruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/solana/runtime"
	"github.com/devforth/fiatless/application/backend/internal/config"

	solanago "github.com/gagliardetto/solana-go"
)

// The history lane reads the live scanner's blocks, so it must skip what the operator passed or wait on it forever.
func TestTheSolanaHistorySourceTakesTheLiveScannersPass(t *testing.T) {
	t.Parallel()
	stranger, payer := solanago.Signature{0x31}, solanago.PublicKey{0x41}
	blockhash := solanago.Hash{0x51}
	transaction := func(signature solanago.Signature, key string) string {
		return `{"transaction":{"signatures":["` + signature.String() + `"],"accountKeys":[{"pubkey":"` + key +
			`","signer":true,"source":"transaction","writable":true}]},"meta":{"err":null,"fee":5000,` +
			`"preBalances":[10000],"postBalances":[5000],"preTokenBalances":[],"postTokenBalances":[],` +
			`"status":{"Ok":null}},"version":"legacy"}`
	}
	block := `{"blockHeight":10,"blockTime":1700000000,"parentSlot":99,"blockhash":"` + blockhash.String() +
		`","previousBlockhash":"` + solanago.Hash{0x50}.String() + `","transactions":[` +
		transaction(stranger, "not-a-key") + "," + transaction(solanago.Signature{0x32}, payer.String()) + `]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if json.Unmarshal(body, &request) != nil || request.Method != "getBlock" {
			http.Error(w, "only getBlock", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":`+string(request.ID)+`,"result":`+block+`}`)
	}))
	defer server.Close()

	read := func(pass string) (scan.BlockEnvelope[chainsolana.Observation], error) {
		t.Helper()
		chain := &solanaChain{cfg: solanaConfig{
			Mode: config.ModeTestnet, NodeUrl: server.URL,
			Canonical: solanaruntime.Config{PassUnreadable: pass},
		}}
		_, blocks, err := chain.historySources()
		if err != nil {
			return scan.BlockEnvelope[chainsolana.Observation]{}, err
		}
		return scantest.Collect[chainsolana.Observation](context.Background(), blocks, 100)
	}

	var named *scan.ReadFailure
	if _, err := read(""); !errors.As(err, &named) || named.Reason != chainsolana.TransactionUnreadable {
		t.Fatalf("history read without a pass = %v, want %s", err, chainsolana.TransactionUnreadable)
	}
	envelope, err := read(stranger.String() + "@" + blockhash.String())
	if err != nil || len(envelope.Observations) != 1 || envelope.Observations[0].AccountKeys[0] != payer.String() {
		t.Fatalf("history read with the pass = %+v, %v; want the readable transaction alone", envelope.Observations, err)
	}
	if _, err := read(stranger.String()); err == nil || !strings.Contains(err.Error(), "SOLANA_CANONICAL_PASS_UNREADABLE") {
		t.Fatalf("a malformed pass = %v, want the setting named", err)
	}
}
