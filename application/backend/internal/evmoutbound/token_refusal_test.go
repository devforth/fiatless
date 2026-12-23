package evmoutbound

import (
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// How mainnet answers eth_estimateGas for a transfer from a holder its issuer blacklisted: Ethereum USDT reverts
// bare, USDC with its reason. A pause reverts the same way.
const (
	usdtBlacklisted = "ethereum-mainnet-usdt-estimategas-from-blacklisted.json"
	usdcBlacklisted = "ethereum-mainnet-usdc-estimategas-from-blacklisted.json"
)

// A treasury holding 5 ETH and 100 of the token, by balanceOf, which a blacklisted holder still answers.
func seedTokenRefusal(t *testing.T) preparationFixture {
	t.Helper()
	fixture := seedPreparationFixture(t)
	// Room on the ledger for two payouts' fee holds.
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "1")
	fundPreparationAccount(t, fixture, fixture.tokenAssetID, "100")
	metaID := uuid.New()
	treasury := testWallet(t, strings.Repeat("1", 64)).GetAddress().Hex()
	testutil.SeedCustodyRoot(t, fixture.db, metaID, fixture.blockchainID, treasury)
	if err := fixture.db.Exec(`
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 0, 'm/44h/60h/0h/0/0', now(), now())`, uuid.New(), treasury, metaID).Error; err != nil {
		t.Fatal(err)
	}
	for asset, balance := range map[uuid.UUID]string{fixture.nativeAssetID: "5", fixture.tokenAssetID: "100"} {
		if err := treasurycustody.Record(t.Context(), fixture.db, treasurycustody.Reading{
			BlockchainID: fixture.blockchainID, ChainAssetID: asset, Position: 0, BlockHash: checkpointBlock,
			Source: treasurycustody.SourceNode, TreasuryBalance: balance,
		}); err != nil {
			t.Fatalf("record custody: %v", err)
		}
	}
	return fixture
}

// Home's "Ready to pay out" for the token, read as the runtime role.
func tokenPayable(t *testing.T, fixture preparationFixture) string {
	t.Helper()
	value := "not listed"
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		networks, err := treasurycustody.Overview(t.Context(), runtime,
			nativeWorker(t, fixture, &fakeOutboundNode{}).PayoutCeilings())
		if err != nil {
			t.Fatalf("overview: %v", err)
		}
		for _, network := range networks {
			for _, row := range network.Assets {
				if row.AssetID == fixture.tokenAssetID {
					value = row.Payable
				}
			}
		}
	})
	return value
}

// The recipient of an ERC-20 transfer's calldata.
func transferRecipient(call ethereum.CallMsg) common.Address {
	if len(call.Data) != 4+32+32 {
		return common.Address{}
	}
	return common.BytesToAddress(call.Data[4+12 : 4+32])
}

func failure(t *testing.T, fixture preparationFixture, withdrawalID uuid.UUID) string {
	t.Helper()
	var got string
	if err := fixture.db.Raw(`
		SELECT status || '/' || COALESCE(failure_code, '-') || '/' || attempt_count || '/' ||
		       (SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = w.id)
		  FROM withdrawals AS w WHERE id = ?`, withdrawalID).Scan(&got).Error; err != nil {
		t.Fatal(err)
	}
	return got
}

