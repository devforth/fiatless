package treasuryreaders

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"math/big"
	"strings"
	"testing"

	tronaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/address"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"

	"google.golang.org/grpc"
)

// java-tron's solidity service as its client sees it: answers what it was given and keeps what it was asked.
// The connection itself is tested where the chain composes it (internal/app/chains).
type soliditySpy struct {
	api.WalletSolidityClient
	block   *api.BlockExtention
	account *core.Account
	call    *api.TransactionExtention
	asked   []any
}

func (s *soliditySpy) GetNowBlock2(
	_ context.Context, request *api.EmptyMessage, _ ...grpc.CallOption,
) (*api.BlockExtention, error) {
	s.asked = append(s.asked, request)
	return s.block, nil
}

func (s *soliditySpy) GetAccount(_ context.Context, request *core.Account, _ ...grpc.CallOption) (*core.Account, error) {
	s.asked = append(s.asked, request)
	return s.account, nil
}

func (s *soliditySpy) TriggerConstantContract(
	_ context.Context, request *core.TriggerSmartContract, _ ...grpc.CallOption,
) (*api.TransactionExtention, error) {
	s.asked = append(s.asked, request)
	return s.call, nil
}

// The full node's wallet, which alone answers a balance at a block.
type walletSpy struct {
	api.WalletClient
	answer *core.AccountBalanceResponse
	err    error
	asked  []*core.AccountBalanceRequest
}

func (s *walletSpy) GetAccountBalance(
	_ context.Context, request *core.AccountBalanceRequest, _ ...grpc.CallOption,
) (*core.AccountBalanceResponse, error) {
	s.asked = append(s.asked, request)
	return s.answer, s.err
}

// A Nile solidified block as the node served it.
func solidifiedBlock(t *testing.T) *api.BlockExtention {
	t.Helper()
	id, err := hex.DecodeString("00000000043f2bb6cce5d3dbc0c3d7ad7af84ab3e22e42875bb9ee6641ee0d30")
	if err != nil {
		t.Fatal(err)
	}
	header := &core.BlockHeader{RawData: &core.BlockHeaderRaw{Number: 71_248_822}}
	return &api.BlockExtention{Blockid: id, BlockHeader: header}
}

func solidifiedHead() scan.Head {
	return scan.Head{Position: 71_248_822, Hash: "00000000043f2bb6cce5d3dbc0c3d7ad7af84ab3e22e42875bb9ee6641ee0d30"}
}

// Nile's answer for its treasury at a later block: unchanged since the block it last moved in.
const lastMovedID = "00000000043ad26530392ce1e3b839b5493c6c525de501554eca3bdc7f74fa5d"

func balanceSince(t *testing.T, sun, number int64, id string) *core.AccountBalanceResponse {
	t.Helper()
	hash, err := hex.DecodeString(id)
	if err != nil {
		t.Fatal(err)
	}
	return &core.AccountBalanceResponse{
		Balance: sun, BlockIdentifier: &core.BlockBalanceTrace_BlockIdentifier{Hash: hash, Number: number},
	}
}

func balanceWord(sun int64) [][]byte {
	return [][]byte{new(big.Int).SetInt64(sun).FillBytes(make([]byte, 32))}
}

func decodeTron(t *testing.T, address string) []byte {
	t.Helper()
	decoded, err := tronaddress.NewTronAddressFromBase58(address)
	if err != nil {
		t.Fatal(err)
	}
	return decoded.Bytes()
}

