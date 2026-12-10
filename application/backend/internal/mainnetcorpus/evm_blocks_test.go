package mainnetcorpus

import (
	"context"
	"errors"
	"math/big"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/pkg/blockchains/ethereum/utils/client"
	"github.com/devforth/fiatless/application/backend/pkg/httpclient"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
)

// A node without the refused methods, as -32601 says; PublicNode's own trace answers are tested apart.
type withoutMethods struct {
	*client.EthereumClient
	refused []string
}

var traceMethods = []string{"debug_traceBlockByNumber", "trace_block"}

func (n withoutMethods) CallContext(ctx context.Context, result any, method string, args ...any) error {
	if slices.Contains(n.refused, method) {
		return methodNotFound(method)
	}
	return n.EthereumClient.CallContext(ctx, result, method, args...)
}

// Traces are streamed where the client can, so the same methods are refused there too.
func (n withoutMethods) StreamCall(
	ctx context.Context, method string, args []any, read func(*httpclient.JSONStream) error,
) error {
	if slices.Contains(n.refused, method) {
		return methodNotFound(method)
	}
	return n.EthereumClient.StreamCall(ctx, method, args, read)
}

type methodNotFound string

func (m methodNotFound) Error() string {
	return "the method " + string(m) + " does not exist/is not available"
}
func (methodNotFound) ErrorCode() int { return -32601 }

func assetID(parts ...string) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte("mainnetcorpus/"+strings.Join(parts, "/")))
}

func evmDecoder(t *testing.T, chain string) *chainevm.Decoder {
	t.Helper()
	tokens := map[string]chainevm.Asset{}
	for _, token := range evmTokens[chain] {
		tokens[token.Contract] = chainevm.Asset{ChainAssetID: assetID(chain, token.Symbol), Decimals: token.Decimals}
	}
	decoder, err := chainevm.NewDecoder(chainevm.Asset{ChainAssetID: assetID(chain, "native"), Decimals: 18}, tokens)
	if err != nil {
		t.Fatal(err)
	}
	return decoder
}

func evmSource(t *testing.T, chain string, node chainevm.RPC, config chainevm.RPCSourceConfig) *chainevm.RPCSource {
	t.Helper()
	config.ChainID = big.NewInt(evmChainIDs[chain])
	source, err := chainevm.NewRPCSource(node, config)
	if err != nil {
		t.Fatal(err)
	}
	return source
}

// Every transaction of the block decodes, since one refusal halts the chain; each picked transfer is credited
// exactly as the chain's own state moved: amount and decimals, parties, success, paired effects and fee.
func TestEVMBlocksCreditWhatTheChainMoved(t *testing.T) {
	for _, chain := range []string{"ethereum", "bsc"} {
		t.Run(chain, func(t *testing.T) {
			transfers := Subject(t, chain+".transfers", func() ([]evmTransfer, error) { return pickEVMTransfers(chain) })
			node := EVM(t, chain)
			source := evmSource(t, chain, withoutMethods{node, traceMethods}, chainevm.RPCSourceConfig{})
			decoder := evmDecoder(t, chain)
			ctx := context.Background()
			envelopes := map[uint64]scan.BlockEnvelope[chainevm.Observation]{}
			for _, transfer := range transfers {
				t.Run(transfer.Kind, func(t *testing.T) {
					envelope, read := envelopes[transfer.Block]
					if !read {
						var err error
						if envelope, err = source.Block(ctx, transfer.Block); err != nil {
							t.Fatalf("read block %d: %v", transfer.Block, err)
						}
						envelopes[transfer.Block] = envelope
					}
					// State first: recording, the node keeps it for only the newest blocks.
					moved := stateMoved(t, chain, node, transfer, envelope)
					var subject *chainevm.Observation
					var decoded scan.DecodedTransaction
					blockID := uuid.New()
					for index, observation := range envelope.Observations {
						transaction, err := decoder.Decode(observation)
						if err != nil {
							t.Fatalf("block %d transaction %d (%s) does not decode: %v", transfer.Block, index, observation.TxHash, err)
						}
						if _, err := scan.CanonicalTransaction(transaction, &blockID, &envelope.BlockTime, "mainnetcorpus:block:"+envelope.Hash); err != nil {
							t.Fatalf("block %d transaction %d (%s) does not map: %v", transfer.Block, index, observation.TxHash, err)
						}
						if observation.TxHash == transfer.Tx {
							subject, decoded = &envelope.Observations[index], transaction
						}
					}
					if subject == nil {
						t.Fatalf("block %d has no transaction %s", transfer.Block, transfer.Tx)
					}
					checkEVMCredit(t, chain, transfer, decoded, moved)

					// History reads one transaction by hash: it must see what the scanner saw, or nothing at all.
					evidence, err := source.TransactionByHash(ctx, transfer.Tx)
					if chain == "bsc" {
						// PublicNode BSC refuses every receipt by hash ("Archive requests require a personal token").
						var failed *historybackfill.SafeError
						if !errors.As(historybackfill.Classify(ctx, "history_evm", err), &failed) || failed.Retryable ||
							failed.Code != "history_evm_provider_rejected" || refusedWith(err) != http.StatusForbidden {
							t.Fatalf("a BSC history read by hash: %v, want the provider's refusal by name", err)
						}
						return
					}
					if err != nil {
						t.Fatalf("read %s by hash: %v", transfer.Tx, err)
					}
					if !reflect.DeepEqual(evidence.Observation, *subject) || !evidence.BlockTime.Equal(envelope.BlockTime) {
						t.Fatalf("by hash %+v at %s, in the block %+v at %s", evidence.Observation, evidence.BlockTime, *subject, envelope.BlockTime)
					}
				})
			}
		})
	}
}