// The issuer blacklists the treasury: a payout of the token fails by name on its first attempt rather than
// spending ten, payable reads 0, and once the treasury may send again the next payout pays and payable returns.
func TestAnEVMPayoutOfATokenThatRefusesTheTreasuryFailsAtOnceAndPayableReadsZero(t *testing.T) {
	t.Parallel()
	// The same refusals by eth_call, as the head's questions ask them.
	for recorded, called := range map[string]string{
		usdtBlacklisted: "ethereum-mainnet-usdt-call-from-blacklisted.json",
		usdcBlacklisted: "ethereum-mainnet-usdc-call-from-blacklisted.json",
	} {
		t.Run(recorded, func(t *testing.T) {
			fixture := seedTokenRefusal(t)
			if got := tokenPayable(t, fixture); got != "100" {
				t.Fatalf("premise: payable before any payout = %s, want the custody's 100", got)
			}
			withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "40")
			node := &fakeOutboundNode{
				gasPrice: big.NewInt(1_000_000_000), estimateErr: testutil.RecordedEthCallError(t, recorded),
				callErr: testutil.RecordedEthCallError(t, called),
			}
			asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node},
				func(worker *Worker) { cycle(t, worker, 2) })

			if got := failure(t, fixture, withdrawalID); got != "failed/"+treasurycustody.TokenRefusesTreasury+"/1/0" {
				t.Fatalf("status/failure/attempts/intents = %s, want failed by the token's refusal on its first attempt", got)
			}
			if len(node.calls) != 3 || len(node.sent) != 0 {
				t.Fatalf("asked %d transfers and sent %d, want the estimate, then the transfer and the treasury's own "+
					"at the head, nothing sent", len(node.calls), len(node.sent))
			}
			if got := tokenPayable(t, fixture); got != "0" {
				t.Fatalf("payable = %s while the token refuses the treasury, want 0", got)
			}

			node.estimateErr, node.callErr = nil, nil
			next := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
			asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node},
				func(worker *Worker) { cycle(t, worker, 1) })
			if got := payoutState(t, fixture, next); !strings.HasPrefix(got, "broadcast/1/") {
				t.Fatalf("the next payout once the treasury may send is %s, want broadcast/1", got)
			}
			if got := tokenPayable(t, fixture); got != "98.75" {
				t.Fatalf("payable = %s once the treasury may send, want the 100 less the 1.25 in flight", got)
			}
		})
	}
}

// Another worker records the treasury's refusal it saw at a newer head while this payout's estimate is in flight: the
// passing estimate lifts only a refusal recorded before its claim, so payable stays 0 beside the newer one.
func TestAPassingEVMPayoutEstimateKeepsARefusalRecordedAfterItsClaim(t *testing.T) {
	t.Parallel()
	fixture := seedTokenRefusal(t)
	refuse := func() {
		if err := treasurycustody.RecordTransferRefusal(t.Context(), fixture.db, fixture.blockchainID,
			fixture.tokenAssetID); err != nil {
			t.Error(err)
		}
	}
	refuse()
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
	recorded := false
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000), refuse: func(call ethereum.CallMsg) error {
		if !recorded && transferRecipient(call) == common.HexToAddress(storeDestination) {
			recorded = true
			refuse()
		}
		return nil
	}}
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node},
		func(worker *Worker) { cycle(t, worker, 1) })
	if !recorded {
		t.Fatal("the payout was never estimated, so this proves nothing")
	}
	if got := payoutState(t, fixture, withdrawalID); !strings.HasPrefix(got, "broadcast/1/") {
		t.Fatalf("the payout whose estimate passed is %s, want broadcast/1", got)
	}
	if got := tokenPayable(t, fixture); got != "0" {
		t.Fatalf("payable = %s after a refusal recorded during the estimate, want 0 while it stands", got)
	}
}

// The token refuses only this destination: the payout fails by name at once and the treasury keeps its payable. The
// head holds exactly the amount, so the refusal is not the treasury's balance.
func TestAnEVMPayoutToADestinationTheTokenRefusesFailsAtOnceAndKeepsPayable(t *testing.T) {
	t.Parallel()
	fixture := seedTokenRefusal(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "40")
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000), refuse: func(call ethereum.CallMsg) error {
		if transferRecipient(call) == common.HexToAddress(storeDestination) {
			return testutil.RecordedEthCallError(t, usdcBlacklisted)
		}
		return nil
	}}
	node.headTokens = big.NewInt(40_000_000)
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node},
		func(worker *Worker) { cycle(t, worker, 1) })

	if got := failure(t, fixture, withdrawalID); got != "failed/"+treasurycustody.TokenRefusesTransfer+"/1/0" {
		t.Fatalf("status/failure/attempts/intents = %s, want failed by the transfer's refusal on its first attempt", got)
	}
	askedAtTheHead(t, node, 2)
	if got := tokenPayable(t, fixture); got != "100" {
		t.Fatalf("payable = %s, want the treasury's 100: the token refused the destination, not the treasury", got)
	}
}

