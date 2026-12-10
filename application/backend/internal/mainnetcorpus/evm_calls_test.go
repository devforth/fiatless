package mainnetcorpus

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"testing"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeconfig"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/evmoutbound"
	"github.com/devforth/fiatless/application/backend/internal/models"
	evmtokenmeta "github.com/devforth/fiatless/application/backend/internal/tokenmeta/evm"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

// The fee policy the local stack runs EVM payouts and sweeps under.
var evmFeePolicy = evmoutbound.NetworkPolicy{
	GasHeadroomBPS: 12000, BaseFeeHeadroomBPS: 15000,
	SlowFeeMultiplierBPS: 10000, NormalFeeMultiplierBPS: 12000, FastFeeMultiplierBPS: 15000,
	MaximumGasLimit: 1000000, MaximumFeePerGasAtomic: big.NewInt(100000000000),
	MaximumTotalFeeAtomic: big.NewInt(1000000000000000),
}

func transferCalldata(to common.Address, amount *big.Int) []byte {
	return append(append(bytes.Clone(erc20TransferSelector), common.LeftPadBytes(to[:], 32)...),
		common.LeftPadBytes(amount.Bytes(), 32)...)
}

func unit(decimals uint8) *big.Int {
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)
}

// Startup as the runtime does it: the chain ID, the OP-stack check, the heads with both finality tags.
func TestEVMNodeIdentityAndHeads(t *testing.T) {
	for _, chain := range []string{"ethereum", "bsc"} {
		t.Run(chain, func(t *testing.T) {
			node := EVM(t, chain)
			ctx := context.Background()
			if err := runtimeconfig.VerifyRPCChainID(ctx, node, evmChainIDs[chain]); err != nil {
				t.Fatal(err)
			}
			if opStack, err := chainevm.DetectOPStack(ctx, node); err != nil || opStack {
				t.Fatalf("OP-stack %t, %v; want a plain L1", opStack, err)
			}
			source := evmSource(t, chain, node, chainevm.RPCSourceConfig{})
			heads, err := source.Heads(ctx)
			if err != nil || heads.Safe == nil || heads.Finalized == nil {
				t.Fatalf("heads %+v, %v; want both finality tags", heads, err)
			}
			for tag, head := range map[string]scan.Head{"latest": heads.Observed, "safe": *heads.Safe, "finalized": *heads.Finalized} {
				// The node's own hash for the tag; the source hashes the header it decoded instead.
				var named struct {
					Number hexutil.Uint64 `json:"number"`
					Hash   common.Hash    `json:"hash"`
				}
				if err := node.CallContext(ctx, &named, "eth_getBlockByNumber", tag, false); err != nil {
					t.Fatal(err)
				}
				if uint64(named.Number) != head.Position || named.Hash.Hex() != head.Hash {
					t.Fatalf("%s head %d %s, the node names %d %s", tag, head.Position, head.Hash, named.Number, named.Hash.Hex())
				}
				header, err := source.Header(ctx, head.Position)
				if err != nil || header.Hash != head.Hash {
					t.Fatalf("%s header %+v: %v", tag, header, err)
				}
			}
			if !(heads.Finalized.Position <= heads.Safe.Position && heads.Safe.Position <= heads.Observed.Position) {
				t.Fatalf("heads out of order: %+v", heads)
			}
		})
	}
}

