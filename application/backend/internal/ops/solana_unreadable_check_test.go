package ops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/address/v2/base58"
	"github.com/google/uuid"
	"gorm.io/gorm"

	solanaclient "github.com/devforth/fiatless/application/backend/internal/blockchains/solana/client"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	solanaruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/solana/runtime"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/tokenmeta"
	solanatokenmeta "github.com/devforth/fiatless/application/backend/internal/tokenmeta/solana"
)

// Mainnet slot 467234496, recorded from the public RPC: a USDC transfer whose recipient's owner appears only in the
// token balances, and a swap whose accounts come mostly from lookup tables.
const (
	solanaSlotHash = "79paNCbA3zdviuzs6fC8MRFva8qUcGuhipRYMazEAUEf"
	solanaUSDC     = "5ZgkX1DK2BC4aJwqAeTr9sD3yakToWghdep2JA8hV7aKHjvbFDF7VLMofyAmXDMfTBK7MHSych4HNgHkkVaAwhFQ"
	solanaSwap     = "2mNn4cvz7vZBjqbo2YKSVbq3hf1hZznGM971Pf86XrRo2CMiH5GnDkwindKqxGSZiSnYGXSPVjbCotXBz11rPfMk"
	usdcOwner      = "FKPjy8RDccDsCiE3hZZmxWREbi3jiDSaw3Pd3CrdaNSV"
	usdcSender     = "DWXiJXH44eVgH2jrFhPc4qHwvSpfTVxojJhdbHvFcHR4"
	swapLookedUp   = "EFFyyBKPnUoqNGYXxn4ynwXzRx3cLPPz6GuKgp7VzKbC"
)

// A Solana address no recorded answer names.
func strangerAddress(fill byte) string { return base58.Encode(bytes.Repeat([]byte{fill}, 32)) }

// A Solana mainnet network whose treasury is the first address and whose deposits are the rest.
func seedSolanaPassNetwork(t *testing.T, db *gorm.DB, addresses ...string) uuid.UUID {
	t.Helper()
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Sol', 'SOL')`,
		coinID, "sol-"+suffix)
	testutil.MustExec(t, db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Solana', 'SOL', ?, true)`, chainID, "solana-"+suffix, coinID)
	testutil.MustExec(t, db, `INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'unreadable pass test', 'SOL', 'mainnet')`, blockchainID, chainID)
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "solana", Reference: solanaruntime.MainnetReference, NativeDecimals: 9,
		RequiredConfirmations: 1, ProvisioningReason: "unreadable pass test", VerificationSource: "test",
	}}, "unreadable-pass-test"); err != nil {
		t.Fatalf("provision the network: %v", err)
	}
	metaID := uuid.New()
	testutil.SeedCustodyRoot(t, db, metaID, blockchainID, addresses[0])
	for index, address := range addresses[1:] {
		testutil.MustExec(t, db, `INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
			VALUES (?, ?, ?, ?, ?)`, uuid.New(), address, metaID, index+1, fmt.Sprintf("m/44'/501'/%d'/0'", index+1))
	}
	return blockchainID
}

// The configured node over JSON-RPC, serving the recorded results by signature or slot; anything else is null.
type fakeSolanaNode map[string]string

func solanaMainnetNode(t *testing.T) fakeSolanaNode {
	t.Helper()
	node := fakeSolanaNode{}
	for key, name := range map[string]string{
		solanaUSDC: "mainnet-5ZgkX1DK-gettransaction.json", solanaSwap: "mainnet-2mNn4cvz-gettransaction.json",
		"467234496": "mainnet-467234496-getblock.json",
	} {
		raw, err := os.ReadFile(filepath.Join("testdata", "solana-unreadable", name))
		if err != nil {
			t.Fatal(err)
		}
		var answer struct{ Result json.RawMessage }
		if err := json.Unmarshal(raw, &answer); err != nil {
			t.Fatal(err)
		}
		node[key] = string(answer.Result)
	}
	return node
}