// BSC builders include sponsored transfers that pay no gas (USDT 0x22ba500c, USDC 0xb18048ad): a known zero.
func TestAGaslessEVMTransferRecordsAKnownZeroFee(t *testing.T) {
	transfers := Subject(t, "bsc.transfers", func() ([]evmTransfer, error) { return pickEVMTransfers("bsc") })
	source := evmSource(t, "bsc", withoutMethods{EVM(t, "bsc"), traceMethods}, chainevm.RPCSourceConfig{})
	decoder := evmDecoder(t, "bsc")
	free := 0
	for _, transfer := range transfers {
		if transfer.Fee != "0" {
			continue
		}
		envelope, err := source.Block(context.Background(), transfer.Block)
		if err != nil {
			t.Fatal(err)
		}
		for _, observation := range envelope.Observations {
			if observation.TxHash != transfer.Tx {
				continue
			}
			free++
			decoded, err := decoder.Decode(observation)
			if err != nil {
				t.Fatal(err)
			}
			if decoded.RawFee == nil || *decoded.RawFee != "0" || decoded.Fee == nil || !decoded.Fee.IsZero() {
				t.Errorf("BSC %s %s paid no gas; its fee decodes as %s, want a known zero", transfer.Kind, transfer.Tx, orNone(decoded.RawFee))
			}
		}
	}
	if free == 0 {
		t.Fatal("this recording holds no BSC transfer that paid no gas, so the known zero goes untested here")
	}
}

// PublicNode answers debug_traceBlockByNumber with -32601 and trace_block with HTTP 403 even for a new block.
// Mainnet never commits a block with transactions untraced, so its scanner fails there, naming both methods.
func TestEVMPublicNodeCannotScanMainnet(t *testing.T) {
	for _, chain := range []string{"ethereum", "bsc"} {
		t.Run(chain, func(t *testing.T) {
			transfers := Subject(t, chain+".transfers", func() ([]evmTransfer, error) { return pickEVMTransfers(chain) })
			source := evmSource(t, chain, EVM(t, chain), chainevm.RPCSourceConfig{RequireTraces: true})
			envelope, err := source.Block(context.Background(), transfers[0].Block)
			if err == nil || len(envelope.Observations) != 0 ||
				!strings.Contains(err.Error(), "debug_traceBlockByNumber") || !strings.Contains(err.Error(), "trace_block") {
				t.Fatalf("a mainnet read of block %d: %v, want a failure naming both trace methods", transfers[0].Block, err)
			}
			var failure *scan.ReadFailure
			if errors.As(err, &failure) {
				t.Logf("block %d halts as %s", transfers[0].Block, failure.Reason)
			}
			t.Logf("block %d: %v", transfers[0].Block, err)
		})
	}
}

