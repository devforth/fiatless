package evmsweep

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/solanaoutbound"
	solanaclient "fiatless/pkg/blockchains/solana/client"

	"github.com/gagliardetto/solana-go"
)

// A getTokenAccountsByOwner answer of count accounts of owner's mint, the first holding first, the rest one unit
// each, generated as it is written; foreign names one account under another owner.
func tokenAccountsAnswer(owner, mint solana.PublicKey, count int, first uint64, foreign bool) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","result":{"context":{"slot":900},"value":[`)
		data := make([]byte, 165)
		copy(data, mint[:])
		for index := range count {
			holder, amount := owner, uint64(1)
			if index == 0 {
				amount = first
			}
			if foreign && index == count-1 {
				holder = solana.PublicKey{7}
			}
			copy(data[32:], holder[:])
			binary.LittleEndian.PutUint64(data[64:], amount)
			data[108] = 1 // initialized
			separator := ","
			if index == 0 {
				separator = ""
			}
			var key solana.PublicKey
			binary.BigEndian.PutUint64(key[24:], uint64(index+1))
			_, _ = fmt.Fprintf(w, `%s{"pubkey":"%s","account":{"data":["%s","base64"],"executable":false,`+
				`"lamports":2039280,"owner":"%s","rentEpoch":0,"space":165}}`, separator, key,
				base64.StdEncoding.EncodeToString(data), solana.TokenProgramID)
		}
		_, _ = io.WriteString(w, `]},"id":1}`)
	}
}

func heldNode(t *testing.T, handler http.HandlerFunc) *SolanaSweepNode {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client := solanaclient.NewRPC(server.URL, 0)
	outbound, err := solanaoutbound.NewNodeRPC(client, "")
	if err != nil {
		t.Fatal(err)
	}
	node, err := NewSolanaSweepNode(client, outbound, "")
	if err != nil {
		t.Fatal(err)
	}
	return node
}

// The custody readers' definition: every account the node lists for the owner and mint, its associated one included.
func TestTheSolanaSweepReadsWhatEveryTokenAccountOfTheWalletHolds(t *testing.T) {
	owner, mint := solana.NewWallet().PublicKey(), solana.NewWallet().PublicKey()
	node := heldNode(t, tokenAccountsAnswer(owner, mint, 3, 25_000_000, false))
	held, err := node.SPLBalanceHeld(context.Background(), owner.String(), mint.String())
	if err != nil || held.Cmp(big.NewInt(25_000_002)) != 0 {
		t.Fatalf("held %v (%v), want 25000002 across the wallet's three accounts", held, err)
	}

	// A node listing another owner's account is the node's fault: back-pressure, never the item's.
	foreign := heldNode(t, tokenAccountsAnswer(owner, mint, 3, 25_000_000, true))
	_, err = foreign.SPLBalanceHeld(context.Background(), owner.String(), mint.String())
	var rpcErr *SolanaSweepRPCError
	if !errors.As(err, &rpcErr) || !sweepBackPressure(context.Background(), err) {
		t.Fatalf("a foreign account answered %v, want the node's back-pressure", err)
	}
}

// Lane rule 1: anyone can open token accounts for a wallet at 0.00203928 SOL each, and the read only happens while
// the ledger is above the associated account. Read through the real client against the 20 s node budget.
func TestTheHeldReadAtAttackerChosenAccountCountsFitsTheNodeBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("reads up to 100,000 token accounts")
	}
	owner, mint := solana.NewWallet().PublicKey(), solana.NewWallet().PublicKey()
	for _, count := range []int{1_000, 10_000, 100_000} {
		node := heldNode(t, tokenAccountsAnswer(owner, mint, count, 1, false))
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		started := time.Now()
		held, err := node.SPLBalanceHeld(context.Background(), owner.String(), mint.String())
		elapsed := time.Since(started)
		runtime.ReadMemStats(&after)
		if err != nil || held.Cmp(big.NewInt(int64(count))) != 0 {
			t.Fatalf("%d accounts read %v (%v)", count, held, err)
		}
		t.Logf("%7d accounts (%5.0f SOL of rent to open): %v, %d MiB allocated", count,
			float64(count)*0.00203928, elapsed.Round(time.Millisecond), (after.TotalAlloc-before.TotalAlloc)>>20)
		if elapsed > accountSweepNodeTimeout/2 {
			t.Errorf("%d accounts took %v, past half the %v node budget", count, elapsed, accountSweepNodeTimeout)
		}
	}
}

// Named once until it clears, then once again if it returns.
func TestATokenBalanceOutsideTheAssociatedAccountIsNamedOnce(t *testing.T) {
	logs := captureWorkerLog(t)
	worker := &SolanaSweepWorker{tokensOutside: new(sync.Map)}
	observed := func(confirmed, node int64) models.EVMSweepERC20BalanceObservation {
		return models.EVMSweepERC20BalanceObservation{
			SourceAddress: "wallet", TokenContractAddress: "mint",
			ConfirmedEffectsTokenBalanceAtomic: exactAtomic(big.NewInt(confirmed)),
			NodeTokenBalanceAtomic:             exactAtomic(big.NewInt(node)),
		}
	}
	const outside = "holds part of its balance outside its associated token account"
	for _, pass := range []struct {
		confirmed, node int64
		named           int
	}{{26, 25, 1}, {26, 0, 1}, {1, 1, 1}, {2, 1, 2}} {
		worker.noteTokensOutside(observed(pass.confirmed, pass.node))
		if got := strings.Count(logs.String(), outside); got != pass.named {
			t.Fatalf("after ledger %d over %d it was named %d times, want %d:\n%s",
				pass.confirmed, pass.node, got, pass.named, logs.String())
		}
	}
	if !strings.Contains(logs.String(), "outside_atomic=1 ") || !strings.Contains(logs.String(), "DepositsNotSwept") ||
		!strings.Contains(logs.String(), "all in its associated token account again") {
		t.Fatalf("the log names no amount, next step or clearing:\n%s", logs.String())
	}
}
