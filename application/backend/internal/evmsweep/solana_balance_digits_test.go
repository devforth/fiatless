package evmsweep

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fiatless/internal/solanaoutbound"

	"github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/token"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
)

// A node's token balance of a million digits took seconds of a core to parse, and its error quoted all of it
// (PROV-44): a u64 has 20 digits, so a longer one is refused before it parses.
func TestALongTokenBalanceIsRefusedBeforeItParses(t *testing.T) {
	ctx := context.Background()
	owner, mint := solana.NewWallet().PublicKey(), solana.NewWallet().PublicKey()
	for amount, valid := range map[string]bool{
		"18446744073709551615": true, "184467440737095516150": false, strings.Repeat("7", 1<<20): false,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var request struct {
				ID json.RawMessage `json:"id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&request)
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"context":{"slot":1},"value":`+
				`{"amount":"%s","decimals":6,"uiAmountString":"1"}}}`, request.ID, amount)
		}))
		outbound, err := solanaoutbound.NewNodeRPC(accountInfoRPC{account: solanaTokenAccount(mint, owner, token.Initialized)}, "")
		if err != nil {
			t.Fatal(err)
		}
		node := &SolanaSweepNode{client: solanarpc.New(server.URL), outbound: outbound,
			commitment: solanarpc.CommitmentFinalized}
		started := time.Now()
		balance, err := node.SPLBalanceAtHead(ctx, owner.String(), mint.String())
		took := time.Since(started)
		server.Close()
		if valid {
			if err != nil || balance.String() != amount {
				t.Fatalf("the u64 maximum read %v, %v", balance, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), "u64") || len(err.Error()) > 200 || took > time.Second {
			t.Fatalf("a %d-digit balance = %.200v (%d bytes) after %s, want it refused at once, quoting a little",
				len(amount), err, len(fmt.Sprint(err)), took)
		}
	}
}
