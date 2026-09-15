package tron

import (
	"context"
	"encoding/hex"
	"strings"
	"testing"

	api "fiatless/pkg/proto/tron/api"
	core "fiatless/pkg/proto/tron/core"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

// stakingTransaction builds one transaction whose single contract is a staking
// operation; body is the already-typed contract message.
func stakingTransaction(
	t *testing.T, txID byte, kind core.Transaction_Contract_ContractType, body proto.Message,
) *api.TransactionExtention {
	t.Helper()
	encoded, err := proto.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return &api.TransactionExtention{
		Txid: rawHash(txID),
		Transaction: &core.Transaction{
			RawData: &core.TransactionRaw{Contract: []*core.Transaction_Contract{{
				Type: kind, Parameter: &anypb.Any{Value: encoded},
			}}},
			Ret: []*core.Transaction_Result{{ContractRet: core.Transaction_Result_SUCCESS}},
		},
	}
}

func soleObservation(t *testing.T, tx *api.TransactionExtention, info *core.TransactionInfo) Observation {
	t.Helper()
	rpc := &fakeTronRPC{
		blocks: map[int64]*api.BlockExtention{40: testBlock(40, 40, 39, tx)},
		infos:  map[int64][]*core.TransactionInfo{40: {info}},
	}
	envelope, err := newTestSource(t, rpc).Block(context.Background(), 40)
	if err != nil {
		t.Fatalf("read staking block: %v", err)
	}
	if len(envelope.Observations) != 1 {
		t.Fatalf("observations = %d, want the staking transaction", len(envelope.Observations))
	}
	return envelope.Observations[0]
}

// TestSourceReadsStakeMovementsOffTheWire pins where each staking amount lives,
// because it is not the same place twice: a freeze names its amount in the
// CONTRACT, while everything the staking system hands back is known only after
// execution and lives in the transaction INFO.
func TestSourceReadsStakeMovementsOffTheWire(t *testing.T) {
	owner, err := NormalizeAddress(hex.EncodeToString(rawAddress(0x11)))
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name         string
		kind         core.Transaction_Contract_ContractType
		body         proto.Message
		info         *core.TransactionInfo
		wantStaked   string
		wantReleased string
		wantContract string
	}{
		{
			name:       "freeze v2 stakes the contract's frozen_balance",
			kind:       core.Transaction_Contract_FreezeBalanceV2Contract,
			body:       &core.FreezeBalanceV2Contract{OwnerAddress: rawAddress(0x11), FrozenBalance: 159_000_000},
			info:       successInfo(0x61, 0),
			wantStaked: "159000000", wantReleased: "0", wantContract: ContractTypeFreezeBalanceV2,
		},
		{
			name:       "freeze v1 stakes the contract's frozen_balance",
			kind:       core.Transaction_Contract_FreezeBalanceContract,
			body:       &core.FreezeBalanceContract{OwnerAddress: rawAddress(0x11), FrozenBalance: 1_000_000, FrozenDuration: 3},
			info:       successInfo(0x62, 280_000),
			wantStaked: "1000000", wantReleased: "0", wantContract: ContractTypeFreezeBalance,
		},
		{
			name:       "unfreeze v2 moves nothing spendable",
			kind:       core.Transaction_Contract_UnfreezeBalanceV2Contract,
			body:       &core.UnfreezeBalanceV2Contract{OwnerAddress: rawAddress(0x11), UnfreezeBalance: 99_000_000},
			info:       successInfo(0x63, 0),
			wantStaked: "0", wantReleased: "0", wantContract: ContractTypeUnfreezeBalanceV2,
		},
		{
			name:       "withdraw-expire-unfreeze releases the info's withdraw_expire_amount",
			kind:       core.Transaction_Contract_WithdrawExpireUnfreezeContract,
			body:       &core.WithdrawExpireUnfreezeContract{OwnerAddress: rawAddress(0x11)},
			info:       &core.TransactionInfo{Id: rawHash(0x64), Result: core.TransactionInfo_SUCESS, WithdrawExpireAmount: 163_000_000},
			wantStaked: "0", wantReleased: "163000000", wantContract: ContractTypeWithdrawExpireUnfreeze,
		},
		{
			name:       "unfreeze v1 releases the info's unfreeze_amount",
			kind:       core.Transaction_Contract_UnfreezeBalanceContract,
			body:       &core.UnfreezeBalanceContract{OwnerAddress: rawAddress(0x11)},
			info:       &core.TransactionInfo{Id: rawHash(0x65), Result: core.TransactionInfo_SUCESS, UnfreezeAmount: 7_000_000},
			wantStaked: "0", wantReleased: "7000000", wantContract: ContractTypeUnfreezeBalance,
		},
		{
			name:       "reward withdrawal releases the info's withdraw_amount",
			kind:       core.Transaction_Contract_WithdrawBalanceContract,
			body:       &core.WithdrawBalanceContract{OwnerAddress: rawAddress(0x11)},
			info:       &core.TransactionInfo{Id: rawHash(0x66), Result: core.TransactionInfo_SUCESS, WithdrawAmount: 12_345},
			wantStaked: "0", wantReleased: "12345", wantContract: ContractTypeWithdrawBalance,
		},
		{
			name:       "cancel-all-unfreeze releases only what had already expired",
			kind:       core.Transaction_Contract_CancelAllUnfreezeV2Contract,
			body:       &core.CancelAllUnfreezeV2Contract{OwnerAddress: rawAddress(0x11)},
			info:       &core.TransactionInfo{Id: rawHash(0x67), Result: core.TransactionInfo_SUCESS, WithdrawExpireAmount: 5, CancelUnfreezeV2Amount: map[string]int64{"BANDWIDTH": 400}},
			wantStaked: "0", wantReleased: "5", wantContract: ContractTypeCancelAllUnfreezeV2,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := soleObservation(t, stakingTransaction(t, test.info.Id[31], test.kind, test.body), test.info)
			if got.From != owner {
				t.Fatalf("From = %q, want the owner %q", got.From, owner)
			}
			if got.ContractType != test.wantContract {
				t.Fatalf("ContractType = %q, want %q", got.ContractType, test.wantContract)
			}
			if got.StakedSun != test.wantStaked || got.ReleasedSun != test.wantReleased {
				t.Fatalf("staked/released = %q/%q, want %q/%q",
					got.StakedSun, got.ReleasedSun, test.wantStaked, test.wantReleased)
			}
			if got.ValueSun != "0" {
				t.Fatalf("a staking contract carried a transfer value %q", got.ValueSun)
			}
		})
	}
}

