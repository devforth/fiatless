package treasuryreaders

import (
	"bytes"
	"context"
	"encoding/hex"
	"math/big"
	"strings"
	"testing"

	tronaddress "fiatless/pkg/blockchains/tron/address"
	api "fiatless/pkg/proto/tron/api"
	core "fiatless/pkg/proto/tron/core"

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
	node := &TronSolidity{client: spy}
	ctx := context.Background()

	head, err := node.SolidifiedHead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if head.Position != 71_248_822 || head.Hash != "00000000043f2bb6cce5d3dbc0c3d7ad7af84ab3e22e42875bb9ee6641ee0d30" {
		t.Fatalf("head = %+v, want the block in Tron's stored spelling", head)
	}
	account, err := node.Account(ctx, tronFamily.treasury)
	if err != nil {
		t.Fatal(err)
	}
	if account.Spendable.Int64() != 2_061_889_039 || account.Staked.Int64() != 1023 {
		t.Fatalf("account = %s spendable, %s staked; want 2061889039 and the 1023 our stake holds",
			account.Spendable, account.Staked)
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
	call := spy.asked[2].(*core.TriggerSmartContract)
	data := "70a08231" + strings.Repeat("0", 24) + hex.EncodeToString(treasury[1:])
	if !bytes.Equal(call.GetOwnerAddress(), treasury) || !bytes.Equal(call.GetContractAddress(), token) ||
		hex.EncodeToString(call.GetData()) != data {
		t.Fatalf("balanceOf call = owner %x contract %x data %x, want the treasury's balance of %x",
			call.GetOwnerAddress(), call.GetContractAddress(), call.GetData(), token)
	}
}

// An account the chain has not created answers empty, and holds nothing.
func TestTronSolidityReadsAMissingAccountAsEmpty(t *testing.T) {
	node := &TronSolidity{client: &soliditySpy{account: &core.Account{}}}
	account, err := node.Account(context.Background(), tronFamily.treasury)
	if err != nil {
		t.Fatal(err)
	}
	if account.Spendable.Sign() != 0 || account.Staked.Sign() != 0 {
		t.Fatalf("a missing account = %s spendable, %s staked; want nothing", account.Spendable, account.Staked)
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
	for name, account := range map[string]*core.Account{
		"a negative frozen amount": {FrozenV2: []*core.Account_FreezeV2{{Amount: 8}, {Amount: -1}}},
		"a negative unlocking":     {UnfrozenV2: []*core.Account_UnFreezeV2{{UnfreezeAmount: -1}}},
	} {
		node := &TronSolidity{client: &soliditySpy{account: account}}
		if got, err := node.Account(context.Background(), tronFamily.treasury); err == nil ||
			!strings.Contains(err.Error(), "negative stake") {
			t.Fatalf("%s: read as %+v, %v", name, got, err)
		}
	}
	for name, call := range map[string]*api.TransactionExtention{
		"a reverted call": {Result: &api.Return{Message: []byte("REVERT")}, ConstantResult: balanceWord(5)},
		"no status":       {ConstantResult: balanceWord(5)},
		"two words":       {Result: &api.Return{Result: true}, ConstantResult: append(balanceWord(5), balanceWord(6)...)},
		"a short word":    {Result: &api.Return{Result: true}, ConstantResult: [][]byte{make([]byte, 31)}},
	} {
		node := &TronSolidity{client: &soliditySpy{call: call}}
		balance, err := node.TRC20Balance(context.Background(), tronFamily.token, tronFamily.treasury)
		if err == nil || !strings.Contains(err.Error(), "gave no balance") {
			t.Fatalf("%s: read as balance %s, %v", name, balance, err)
		}
	}
}