// As the CLI opens the configured node: the SPL reader over a real client.
func (node fakeSolanaNode) readers(t *testing.T) TokenReaders {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     json.RawMessage
			Params []json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || len(request.Params) == 0 {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		// A signature's text, or a slot's digits.
		result, ok := node[strings.Trim(string(request.Params[0]), `"`)]
		if !ok {
			result = "null"
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, request.ID, result)
	}))
	t.Cleanup(server.Close)
	return func(context.Context, uuid.UUID) (tokenmeta.Describer, func(), error) {
		return solanatokenmeta.NewSPLDescriber(solanaclient.NewRPC(server.URL, 0)), func() {}, nil
	}
}

// Rewrites one recorded result as JSON.
func (node fakeSolanaNode) rewrite(t *testing.T, key string, edit func(map[string]any)) {
	t.Helper()
	var answer map[string]any
	if err := json.Unmarshal([]byte(node[key]), &answer); err != nil {
		t.Fatal(err)
	}
	edit(answer)
	rewritten, err := json.Marshal(answer)
	if err != nil {
		t.Fatal(err)
	}
	node[key] = string(rewritten)
}

// As the runtime role, inside a read-only transaction: a check that wrote anything would fail.
func readOnly(t *testing.T, db *gorm.DB, check func(tx *gorm.DB)) {
	t.Helper()
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runtime.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec(`SET TRANSACTION READ ONLY`).Error; err != nil {
				return err
			}
			check(tx)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}

func checkSolana(
	t *testing.T, db *gorm.DB, network uuid.UUID, node fakeSolanaNode, signature, block string,
) (SolanaUnreadableCheckResult, error) {
	t.Helper()
	var result SolanaUnreadableCheckResult
	var err error
	readOnly(t, db, func(tx *gorm.DB) {
		result, err = CheckSolanaUnreadable(context.Background(), tx, SolanaUnreadableCheckRequest{
			BlockchainID: network, Signature: signature, BlockHash: block, Node: configuredSolanaNode(node.readers(t)),
		})
	})
	return result, err
}

// The command the Halted scanner page runs, with its placeholders filled.
func runbookSolanaCheck(t *testing.T, network uuid.UUID, signature, blockHash string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "frontend", "docs-site", "operate", "incidents",
		"halted-scanner.md"))
	if err != nil {
		t.Fatalf("read the Halted scanner page: %v", err)
	}
	_, section, _ := strings.Cut(string(raw), "\n## A Solana transaction the scanner cannot read\n")
	section, _, _ = strings.Cut(section, "\n## ")
	_, line, found := strings.Cut(section, "fiatless solana-unreadable-check ")
	if !found {
		t.Fatal("the runbook's unreadable-transaction section runs no solana-unreadable-check")
	}
	line, _, _ = strings.Cut(line, "\n")
	line = strings.NewReplacer("<network_id>", network.String(), "<signature>", signature,
		"<block hash>", blockHash).Replace(line)
	return append([]string{"solana-unreadable-check"}, strings.Fields(line)...)
}

func TestTheSolanaCheckPassesATransferThatNamesNoTrackedAddress(t *testing.T) {
	db := testutilDB(t)
	network := seedSolanaPassNetwork(t, db, strangerAddress(7), strangerAddress(8))
	var out strings.Builder
	var err error
	readOnly(t, db, func(tx *gorm.DB) {
		err = Run(context.Background(), tx, Dependencies{TokenReaders: solanaMainnetNode(t).readers(t)}, &out,
			runbookSolanaCheck(t, network, solanaUSDC, solanaSlotHash))
	})
	output := out.String()
	if err != nil {
		t.Fatalf("a transfer between two strangers was refused: %v\n%s", err, output)
	}
	for _, want := range []string{
		usdcSender + "  getTransaction.meta.postTokenBalances[1].owner",
		usdcOwner + "  getTransaction.meta.postTokenBalances[0].owner",
		"8Yywpj2wcmavW7t9rYvPQkLeLsgaiuMVrDh7HyMSPLz7  getTransaction.transaction.message.accountKeys[1].pubkey",
		"names no address this deployment tracks", "slot 467234496", network.String(), "2 tracked address(es)",
		solanaUSDC + "@" + solanaSlotHash, "SOLANA_CANONICAL_PASS_UNREADABLE", "up -d --force-recreate api",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("the output lacks %q:\n%s", want, output)
		}
	}
}