// A mainnet scan needs a trace. On a real block both trace kinds observe the same internal transfers, and each
// credits a contract's payment to a plain account exactly as that account's balance moved.
func TestEVMTracedBlocksCreditContractSentValue(t *testing.T) {
	for _, chain := range []string{"ethereum", "bsc"} {
		t.Run(chain, func(t *testing.T) {
			transfer := Subject(t, chain+".internal", func() (evmInternalTransfer, error) { return pickInternalTransfer(chain) })
			node := EVM(t, chain+"-traced")
			ctx := context.Background()
			read := func(refused ...string) scan.BlockEnvelope[chainevm.Observation] {
				t.Helper()
				source := evmSource(t, chain, withoutMethods{node, refused}, chainevm.RPCSourceConfig{RequireTraces: true})
				envelope, err := source.Block(ctx, transfer.Block)
				if err != nil {
					t.Fatalf("read block %d without %v: %v", transfer.Block, refused, err)
				}
				return envelope
			}
			callTracer, parity := read(), read("debug_traceBlockByNumber")
			if len(callTracer.Observations) != len(parity.Observations) {
				t.Fatalf("callTracer reads %d transactions, trace_block %d", len(callTracer.Observations), len(parity.Observations))
			}
			internal := 0
			for index, observation := range callTracer.Observations {
				if !reflect.DeepEqual(withoutTracePaths(observation), withoutTracePaths(parity.Observations[index])) {
					t.Fatalf("transaction %d (%s): callTracer observes %+v, trace_block %+v", index, observation.TxHash,
						observation.InternalTransfers, parity.Observations[index].InternalTransfers)
				}
				internal += len(observation.InternalTransfers)
			}

			decoder := evmDecoder(t, chain)
			amount, _ := new(big.Int).SetString(transfer.Amount, 10)
			for _, envelope := range []scan.BlockEnvelope[chainevm.Observation]{callTracer, parity} {
				blockID := uuid.New()
				var credited []scan.Event
				for index, observation := range envelope.Observations {
					decoded, err := decoder.Decode(observation)
					if err != nil {
						t.Fatalf("block %d transaction %d (%s) does not decode: %v", transfer.Block, index, observation.TxHash, err)
					}
					if _, err := scan.CanonicalTransaction(decoded, &blockID, &envelope.BlockTime, "mainnetcorpus:block:"+envelope.Hash); err != nil {
						t.Fatalf("block %d transaction %d (%s) does not map: %v", transfer.Block, index, observation.TxHash, err)
					}
					for _, event := range decoded.Events {
						if observation.TxHash == transfer.Tx && strings.Contains(event.EventKey, ":native:trace:") &&
							len(event.Effects) == 2 && event.Effects[1].Address == transfer.To {
							credited = append(credited, event)
						}
					}
				}
				if len(credited) != 1 {
					t.Fatalf("%s credits %+v to %s, want one payment of %s", transfer.Tx, credited, transfer.To, amount)
				}
				checkEffect(t, credited[0].Effects[0], assetID(chain, "native"), transfer.From, new(big.Int).Neg(amount), 18)
				checkEffect(t, credited[0].Effects[1], assetID(chain, "native"), transfer.To, amount, 18)
			}
			recipient := common.HexToAddress(transfer.To)
			before, err := node.BalanceAtCanonicalHash(ctx, recipient, common.HexToHash(callTracer.ParentHash))
			if err != nil {
				t.Fatal(err)
			}
			after, err := node.BalanceAtCanonicalHash(ctx, recipient, common.HexToHash(callTracer.Hash))
			if err != nil {
				t.Fatal(err)
			}
			if moved := new(big.Int).Sub(after, before); moved.Cmp(amount) != 0 {
				t.Fatalf("%s received %s in block %d, the trace credits %s", transfer.To, moved, transfer.Block, amount)
			}
			t.Logf("block %d: %d transactions, %d internal transfers", transfer.Block, len(callTracer.Observations), internal)
		})
	}
}

// Only the paths may differ: trace_block leaves out calls to precompiles, which callTracer counts (reported).
func withoutTracePaths(observation chainevm.Observation) chainevm.Observation {
	observation.InternalTransfers = slices.Clone(observation.InternalTransfers)
	for index := range observation.InternalTransfers {
		observation.InternalTransfers[index].TracePath = ""
	}
	return observation
}

// What the block did to each party, read from the state before and after it at the block hashes.
type stateDeltas struct {
	senderNative, recipientNative, senderToken, recipientToken *big.Int
}

func stateMoved(
	t *testing.T, chain string, node *client.EthereumClient, transfer evmTransfer,
	envelope scan.BlockEnvelope[chainevm.Observation],
) stateDeltas {
	t.Helper()
	ctx := context.Background()
	before, after := common.HexToHash(envelope.ParentHash), common.HexToHash(envelope.Hash)
	delta := func(read func(common.Hash) (*big.Int, error)) *big.Int {
		t.Helper()
		then, err := read(before)
		if err != nil {
			t.Fatalf("read the state before block %d: %v", transfer.Block, err)
		}
		now, err := read(after)
		if err != nil {
			t.Fatalf("read the state after block %d: %v", transfer.Block, err)
		}
		return new(big.Int).Sub(now, then)
	}
	native := func(account string) *big.Int {
		return delta(func(block common.Hash) (*big.Int, error) {
			return node.BalanceAtCanonicalHash(ctx, common.HexToAddress(account), block)
		})
	}
	tokens := func(account string) *big.Int {
		return delta(func(block common.Hash) (*big.Int, error) {
			return node.ERC20BalanceAtCanonicalHash(ctx, common.HexToAddress(account), common.HexToAddress(transfer.Token), block)
		})
	}
	moved := stateDeltas{senderNative: native(transfer.From)}
	switch transfer.Kind {
	case "native":
		moved.recipientNative = native(transfer.To)
	case "USDT", "USDC":
		moved.senderToken, moved.recipientToken = tokens(transfer.From), tokens(transfer.To)
	}
	return moved
}