// The destination refused and the treasury's own transfer passing lifts a refusal recorded before the payout's claim,
// never one another worker recorded since at a newer head.
func TestADestinationsRefusalKeepsTheTreasurysRecordedAfterTheClaim(t *testing.T) {
	t.Parallel()
	for _, during := range []bool{false, true} {
		t.Run(fmt.Sprintf("recorded after the claim %t", during), func(t *testing.T) {
			fixture := seedTokenRefusal(t)
			refuse := func() {
				if err := treasurycustody.RecordTransferRefusal(t.Context(), fixture.db, fixture.blockchainID,
					fixture.tokenAssetID); err != nil {
					t.Error(err)
				}
			}
			refuse()
			withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "40")
			node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000), refuse: func(call ethereum.CallMsg) error {
				if transferRecipient(call) != common.HexToAddress(storeDestination) {
					return nil
				}
				if during {
					refuse()
				}
				return testutil.RecordedEthCallError(t, usdcBlacklisted)
			}}
			asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node},
				func(worker *Worker) { cycle(t, worker, 1) })
			if got := failure(t, fixture, withdrawalID); got != "failed/"+treasurycustody.TokenRefusesTransfer+"/1/0" {
				t.Fatalf("premise: the payout is %s, want failed by its destination's refusal", got)
			}
			if got := tokenPayable(t, fixture); (got == "0") != during {
				t.Fatalf("payable = %s after the treasury's own transfer passed, want 0 kept: %t", got, during)
			}
		})
	}
}

// The treasury's own estimate goes unanswered: back-pressure, so the payout waits with its attempt refunded.
func TestAnUnansweredTreasuryEstimateSpendsNoAttempt(t *testing.T) {
	t.Parallel()
	fixture := seedTokenRefusal(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "40")
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000), refuse: func(call ethereum.CallMsg) error {
		if transferRecipient(call) == common.HexToAddress(storeDestination) {
			return testutil.RecordedEthCallError(t, usdcBlacklisted)
		}
		return gethrpc.HTTPError{StatusCode: 429, Status: "429 Too Many Requests"}
	}}
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
		for range 3 {
			cycle(t, worker, 1)
			if err := fixture.db.Exec(`UPDATE withdrawals SET next_attempt_at = clock_timestamp()
				WHERE id = ? AND status = 'queued'`, withdrawalID).Error; err != nil {
				t.Fatal(err)
			}
		}
	})
	if got := payoutState(t, fixture, withdrawalID); got != "queued/0/rpc_estimate_failed/0/0" {
		t.Fatalf("after three unanswered estimates the payout is %s, want queued/0/rpc_estimate_failed/0/0", got)
	}
}

// The treasury's token balance was read at the head's block, and every transfer after it was asked at that block.
func askedAtTheHead(t *testing.T, node *fakeOutboundNode, transfers int) {
	t.Helper()
	head, _ := node.HeaderByNumber(t.Context(), nil)
	read := len(node.balanceReads) > 0 && node.balanceReads[len(node.balanceReads)-1].block == head.Hash()
	if !read || len(node.callBlocks) != transfers {
		t.Fatalf("balance read at the head %t, transfers asked there %d, want the balance then %d", read,
			len(node.callBlocks), transfers)
	}
	for _, block := range node.callBlocks {
		if block != head.Hash() {
			t.Fatalf("a transfer was asked at %s, want the head %s whose balance was read", block, head.Hash())
		}
	}
}

// The gate reads the confirmed block's 100, and an outside spend since left the head 10, or nothing: the estimate
// reverts on the balance, as OpenZeppelin tokens and Ethereum USDT's assert answer it. The payout waits refunded,
// blaming neither the destination nor the treasury, and pays once the treasury is funded again.
func TestAnEVMTokenPayoutTheTreasuryNoLongerFundsAtTheHeadWaitsWithoutSpendingAnAttempt(t *testing.T) {
	t.Parallel()
	for name, revert := range map[string]error{
		"openzeppelin": testutil.RecordedRPCError{Code: 3, Message: "execution reverted: ERC20: transfer amount exceeds balance"},
		"usdt":         testutil.RecordedRPCError{Code: -32000, Message: "invalid opcode: INVALID"},
	} {
		for left, held := range map[string]int64{"10 left": 10_000_000, "drained": 0} {
			t.Run(name+"/"+left, func(t *testing.T) {
				fixture := seedTokenRefusal(t)
				withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "40")
				node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000), headTokens: big.NewInt(held),
					refuse: func(call ethereum.CallMsg) error {
						if new(big.Int).SetBytes(call.Data[4+32:]).Cmp(big.NewInt(held)) > 0 {
							return revert
						}
						return nil
					}}
				asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
					cycle(t, worker, 1)
					if got, want := payoutState(t, fixture, withdrawalID),
						"queued/0/"+treasuryHeldBackCode+"/0/0"; got != want || len(node.sent) != 0 {
						t.Fatalf("the payout the head no longer funds is %s after %d sends, want %s after none",
							got, len(node.sent), want)
					}
					if reason := apiWaitingReason(t, fixture.db, fixture.blockchainID, withdrawalID); reason !=
						"treasury_underfunded" {
						t.Fatalf("the payout waits for %q, want treasury_underfunded", reason)
					}
					if got := tokenPayable(t, fixture); got != "100" {
						t.Fatalf("payable = %s, want the custody's 100: nothing refused the treasury", got)
					}
					node.headTokens, node.refuse = nil, nil
					if err := fixture.db.Exec(`UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`,
						withdrawalID).Error; err != nil {
						t.Fatal(err)
					}
					cycle(t, worker, 1)
				})
				if got := payoutState(t, fixture, withdrawalID); !strings.HasPrefix(got, "broadcast/1/") ||
					len(node.sent) != 1 {
					t.Fatalf("once funded the payout is %s after %d sends, want broadcast/1 after 1", got, len(node.sent))
				}
			})
		}
	}
}