// TestSourceRefusesANegativeStakeAmount: the wire is int64 and a negative
// freeze would post a credit for money the owner never had.
func TestSourceRefusesANegativeStakeAmount(t *testing.T) {
	tx := stakingTransaction(t, 0x68, core.Transaction_Contract_FreezeBalanceV2Contract,
		&core.FreezeBalanceV2Contract{OwnerAddress: rawAddress(0x11), FrozenBalance: -1})
	rpc := &fakeTronRPC{
		blocks: map[int64]*api.BlockExtention{41: testBlock(41, 41, 40, tx)},
		infos:  map[int64][]*core.TransactionInfo{41: {successInfo(0x68, 0)}},
	}
	if _, err := newTestSource(t, rpc).Block(context.Background(), 41); err == nil ||
		!strings.Contains(err.Error(), "negative") {
		t.Fatalf("negative freeze error = %v, want a refusal naming the sign", err)
	}
}

// TestSourceDropsAnUnreadableFreeStakeLikeAnyOtherContract keeps the long-tail
// rule intact for the staking arm: a body whose owner cannot be read is refused
// when it charged a fee and dropped when it cost nothing.
func TestSourceDropsAnUnreadableFreeStakeLikeAnyOtherContract(t *testing.T) {
	opaque := &api.TransactionExtention{
		Txid: rawHash(0x69),
		Transaction: &core.Transaction{
			RawData: &core.TransactionRaw{Contract: []*core.Transaction_Contract{{
				Type: core.Transaction_Contract_FreezeBalanceV2Contract, Parameter: &anypb.Any{Value: nil},
			}}},
			Ret: []*core.Transaction_Result{{ContractRet: core.Transaction_Result_SUCCESS}},
		},
	}
	charged := &fakeTronRPC{
		blocks: map[int64]*api.BlockExtention{42: testBlock(42, 42, 41, opaque)},
		infos:  map[int64][]*core.TransactionInfo{42: {successInfo(0x69, 100)}},
	}
	if _, err := newTestSource(t, charged).Block(context.Background(), 42); err == nil ||
		!strings.Contains(err.Error(), "no readable payer") {
		t.Fatalf("unattributable staking fee error = %v", err)
	}
	free := &fakeTronRPC{
		blocks: map[int64]*api.BlockExtention{43: testBlock(43, 43, 42, opaque)},
		infos:  map[int64][]*core.TransactionInfo{43: {successInfo(0x69, 0)}},
	}
	quiet, err := newTestSource(t, free).Block(context.Background(), 43)
	if err != nil {
		t.Fatalf("read free unreadable stake: %v", err)
	}
	if len(quiet.Observations) != 0 {
		t.Fatalf("free unreadable stake produced %d observations", len(quiet.Observations))
	}
}