func checkEVMCredit(t *testing.T, chain string, transfer evmTransfer, decoded scan.DecodedTransaction, moved stateDeltas) {
	t.Helper()
	amount, _ := new(big.Int).SetString(transfer.Amount, 10)
	if decoded.Succeeded != (transfer.Kind != "reverted") || decoded.SenderAddress != transfer.From {
		t.Fatalf("decoded succeeded=%t sender %s, want %t %s", decoded.Succeeded, decoded.SenderAddress, transfer.Kind != "reverted", transfer.From)
	}
	var fees, transfers []scan.Event
	for _, event := range decoded.Events {
		if event.EventKind == chainevm.EventKindTransactionFee {
			fees = append(fees, event)
		} else {
			transfers = append(transfers, event)
		}
	}

	// The fee the sender's balance paid beyond the value it sent; BSC carries sponsored transfers that pay none.
	paid := new(big.Int).Neg(moved.senderNative)
	if transfer.Kind == "native" {
		paid.Sub(paid, amount)
	}
	switch {
	// No fee event, and the fee is a known zero, as Tron records it.
	case paid.Sign() == 0 && len(fees) == 0 && decoded.RawFee != nil && *decoded.RawFee == "0" &&
		decoded.Fee != nil && decoded.Fee.IsZero():
	case len(fees) != 1 || len(fees[0].Effects) != 1:
		t.Fatalf("fee events %+v, want one paying %s", fees, paid)
	default:
		checkEffect(t, fees[0].Effects[0], assetID(chain, "native"), transfer.From, new(big.Int).Neg(paid), 18)
		if decoded.RawFee == nil || *decoded.RawFee != paid.String() {
			t.Fatalf("decoded fee %s, the sender paid %s", orNone(decoded.RawFee), paid)
		}
	}

	switch transfer.Kind {
	case "reverted":
		if len(transfers) != 0 {
			t.Fatalf("a reverted transaction credits %+v", transfers)
		}
		return
	case "native":
		if moved.recipientNative.Cmp(amount) != 0 {
			t.Fatalf("the recipient received %s, the transaction sent %s", moved.recipientNative, amount)
		}
	default:
		if moved.senderToken.Cmp(new(big.Int).Neg(amount)) != 0 || moved.recipientToken.Cmp(amount) != 0 {
			t.Fatalf("the token moved %s from the sender and %s to the recipient, the call named %s",
				moved.senderToken, moved.recipientToken, amount)
		}
	}
	if len(transfers) != 1 || len(transfers[0].Effects) != 2 {
		t.Fatalf("transfer events %+v, want one paired transfer", transfers)
	}
	asset, decimals, kind := assetID(chain, "native"), uint8(18), chainevm.EventKindNativeTransfer
	if transfer.Token != "" {
		asset, decimals, kind = assetID(chain, transfer.Kind), token(chain, transfer.Kind).Decimals, chainevm.EventKindERC20Transfer
		if transfers[0].ContractAddress == nil || *transfers[0].ContractAddress != transfer.Token {
			t.Fatalf("token event names contract %v, want %s", transfers[0].ContractAddress, transfer.Token)
		}
	}
	if transfers[0].EventKind != kind {
		t.Fatalf("event kind %s, want %s", transfers[0].EventKind, kind)
	}
	checkEffect(t, transfers[0].Effects[0], asset, transfer.From, new(big.Int).Neg(amount), decimals)
	checkEffect(t, transfers[0].Effects[1], asset, transfer.To, amount, decimals)
}

func orNone(value *string) string {
	if value == nil {
		return "none"
	}
	return *value
}

// The HTTP status a node refused with; the restricted transport keeps it and drops the body.
func refusedWith(err error) int {
	var status interface{ HTTPStatusCode() int }
	if errors.As(err, &status) {
		return status.HTTPStatusCode()
	}
	return 0
}

func checkEffect(t *testing.T, effect scan.Effect, asset uuid.UUID, address string, atomic *big.Int, decimals uint8) {
	t.Helper()
	want, err := ledger.NewExactAmount(atomic, -int32(decimals))
	if err != nil {
		t.Fatal(err)
	}
	if effect.ChainAssetID != asset || effect.Address != address || effect.RawAmount != atomic.String() ||
		effect.Amount.Cmp(want) != 0 {
		t.Fatalf("effect %s %s %s (%s), want %s %s %s (%s)", effect.ChainAssetID, effect.Address, effect.RawAmount,
			effect.Amount, asset, address, atomic, want)
	}
}