// A token deposit credits the token account's owner, which is none of the transaction's keys.
func TestTheSolanaCheckRefusesATokenPaymentToATrackedOwner(t *testing.T) {
	db := testutilDB(t)
	node := solanaMainnetNode(t)
	if raw := node[solanaUSDC]; strings.Count(raw, usdcOwner) != strings.Count(raw, `"owner":"`+usdcOwner+`"`) {
		t.Fatal("the transfer names the owner outside its token balances: this fixture no longer shows the case")
	}
	network := seedSolanaPassNetwork(t, db, strangerAddress(7), usdcOwner)
	result, err := checkSolana(t, db, network, node, solanaUSDC, solanaSlotHash)
	if !errors.Is(err, ErrSolanaPassMovesTracked) || !strings.Contains(err.Error(), usdcOwner) ||
		!strings.Contains(err.Error(), "do not pass it") {
		t.Fatalf("a USDC payment to a tracked owner: %v, want it refused naming %s", err, usdcOwner)
	}
	for _, seen := range result.Seen {
		if seen.Address == usdcOwner && (!seen.Tracked || seen.Where != "getTransaction.meta.postTokenBalances[0].owner") {
			t.Errorf("the owner was listed as %+v", seen)
		}
	}
}

// A key from a lookup table, and a tracked address inside text a node mangled, are each refused.
func TestTheSolanaCheckFindsATrackedAddressWhereverTheAnswerNamesIt(t *testing.T) {
	inLogs := strangerAddress(9)
	for name, tc := range map[string]struct {
		tracked, signature string
		edit               func(map[string]any)
		where              string
	}{
		"a lookup-table key": {swapLookedUp, solanaSwap, nil,
			"getTransaction.meta.innerInstructions[0].instructions[1].parsed.info.authority"},
		"inside a log line": {inLogs, solanaUSDC, func(answer map[string]any) {
			meta := answer["meta"].(map[string]any)
			meta["logMessages"] = append(meta["logMessages"].([]any), "Program log: paid "+inLogs+"!")
		}, "getTransaction.meta.logMessages[3]"},
	} {
		t.Run(name, func(t *testing.T) {
			node := solanaMainnetNode(t)
			if tc.edit != nil {
				node.rewrite(t, tc.signature, tc.edit)
			}
			db := testutilDB(t)
			network := seedSolanaPassNetwork(t, db, strangerAddress(7), tc.tracked)
			result, err := checkSolana(t, db, network, node, tc.signature, solanaSlotHash)
			if !errors.Is(err, ErrSolanaPassMovesTracked) || !strings.Contains(err.Error(), tc.tracked+" in "+tc.where) {
				t.Fatalf("check = %v, want %s refused at %s", err, tc.tracked, tc.where)
			}
			if len(result.Seen) == 0 {
				t.Error("the refusal listed no address")
			}
		})
	}
}

