package tron

import (
	"testing"

	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// Each body the scanner reads takes java's last value for a field repeated behind a tag past 32 bits.
func TestEveryContractBodyIsReadWithJavasRules(t *testing.T) {
	wrapped := func(field protowire.Number, wireType protowire.Type) []byte {
		return protowire.AppendVarint(nil, protowire.EncodeTag(field, wireType)|1<<32)
	}
	value := func(field protowire.Number, v uint64) []byte {
		return protowire.AppendVarint(wrapped(field, protowire.VarintType), v)
	}
	address := func(field protowire.Number, seed byte) []byte {
		return protowire.AppendBytes(wrapped(field, protowire.BytesType), rawAddress(seed))
	}
	marshal := func(message proto.Message, tail ...byte) []byte {
		encoded, err := proto.Marshal(message)
		if err != nil {
			t.Fatal(err)
		}
		return append(encoded, tail...)
	}
	newContract := marshal(&core.SmartContract{CallValue: 1_000_000_000}, value(5, 2)...)

	for _, c := range []struct {
		name  string
		kind  core.Transaction_Contract_ContractType
		body  []byte
		check func(Observation) bool
	}{
		{"a call value", core.Transaction_Contract_TriggerSmartContract, marshal(&core.TriggerSmartContract{
			OwnerAddress: rawAddress(1), ContractAddress: rawAddress(2), CallValue: 1_000_000_000,
		}, value(3, 1)...), func(o Observation) bool { return o.ValueSun == "1" }},
		{"a deployment's call value", core.Transaction_Contract_CreateSmartContract, protowire.AppendBytes(
			protowire.AppendTag(marshal(&core.CreateSmartContract{OwnerAddress: rawAddress(1)}), 2, protowire.BytesType),
			newContract), func(o Observation) bool { return o.ValueSun == "2" }},
		{"a stake 1.0 freeze", core.Transaction_Contract_FreezeBalanceContract, marshal(&core.FreezeBalanceContract{
			OwnerAddress: rawAddress(1), FrozenBalance: 1_000_000_000,
		}, value(2, 3)...), func(o Observation) bool { return o.StakedSun == "3" }},
		{"a stake 2.0 freeze", core.Transaction_Contract_FreezeBalanceV2Contract, marshal(&core.FreezeBalanceV2Contract{
			OwnerAddress: rawAddress(1), FrozenBalance: 1_000_000_000,
		}, value(2, 4)...), func(o Observation) bool { return o.StakedSun == "4" }},
		{"a staking owner", core.Transaction_Contract_UnfreezeBalanceV2Contract, marshal(&core.UnfreezeBalanceV2Contract{
			OwnerAddress: rawAddress(1), UnfreezeBalance: 5,
		}, address(1, 9)...), func(o Observation) bool { return o.From == base58Of(t, 9) }},
		{"a delegation's owner", core.Transaction_Contract_DelegateResourceContract, marshal(&core.DelegateResourceContract{
			OwnerAddress: rawAddress(1), Balance: 5, ReceiverAddress: rawAddress(2),
		}, address(1, 9)...), func(o Observation) bool { return o.From == base58Of(t, 9) }},
		{"a TRC-10 transfer's owner, field 2", core.Transaction_Contract_TransferAssetContract, marshal(
			&core.TransferAssetContract{
				AssetName: []byte("1007445"), OwnerAddress: rawAddress(1), ToAddress: rawAddress(2), Amount: 5,
			}, address(2, 9)...), func(o Observation) bool { return o.From == base58Of(t, 9) }},
	} {
		transaction := stakingTransaction(t, 7, c.kind, &core.TransferContract{})
		transaction.Transaction.RawData.Contract[0].Parameter.Value = c.body
		if observation := soleObservation(t, transaction, successInfo(7, 100)); !c.check(observation) {
			t.Errorf("%s: observation %+v does not carry java's last value", c.name, observation)
		}
	}
}