func TestEVMTokenMetadata(t *testing.T) {
	names := map[string]string{"USDT": "Tether USD", "USDC": "USD Coin"}
	for _, chain := range []string{"ethereum", "bsc"} {
		describer := evmtokenmeta.NewERC20Describer(EVM(t, chain))
		for _, token := range evmTokens[chain] {
			t.Run(chain+"/"+token.Symbol, func(t *testing.T) {
				description, err := describer.Describe(context.Background(), token.Contract)
				if err != nil {
					t.Fatal(err)
				}
				if description.Decimals != int(token.Decimals) || description.Symbol != token.Symbol ||
					description.Name != names[token.Symbol] || description.Contract != token.Contract ||
					description.Standard != models.AssetStandardEVMERC20 {
					t.Fatalf("described %+v, want %s %q with %d decimals", description, token.Symbol, names[token.Symbol], token.Decimals)
				}
			})
		}
	}
	// Payouts settle on the exact amount reaching the destination, which Tether's transfer fee would cut.
	node := EVM(t, "ethereum")
	for _, getter := range []string{"basisPointsRate()", "maximumFee()"} {
		word, err := node.Client().CallContract(context.Background(), ethereum.CallMsg{
			To: addressOf(token("ethereum", "USDT").Contract), Data: crypto.Keccak256([]byte(getter))[:4],
		}, nil)
		if err != nil || !bytes.Equal(word, make([]byte, 32)) {
			t.Fatalf("Ethereum USDT %s is %x: %v", getter, word, err)
		}
	}
}

// The sweep's reads at one canonical block: code-free accounts, the token transfer's return, gas, the fee quote.
func TestEVMSweepSimulationsFromAFundedHolder(t *testing.T) {
	for _, chain := range []string{"ethereum", "bsc"} {
		t.Run(chain, func(t *testing.T) {
			holder := Subject(t, chain+".holder", func() (evmHolder, error) { return pickEVMHolder(chain) })
			node := EVM(t, chain)
			ctx := context.Background()
			block, source, treasury := common.HexToHash(holder.Hash), common.HexToAddress(holder.Holder), common.HexToAddress(holder.Fresh)

			position, baseFee, err := node.CanonicalHeaderAtHash(ctx, block, int64(holder.Block))
			if err != nil || position != int64(holder.Block) || baseFee == nil {
				t.Fatalf("header %d base fee %v: %v", position, baseFee, err)
			}
			for _, account := range []common.Address{source, treasury} {
				if code, err := node.CodeAtCanonicalHash(ctx, account, block); err != nil || len(code) != 0 {
					t.Fatalf("%s has %d bytes of code: %v", account.Hex(), len(code), err)
				}
			}
			header := &types.Header{Number: big.NewInt(position), BaseFee: baseFee}
			quote, err := evmoutbound.ObserveTransferFeeQuote(ctx, node, header)
			if err != nil {
				t.Fatal(err)
			}

			native, err := node.EstimateGasAtCanonicalHash(ctx, ethereum.CallMsg{From: source, To: &treasury, Value: big.NewInt(1)}, block)
			if err != nil || native != 21000 {
				t.Fatalf("a native transfer to an empty account costs %d gas: %v", native, err)
			}
			checkPricing(t, native, header, quote)

			for _, token := range evmTokens[chain] {
				t.Run(token.Symbol, func(t *testing.T) {
					// Only a contract's empty return can be a transfer: an account without code answers every call so.
					if code, err := node.CodeAtCanonicalHash(ctx, common.HexToAddress(token.Contract), block); err != nil || len(code) == 0 {
						t.Fatalf("the token has %d bytes of code: %v", len(code), err)
					}
					call := ethereum.CallMsg{
						From: source, To: addressOf(token.Contract), Value: new(big.Int),
						Data: transferCalldata(treasury, unit(token.Decimals)),
					}
					output, err := node.CallAtCanonicalHash(ctx, call, block)
					if err != nil {
						t.Fatal(err)
					}
					// Ethereum USDT's transfer returns nothing; every other launch token returns true.
					want := common.LeftPadBytes([]byte{1}, 32)
					if chain == "ethereum" && token.Symbol == "USDT" {
						want = []byte{}
					}
					if !bytes.Equal(output, want) {
						t.Fatalf("transfer returned %x, want %x", output, want)
					}
					gas, err := node.EstimateGasAtCanonicalHash(ctx, call, block)
					if err != nil || gas <= 21000 || gas > 150000 {
						t.Fatalf("a token transfer costs %d gas: %v", gas, err)
					}
					checkPricing(t, gas, header, quote)
				})
			}
		})
	}
}