// Without every answer, or with an account it cannot compare, nothing may be passed.
func TestTheSolanaCheckRefusesWithoutEveryAnswer(t *testing.T) {
	db := testutilDB(t)
	network := seedSolanaPassNetwork(t, db, strangerAddress(7), strangerAddress(8))
	other := strangerAddress(3)
	for name, tc := range map[string]struct {
		edit             func(fakeSolanaNode)
		signature, block string
		want             string
	}{
		"an unknown transaction": {nil, strings.Repeat("3", 87), solanaSlotHash, "gave no finalized transaction"},
		"another block":          {nil, solanaUSDC, other, `answered block "` + solanaSlotHash + `", not ` + other},
		"a block without it": {func(node fakeSolanaNode) {
			node.rewrite(t, "467234496", func(block map[string]any) { block["signatures"] = []any{solanaSwap} })
		}, solanaUSDC, solanaSlotHash, "does not hold the transaction in the block the scanner names"},
		"a key that is no address": {func(node fakeSolanaNode) {
			node.rewrite(t, solanaUSDC, func(answer map[string]any) {
				keys := answer["transaction"].(map[string]any)["message"].(map[string]any)["accountKeys"].([]any)
				keys[1].(map[string]any)["pubkey"] = "8Yywpj2wcmavW7t9rYvPQkLeLsgaiuMVrDh7HyMSPLz70"
			})
		}, solanaUSDC, solanaSlotHash, `names "8Yywpj2wcmavW7t9rYvPQkLeLsgaiuMVrDh7HyMSPLz70" as an account`},
		"a token balance without its owner": {func(node fakeSolanaNode) {
			node.rewrite(t, solanaUSDC, func(answer map[string]any) {
				delete(answer["meta"].(map[string]any)["preTokenBalances"].([]any)[0].(map[string]any), "owner")
			})
		}, solanaUSDC, solanaSlotHash, `names "" as an account or a token balance's owner`},
		"no metadata": {func(node fakeSolanaNode) {
			node.rewrite(t, solanaUSDC, func(answer map[string]any) { answer["meta"] = nil })
		}, solanaUSDC, solanaSlotHash, "gave no finalized transaction"},
	} {
		t.Run(name, func(t *testing.T) {
			node := solanaMainnetNode(t)
			if tc.edit != nil {
				tc.edit(node)
			}
			_, err := checkSolana(t, db, network, node, tc.signature, tc.block)
			if !errors.Is(err, ErrSolanaPassUnproven) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("check = %v, want it unproven: %s", err, tc.want)
			}
		})
	}
}

// Only a Solana network of this database, and only through its configured node.
func TestTheSolanaCheckReadsOnlyThisDeploymentsSolanaNode(t *testing.T) {
	db := testutilDB(t)
	network := seedSolanaPassNetwork(t, db, strangerAddress(7))
	tron := seedTronPassNetwork(t, db, "0xcd8690dc", nileUSDTSender)
	for _, other := range []uuid.UUID{tron, uuid.New()} {
		if _, err := checkSolana(t, db, other, solanaMainnetNode(t), solanaUSDC, solanaSlotHash); err == nil ||
			!strings.Contains(err.Error(), "is not a Solana network of this database") {
			t.Errorf("-network %s: %v, want it refused", other, err)
		}
	}
	var err error
	readOnly(t, db, func(tx *gorm.DB) {
		_, err = CheckSolanaUnreadable(context.Background(), tx, SolanaUnreadableCheckRequest{
			BlockchainID: network, Signature: solanaUSDC, BlockHash: solanaSlotHash})
	})
	if !errors.Is(err, ErrSolanaPassUnproven) || !strings.Contains(err.Error(), "SOLANA_NODE_URL") {
		t.Errorf("no configured node: %v", err)
	}
	// A reader of the node that makes no JSON-RPC call, as one over another client would be.
	opaque := func(context.Context, uuid.UUID) (tokenmeta.Describer, func(), error) {
		return solanatokenmeta.NewSPLDescriber(nil), func() {}, nil
	}
	readOnly(t, db, func(tx *gorm.DB) {
		_, err = CheckSolanaUnreadable(context.Background(), tx, SolanaUnreadableCheckRequest{
			BlockchainID: network, Signature: solanaUSDC, BlockHash: solanaSlotHash, Node: configuredSolanaNode(opaque)})
	})
	if !errors.Is(err, ErrSolanaPassUnproven) || !strings.Contains(err.Error(), "makes no JSON-RPC call") {
		t.Errorf("a reader with no JSON-RPC: %v", err)
	}
}