func TestTronSolidityReadsTheSolidifiedState(t *testing.T) {
	spy := &soliditySpy{block: solidifiedBlock(t)}
	// Each stake a power of two, so a term left out or counted twice shows in the sum.
	spy.account = &core.Account{
		Balance:                              2_061_889_039,
		FrozenV2:                             []*core.Account_FreezeV2{{Amount: 1}, {Type: core.ResourceCode_ENERGY, Amount: 2}},
		UnfrozenV2:                           []*core.Account_UnFreezeV2{{UnfreezeAmount: 4}},
		DelegatedFrozenV2BalanceForBandwidth: 8,
		Frozen:                               []*core.Account_Frozen{{FrozenBalance: 32}},
		DelegatedFrozenBalanceForBandwidth:   128,
		TronPower:                            &core.Account_Frozen{FrozenBalance: 512},
		AccountResource: &core.Account_AccountResource{
			DelegatedFrozenV2BalanceForEnergy: 16,
			FrozenBalanceForEnergy:            &core.Account_Frozen{FrozenBalance: 64},
			DelegatedFrozenBalanceForEnergy:   256,
			// Delegated to us by others: theirs, not ours.
			AcquiredDelegatedFrozenV2BalanceForEnergy: 1 << 11,
			AcquiredDelegatedFrozenBalanceForEnergy:   1 << 13,
		},
		AcquiredDelegatedFrozenV2BalanceForBandwidth: 1 << 10,
		AcquiredDelegatedFrozenBalanceForBandwidth:   1 << 12,
		// Rewards not yet claimed, and a TRC-10 issuer's frozen supply: no TRX staked.
		Allowance:    1 << 14,
		FrozenSupply: []*core.Account_Frozen{{FrozenBalance: 1 << 15}},
	}
	spy.call = &api.TransactionExtention{Result: &api.Return{Result: true}, ConstantResult: balanceWord(7_250_000)}
	wallet := &walletSpy{answer: balanceSince(t, 2_061_889_039, 70_963_813, lastMovedID)}
	node := &TronSolidity{client: spy, wallet: wallet}
	ctx := context.Background()

	head, err := node.SolidifiedHead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if head != solidifiedHead() {
		t.Fatalf("head = %+v, want the block in Tron's stored spelling", head)
	}
	account, err := node.Account(ctx, tronFamily.treasury, head)
	if err != nil {
		t.Fatal(err)
	}
	if account.Spendable.Int64() != 2_061_889_039 || account.Staked.Int64() != 1023 ||
		account.Since != (scan.Head{Position: 70_963_813, Hash: lastMovedID}) || account.Unbound != nil {
		t.Fatalf("account = %s spendable since %+v (unbound: %v), %s staked; want 2061889039 since the block it "+
			"last moved in, and the 1023 our stake holds", account.Spendable, account.Since, account.Unbound,
			account.Staked)
	}
	balance, err := node.TRC20Balance(ctx, tronFamily.token, tronFamily.treasury)
	if err != nil {
		t.Fatal(err)
	}
	if balance.Int64() != 7_250_000 {
		t.Fatalf("token balance = %s, want 7250000", balance)
	}

	treasury, token := decodeTron(t, tronFamily.treasury), decodeTron(t, tronFamily.token)
	if asked := spy.asked[1].(*core.Account); !bytes.Equal(asked.GetAddress(), treasury) {
		t.Fatalf("asked for account %x, want the treasury %x", asked.GetAddress(), treasury)
	}
	if len(wallet.asked) != 1 {
		t.Fatalf("the balance history was asked %d times, want once", len(wallet.asked))
	}
	at := wallet.asked[0]
	if !bytes.Equal(at.GetAccountIdentifier().GetAddress(), treasury) ||
		hex.EncodeToString(at.GetBlockIdentifier().GetHash()) != head.Hash ||
		at.GetBlockIdentifier().GetNumber() != int64(head.Position) {
		t.Fatalf("the balance was asked for %x at %d (%x), want the treasury at the solidified block %d (%s)",
			at.GetAccountIdentifier().GetAddress(), at.GetBlockIdentifier().GetNumber(),
			at.GetBlockIdentifier().GetHash(), head.Position, head.Hash)
	}
	call := spy.asked[2].(*core.TriggerSmartContract)
	data := "70a08231" + strings.Repeat("0", 24) + hex.EncodeToString(treasury[1:])
	if !bytes.Equal(call.GetOwnerAddress(), treasury) || !bytes.Equal(call.GetContractAddress(), token) ||
		hex.EncodeToString(call.GetData()) != data {
		t.Fatalf("balanceOf call = owner %x contract %x data %x, want the treasury's balance of %x",
			call.GetOwnerAddress(), call.GetContractAddress(), call.GetData(), token)
	}
}

// An account the chain has not created answers empty, and holds nothing; with no change to name, the answer names
// the block asked for.
func TestTronSolidityReadsAMissingAccountAsEmpty(t *testing.T) {
	head := solidifiedHead()
	node := &TronSolidity{
		client: &soliditySpy{account: &core.Account{}},
		wallet: &walletSpy{answer: balanceSince(t, 0, int64(head.Position), head.Hash)},
	}
	account, err := node.Account(context.Background(), tronFamily.treasury, head)
	if err != nil {
		t.Fatal(err)
	}
	if account.Spendable.Sign() != 0 || account.Staked.Sign() != 0 || account.Since != head || account.Unbound != nil {
		t.Fatalf("a missing account = %s spendable since %+v (unbound: %v), %s staked; want nothing, at the block "+
			"asked", account.Spendable, account.Since, account.Unbound, account.Staked)
	}
}