// The estimate reverts on a treasury short at its block, and a refill lands before the head is read: the head holds the
// amount and passes the transfer, so the payout waits refunded instead of failing, and pays on the next try.
func TestAnEVMTokenPayoutRefusedOnlyBeforeARefillWaitsWithoutSpendingAnAttempt(t *testing.T) {
	t.Parallel()
	fixture := seedTokenRefusal(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "40")
	refused := false
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000), refuse: func(call ethereum.CallMsg) error {
		if !refused && transferRecipient(call) == common.HexToAddress(storeDestination) {
			refused = true
			return testutil.RecordedRPCError{Code: 3, Message: "execution reverted: ERC20: transfer amount exceeds balance"}
		}
		return nil
	}}
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
		cycle(t, worker, 1)
		if got, want := payoutState(t, fixture, withdrawalID), "queued/0/rpc_estimate_failed/0/0"; got != want {
			t.Fatalf("the payout refused only before the refill is %s, want %s", got, want)
		}
		askedAtTheHead(t, node, 1)
		if err := fixture.db.Exec(`UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`,
			withdrawalID).Error; err != nil {
			t.Fatal(err)
		}
		cycle(t, worker, 1)
	})
	if got := payoutState(t, fixture, withdrawalID); !strings.HasPrefix(got, "broadcast/1/") || len(node.sent) != 1 {
		t.Fatalf("on the next try the payout is %s after %d sends, want broadcast/1 after 1", got, len(node.sent))
	}
}

// After a refused estimate a read at the head goes unanswered: back-pressure, so the payout waits refunded.
func TestAnUnansweredReadAtTheHeadAfterARefusedEstimateSpendsNoAttempt(t *testing.T) {
	t.Parallel()
	unavailable := gethrpc.HTTPError{StatusCode: 429, Status: "429 Too Many Requests"}
	for name, arm := range map[string]func(node *fakeOutboundNode){
		"the head":    func(node *fakeOutboundNode) { node.headerErr = unavailable },
		"the balance": func(node *fakeOutboundNode) { node.headTokenErr = unavailable },
		"the transfer": func(node *fakeOutboundNode) {
			node.refuse = func(call ethereum.CallMsg) error {
				if transferRecipient(call) == common.HexToAddress(storeDestination) {
					return unavailable
				}
				return nil
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := seedTokenRefusal(t)
			withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "40")
			node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000)}
			armed := false
			node.refuse = func(call ethereum.CallMsg) error {
				if transferRecipient(call) != common.HexToAddress(storeDestination) {
					return nil
				}
				// The token refuses the destination; once estimated, what is asked at the head goes unanswered.
				if !armed {
					armed = true
					arm(node)
				}
				return testutil.RecordedEthCallError(t, usdcBlacklisted)
			}
			asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node},
				func(worker *Worker) { cycle(t, worker, 1) })
			if got := payoutState(t, fixture, withdrawalID); got != "queued/0/rpc_estimate_failed/0/0" ||
				len(node.sent) != 0 {
				t.Fatalf("after %s went unanswered the payout is %s after %d sends, want "+
					"queued/0/rpc_estimate_failed/0/0 after none", name, got, len(node.sent))
			}
		})
	}
}
