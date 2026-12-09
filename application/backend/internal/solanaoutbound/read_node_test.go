package solanaoutbound

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
	solanaclient "github.com/devforth/fiatless/application/backend/pkg/blockchains/solana/client"

	"github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/token"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
)

// A getTokenAccountsByOwner answer of count accounts of owner's mint, the first holding first, the rest one unit
// each, generated as it is written; foreign names one account under another owner.
func tokenAccountsAnswer(owner, mint solana.PublicKey, count int, first uint64, foreign bool) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","result":{"context":{"slot":900},"value":[`)
		data := make([]byte, tokenAccountSize)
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

func heldNode(t *testing.T, handler http.HandlerFunc) *ReadNode {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client := solanaclient.NewRPC(server.URL, 0)
	outbound, err := NewNodeRPC(client, "")
	if err != nil {
		t.Fatal(err)
	}
	node, err := NewReadNode(client, outbound)
	if err != nil {
		t.Fatal(err)
	}
	return node
}

// The custody readers' definition: every account the node lists for the owner and mint, its associated one included.
func TestTheSolanaSweepReadsWhatEveryTokenAccountOfTheWalletHolds(t *testing.T) {
	t.Parallel()
	owner, mint := solana.NewWallet().PublicKey(), solana.NewWallet().PublicKey()
	node := heldNode(t, tokenAccountsAnswer(owner, mint, 3, 25_000_000, false))
	held, err := node.SPLBalanceHeld(context.Background(), owner.String(), mint.String())
	if err != nil || held.Cmp(big.NewInt(25_000_002)) != 0 {
		t.Fatalf("held %v (%v), want 25000002 across the wallet's three accounts", held, err)
	}

	// A node listing another owner's account is the node's fault, never the wallet's.
	foreign := heldNode(t, tokenAccountsAnswer(owner, mint, 3, 25_000_000, true))
	_, err = foreign.SPLBalanceHeld(context.Background(), owner.String(), mint.String())
	var readErr *ReadError
	if !errors.As(err, &readErr) {
		t.Fatalf("a foreign account answered %v, want the node's read error", err)
	}
}

// Lane rule 1: anyone can open token accounts for a wallet at 0.00203928 SOL each, and the read only happens while
// the ledger is above the associated account. Read through the real client.
func TestTheHeldReadAtAttackerChosenAccountCountsFitsTheNodeBudget(t *testing.T) {
	testutil.Budget(t)
	// Half the 20 s an account-model sweep's node read had.
	const budget = 10 * time.Second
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
		if elapsed > budget {
			t.Errorf("%d accounts took %v, past %v", count, elapsed, budget)
		}
	}
}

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
		outbound, err := NewNodeRPC(&fakeRPC{
			account: accountAt(solana.TokenProgramID, tokenAccountData(mint, owner, token.Initialized)),
		}, "")
		if err != nil {
			t.Fatal(err)
		}
		node, err := NewReadNode(solanarpc.New(server.URL), outbound)
		if err != nil {
			t.Fatal(err)
		}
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

// Round 22b: such an address is missing, not unusable, or one outsider's transfer stops every sweep of the mint.
func TestATokenAccountAddressAnOutsiderFundedReadsMissing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	owner, mint := solana.NewWallet().PublicKey().String(), solana.NewWallet().PublicKey().String()
	for _, test := range []struct {
		name     string
		lamports uint64
		rent     int64
	}{
		{"below the minimum", 890_880, 1_148_400},
		{"past the minimum", 5_000_000, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			outbound, err := NewNodeRPC(&fakeRPC{account: fundedAddress(test.lamports, nil), rent: 2_039_280}, "")
			if err != nil {
				t.Fatal(err)
			}
			node := &ReadNode{outbound: outbound}
			if balance, err := node.SPLBalanceAtHead(ctx, owner, mint); err != nil || balance.Sign() != 0 {
				t.Errorf("a deposit's funded token account address holds %v (%v), want none of the mint", balance, err)
			}
			if rent, err := node.TokenAccountRentLamports(ctx, owner, mint); err != nil || rent != test.rent {
				t.Errorf("opening the treasury's funded token account costs %d (%v), want %d", rent, err, test.rent)
			}
		})
	}
}

type unansweredRPC struct{ RPC }

func (unansweredRPC) GetAccountInfoWithOpts(
	context.Context, solana.PublicKey, *solanarpc.GetAccountInfoOpts,
) (*solanarpc.GetAccountInfoResult, error) {
	return nil, errors.New("429 Too Many Requests")
}

// A failed account read is the node's; a frozen token account the wallet's own, never a read error.
func TestASolanaAccountReadFailureIsTheNodesButAFrozenAccountIsNot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	owner, mint := solana.NewWallet().PublicKey(), solana.NewWallet().PublicKey()
	node := func(rpc RPC) *ReadNode {
		outbound, err := NewNodeRPC(rpc, "")
		if err != nil {
			t.Fatal(err)
		}
		return &ReadNode{outbound: outbound}
	}
	var readErr *ReadError
	rateLimited := node(unansweredRPC{})
	if _, err := rateLimited.SPLBalanceAtHead(ctx, owner.String(), mint.String()); !errors.As(err, &readErr) {
		t.Errorf("a rate-limited deposit token account read = %v, want the node's read error", err)
	}
	if _, err := rateLimited.TokenAccountRentLamports(ctx, owner.String(), mint.String()); !errors.As(err, &readErr) {
		t.Errorf("a rate-limited treasury token account read = %v, want the node's read error", err)
	}
	frozen := node(&fakeRPC{account: accountAt(solana.TokenProgramID, tokenAccountData(mint, owner, token.Frozen))})
	_, err := frozen.SPLBalanceAtHead(ctx, owner.String(), mint.String())
	if !errors.Is(err, ErrDestinationAccountUnusable) || errors.As(err, &readErr) {
		t.Errorf("a frozen deposit token account = %v, want it unusable and not the node's", err)
	}
}