// A deposit address's spendable TRX in the solidified state, which a stake does not count in; a negative is refused.
func TestTronSolidityReadsTheSolidifiedSpendableBalance(t *testing.T) {
	spy := &soliditySpy{account: &core.Account{Balance: 12_000_000, FrozenV2: []*core.Account_FreezeV2{{Amount: 4}}}}
	node := &TronSolidity{client: spy}
	balance, err := node.SolidifiedBalance(context.Background(), tronFamily.ours)
	if err != nil || balance.Int64() != 12_000_000 {
		t.Fatalf("balance = %v, %v; want 12000000", balance, err)
	}
	if asked := spy.asked[0].(*core.Account); !bytes.Equal(asked.GetAddress(), decodeTron(t, tronFamily.ours)) {
		t.Fatalf("asked for account %x, want the deposit address", asked.GetAddress())
	}
	spy.account = &core.Account{Balance: -1}
	if balance, err := node.SolidifiedBalance(context.Background(), tronFamily.ours); err == nil {
		t.Fatalf("a negative balance read as %s", balance)
	}
}

// A node without balance history answers 0 at every block (TronGrid mainnet, 2026-09-26), and one without the API or
// the block fails: the balance is the solidified account's, with no block to bind it.
func TestTronSolidityReadsTheSolidifiedAccountWhereTheNodeGivesNoBalanceAtABlock(t *testing.T) {
	head := solidifiedHead()
	unavailable := errors.New("number: 71248822 is not found")
	for name, tc := range map[string]struct {
		wallet *walletSpy
		reason string
	}{
		"no balance history": {
			wallet: &walletSpy{answer: balanceSince(t, 0, int64(head.Position), head.Hash)},
			reason: "the Tron balance at block 71248822 is 0 sun, the solidified account's 2061889039 sun",
		},
		"an error": {
			wallet: &walletSpy{err: unavailable},
			reason: "read the Tron balance at block 71248822: number: 71248822 is not found",
		},
	} {
		node := &TronSolidity{
			client: &soliditySpy{account: &core.Account{
				Balance: 2_061_889_039, FrozenV2: []*core.Account_FreezeV2{{Amount: 4_000_000_000}},
			}},
			wallet: tc.wallet,
		}
		account, err := node.Account(context.Background(), tronFamily.treasury, head)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if account.Spendable.Int64() != 2_061_889_039 || account.Staked.Int64() != 4_000_000_000 ||
			account.Since != (scan.Head{}) {
			t.Fatalf("%s: account = %s spendable since %+v, %s staked; want the solidified 2061889039 at no block, "+
				"and its 4000000000 staked", name, account.Spendable, account.Since, account.Staked)
		}
		if account.Unbound == nil || account.Unbound.Error() != tc.reason ||
			tc.wallet.err != nil && !errors.Is(account.Unbound, tc.wallet.err) {
			t.Fatalf("%s: unbound because %v, want %q", name, account.Unbound, tc.reason)
		}
	}
}

// A balance-at-a-block read its run cut is no answer: an error, never the unbound fallback the node did not choose.
func TestTronSolidityCallsACutBalanceAtABlockNoAnswer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	node := &TronSolidity{client: &soliditySpy{account: &core.Account{Balance: 2_061_889_039}},
		wallet: &walletSpy{err: ctx.Err()}}
	if account, err := node.Account(ctx, tronFamily.treasury, solidifiedHead()); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cut read = %+v, %v; want the cut", account, err)
	}
}