// What the quote prices must be includable at the observed head and cover the estimate.
func checkPricing(t *testing.T, gas uint64, header *types.Header, quote evmoutbound.TransferFeeQuote) {
	t.Helper()
	priced, err := evmoutbound.PriceTransferFeeFromQuote(evmFeePolicy, models.WithdrawalFeePolicyNormal, gas, header, quote)
	if err != nil {
		t.Fatal(err)
	}
	floor := new(big.Int).Add(header.BaseFee, quote.MaxPriorityFeePerGas)
	if priced.GasLimit < gas || priced.MaxFeePerGas.Cmp(floor) < 0 ||
		priced.MaxPriorityFeePerGas.Cmp(quote.MaxPriorityFeePerGas) < 0 ||
		priced.MaximumFeeAtomic.Cmp(new(big.Int).Mul(new(big.Int).SetUint64(priced.GasLimit), priced.MaxFeePerGas)) != 0 {
		t.Fatalf("priced %+v for %d gas at base fee %s and tip %s", priced, gas, header.BaseFee, quote.MaxPriorityFeePerGas)
	}
}

// The payout lane estimates at the head; a token the sender cannot pay is the node's refusal, never back-pressure.
func TestEVMPayoutEstimatesAndRefusals(t *testing.T) {
	for _, chain := range []string{"ethereum", "bsc"} {
		t.Run(chain, func(t *testing.T) {
			holder := Subject(t, chain+".holder", func() (evmHolder, error) { return pickEVMHolder(chain) })
			node := EVM(t, chain)
			ctx := context.Background()
			header, err := node.HeaderByNumber(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			treasury, destination := common.HexToAddress(holder.Holder), common.HexToAddress(holder.Fresh)
			estimate := func(call ethereum.CallMsg) (evmoutbound.TransferFeeEstimate, error) {
				return evmoutbound.EstimateTransferFee(ctx, node, evmFeePolicy, models.WithdrawalFeePolicyNormal, call, header)
			}
			native, err := estimate(ethereum.CallMsg{From: treasury, To: &destination, Value: big.NewInt(1)})
			if err != nil || native.GasLimit != 25200 || native.ObservedBlockPosition != header.Number.Int64() {
				t.Fatalf("native estimate %+v: %v", native, err)
			}
			// The signing nonce, and the stuck-nonce proof's read at a canonical block.
			pending, err := node.PendingNonceAt(ctx, treasury)
			if err != nil {
				t.Fatal(err)
			}
			confirmed, err := evmoutbound.NonceAtCanonicalBlock(ctx, node, treasury, header.Hash())
			if err != nil || confirmed == 0 || confirmed > pending {
				t.Fatalf("nonce %d at block %d and %d pending: %v", confirmed, header.Number, pending, err)
			}
			for _, token := range evmTokens[chain] {
				t.Run(token.Symbol, func(t *testing.T) {
					paid, err := estimate(ethereum.CallMsg{
						From: treasury, To: addressOf(token.Contract), Value: new(big.Int),
						Data: transferCalldata(destination, unit(token.Decimals)),
					})
					if err != nil || paid.GasLimit <= 25200 || paid.MaxFeePerGas.Cmp(header.BaseFee) < 0 {
						t.Fatalf("token estimate %+v: %v", paid, err)
					}
					// An empty sender: the node's answer is a refusal, which spends an attempt, not a deferral.
					_, err = estimate(ethereum.CallMsg{
						From: destination, To: addressOf(token.Contract), Value: new(big.Int),
						Data: transferCalldata(treasury, unit(token.Decimals)),
					})
					var answer gethrpc.Error
					if !errors.Is(err, evmoutbound.ErrTransferRefused) || !errors.As(err, &answer) {
						t.Fatalf("an unfunded transfer estimated as %v, want the node's refusal", err)
					}
					t.Logf("%s refuses an unfunded transfer with %d %q", token.Symbol, answer.ErrorCode(), answer.Error())
				})
			}
		})
	}
}

// The payout and sweep lanes' broadcast lookup: a mined one re-encodes to its signed bytes, an unknown one is NotFound.
func TestEVMBroadcastLookupsByHash(t *testing.T) {
	unknown := common.HexToHash("0xeafdc84231cc6dd0cd768204a6698defc4fd7a463e1c71527f89a878aa974f1d")
	for _, chain := range []string{"ethereum", "bsc"} {
		t.Run(chain, func(t *testing.T) {
			transfers := Subject(t, chain+".transfers", func() ([]evmTransfer, error) { return pickEVMTransfers(chain) })
			node := EVM(t, chain)
			ctx := context.Background()
			for _, transfer := range transfers {
				hash := common.HexToHash(transfer.Tx)
				observed, pending, err := node.TransactionByHash(ctx, hash)
				if err != nil || pending {
					t.Fatalf("%s %s by hash: pending %t: %v", transfer.Kind, transfer.Tx, pending, err)
				}
				wire, err := observed.MarshalBinary()
				if err != nil || crypto.Keccak256Hash(wire) != hash || observed.Hash() != hash {
					t.Fatalf("%s %s re-encodes to %s: %v", transfer.Kind, transfer.Tx, crypto.Keccak256Hash(wire).Hex(), err)
				}
			}
			if _, _, err := node.TransactionByHash(ctx, unknown); !errors.Is(err, ethereum.NotFound) {
				t.Fatalf("a hash the chain never held: %v, want ethereum.NotFound", err)
			}
		})
	}
}

// The node_state history proof's reads: a fresh address has sent nothing, holds no code and nothing at all.
func TestEVMFreshAddressHoldsNothing(t *testing.T) {
	for _, chain := range []string{"ethereum", "bsc"} {
		t.Run(chain, func(t *testing.T) {
			holder := Subject(t, chain+".holder", func() (evmHolder, error) { return pickEVMHolder(chain) })
			node := EVM(t, chain)
			ctx := context.Background()
			block := common.HexToHash(holder.Hash)
			nonce := func(account common.Address) uint64 {
				count, err := evmoutbound.NonceAtCanonicalBlock(ctx, node, account, block)
				if err != nil {
					t.Fatal(err)
				}
				return count
			}
			fresh := common.HexToAddress(holder.Fresh)
			if nonce(fresh) != 0 || nonce(common.HexToAddress(holder.Holder)) == 0 {
				t.Fatalf("nonces %d (fresh) and %d (holder)", nonce(fresh), nonce(common.HexToAddress(holder.Holder)))
			}
			held, err := node.BalanceAtCanonicalHash(ctx, fresh, block)
			if err != nil || held.Sign() != 0 {
				t.Fatalf("the fresh address holds %v: %v", held, err)
			}
			for _, token := range evmTokens[chain] {
				held, err := node.ERC20BalanceAtCanonicalHash(ctx, fresh, common.HexToAddress(token.Contract), block)
				if err != nil || held.Sign() != 0 {
					t.Fatalf("the fresh address holds %v %s: %v", held, token.Symbol, err)
				}
			}
		})
	}
}

func addressOf(hex string) *common.Address {
	address := common.HexToAddress(hex)
	return &address
}

// A null result is a lagging backend's answer, asked again, whether the error member is absent or null.
func TestANullResultBesideANullErrorIsAskedAgain(t *testing.T) {
	for answer, want := range map[string]bool{
		`{"jsonrpc":"2.0","id":1,"result":null}`:                                 true,
		`{"jsonrpc":"2.0","id":1,"result":null,"error":null}`:                    true,
		`{"jsonrpc":"2.0","id":1,"result":"0x1"}`:                                false,
		`{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"not found"}}`: false,
	} {
		if lagging([]byte(answer)) != want {
			t.Errorf("lagging(%s) = %t, want %t", answer, !want, want)
		}
	}
}