func TestTronSolidityRefusesAnswersThatAreNoReading(t *testing.T) {
	id := solidifiedBlock(t).GetBlockid()
	header := func(number int64) *core.BlockHeader {
		return &core.BlockHeader{RawData: &core.BlockHeaderRaw{Number: number}}
	}
	for name, tc := range map[string]struct {
		block   *api.BlockExtention
		refusal string
	}{
		"no header":         {&api.BlockExtention{Blockid: id}, "returned no block"},
		"a negative number": {&api.BlockExtention{Blockid: id, BlockHeader: header(-1)}, "returned no block"},
		"no block id":       {&api.BlockExtention{BlockHeader: header(71_248_822)}, "solidified block's id"},
	} {
		node := &TronSolidity{client: &soliditySpy{block: tc.block}}
		if head, err := node.SolidifiedHead(context.Background()); err == nil || !strings.Contains(err.Error(), tc.refusal) {
			t.Fatalf("%s: read as head %+v, %v; want %q", name, head, err, tc.refusal)
		}
	}
	head := solidifiedHead()
	for name, account := range map[string]*core.Account{
		"a negative frozen amount": {FrozenV2: []*core.Account_FreezeV2{{Amount: 8}, {Amount: -1}}},
		"a negative unlocking":     {UnfrozenV2: []*core.Account_UnFreezeV2{{UnfreezeAmount: -1}}},
	} {
		node := &TronSolidity{
			client: &soliditySpy{account: account},
			wallet: &walletSpy{answer: balanceSince(t, 0, int64(head.Position), head.Hash)},
		}
		if got, err := node.Account(context.Background(), tronFamily.treasury, head); err == nil ||
			!strings.Contains(err.Error(), "negative stake") {
			t.Fatalf("%s: read as %+v, %v", name, got, err)
		}
	}
	for name, tc := range map[string]struct {
		at      scan.Head
		answer  *core.AccountBalanceResponse
		refusal string
	}{
		"another balance": {
			at: head, answer: balanceSince(t, 2_061_889_038, 70_963_813, lastMovedID),
			refusal: "is 2061889038 sun, the solidified account's 2061889039 sun",
		},
		"no block named": {
			at: head, answer: &core.AccountBalanceResponse{Balance: 2_061_889_039}, refusal: "names no block",
		},
		"a short block id": {
			at: head, answer: balanceSince(t, 2_061_889_039, 70_963_813, lastMovedID[2:]), refusal: "names no block",
		},
		"a negative block number": {
			at: head, answer: balanceSince(t, 2_061_889_039, -1, lastMovedID), refusal: "names no block",
		},
		"a megabyte for the id": {
			at: head, answer: balanceSince(t, 2_061_889_039, 7, strings.Repeat("ab", 1<<20)),
			refusal: "names no block: number 7, an id of 1048576 bytes",
		},
		"a block with no id to ask at": {
			at:      scan.Head{Position: head.Position, Hash: "not-hex"},
			answer:  balanceSince(t, 2_061_889_039, 70_963_813, lastMovedID),
			refusal: "the Tron block 71248822's id",
		},
	} {
		node := &TronSolidity{
			client: &soliditySpy{account: &core.Account{Balance: 2_061_889_039}},
			wallet: &walletSpy{answer: tc.answer},
		}
		if got, err := node.Account(context.Background(), tronFamily.treasury, tc.at); err == nil ||
			!strings.Contains(err.Error(), tc.refusal) || len(err.Error()) > 256 {
			t.Fatalf("%s: read as %+v, %.300v; want %q", name, got, err, tc.refusal)
		}
	}
	for name, call := range map[string]*api.TransactionExtention{
		"a reverted call": {Result: &api.Return{Message: []byte("REVERT")}, ConstantResult: balanceWord(5)},
		// A message is the node's text, which a proxy's page can fill with the request's keyed path.
		"a page for its message": {Result: &api.Return{Message: []byte("Cannot POST /wallet/SECRETKEY " +
			strings.Repeat("x", 4096))}, ConstantResult: balanceWord(5)},
		"no status":    {ConstantResult: balanceWord(5)},
		"two words":    {Result: &api.Return{Result: true}, ConstantResult: append(balanceWord(5), balanceWord(6)...)},
		"a short word": {Result: &api.Return{Result: true}, ConstantResult: [][]byte{make([]byte, 31)}},
	} {
		node := &TronSolidity{client: &soliditySpy{call: call}}
		balance, err := node.TRC20Balance(context.Background(), tronFamily.token, tronFamily.treasury)
		if err == nil || !strings.Contains(err.Error(), "gave no balance") || strings.Contains(err.Error(), "SECRETKEY") {
			t.Fatalf("%s: read as balance %s, %.200v", name, balance, err)
		}
	}
}
