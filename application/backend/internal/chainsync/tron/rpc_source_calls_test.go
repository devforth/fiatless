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

func contractCall(t *testing.T, txID, owner, contract byte, callValue int64, succeeded bool) *api.TransactionExtention {
	t.Helper()
	body, err := proto.Marshal(&core.TriggerSmartContract{
		OwnerAddress: rawAddress(owner), ContractAddress: rawAddress(contract), CallValue: callValue,
	})
	if err != nil {
		t.Fatal(err)
	}
	ret := core.Transaction_Result_SUCCESS
	if !succeeded {
		ret = core.Transaction_Result_REVERT
	}
	return &api.TransactionExtention{
		Txid: rawHash(txID),
		Transaction: &core.Transaction{
			RawData: &core.TransactionRaw{Contract: []*core.Transaction_Contract{{
				Type: core.Transaction_Contract_TriggerSmartContract, Parameter: &anypb.Any{Value: body},
			}}},
			Ret: []*core.Transaction_Result{{ContractRet: ret}},
		},
	}
}

func internalLeg(caller, to byte, rejected bool, values ...*core.InternalTransaction_CallValueInfo) *core.InternalTransaction {
	return &core.InternalTransaction{
		CallerAddress: rawAddress(caller), TransferToAddress: rawAddress(to),
		CallValueInfo: values, Rejected: rejected, Note: []byte("call"),
	}
}

func trx(sun int64) *core.InternalTransaction_CallValueInfo {
	return &core.InternalTransaction_CallValueInfo{CallValue: sun, TokenId: ""}
}

func trc10(sun int64) *core.InternalTransaction_CallValueInfo {
	return &core.InternalTransaction_CallValueInfo{CallValue: sun, TokenId: "1000001"}
}

func base58Of(t *testing.T, seed byte) string {
	t.Helper()
	normalized, err := NormalizeAddress(hex.EncodeToString(rawAddress(seed)))
	if err != nil {
		t.Fatal(err)
	}
	return normalized
}

func TestSourceReadsCallValueOffTheTriggerContract(t *testing.T) {
	got := soleObservation(t, contractCall(t, 0x70, 0x11, 0xcc, 100_000_000, true), successInfo(0x70, 8_689_380))
	if got.ContractType != ContractTypeTriggerSmart || got.From != base58Of(t, 0x11) {
		t.Fatalf("call identity = %#v", got)
	}
	if got.To == nil || *got.To != base58Of(t, 0xcc) {
		t.Fatalf("call recipient = %v, want the contract", got.To)
	}
	if got.ValueSun != "100000000" {
		t.Fatalf("ValueSun = %q, want the call_value 100000000", got.ValueSun)
	}
}

func TestSourceReadsInternalTRXLegsFromTheInfo(t *testing.T) {
	info := successInfo(0x71, 0)
	info.InternalTransactions = []*core.InternalTransaction{
		internalLeg(0xcc, 0x11, false, trx(1_000_000)),     // 0: refund to the owner
		internalLeg(0xcc, 0x22, false, trc10(999)),         // 1: a TRC-10 leg, not TRX
		internalLeg(0xcc, 0x33, true, trx(5_000_000)),      // 2: rejected
		internalLeg(0xcc, 0x44, false, trc10(7), trx(250)), // 3: mixed; only the TRX part counts
		internalLeg(0xcc, 0x55, false),                     // 4: no value at all
	}
	got := soleObservation(t, contractCall(t, 0x71, 0x11, 0xcc, 0, true), info)
	if len(got.InternalTransfers) != 2 {
		t.Fatalf("internal transfers = %#v, want the two TRX legs", got.InternalTransfers)
	}
	first, second := got.InternalTransfers[0], got.InternalTransfers[1]
	if first.Index != 0 || first.From != base58Of(t, 0xcc) || first.To != base58Of(t, 0x11) || first.ValueSun != "1000000" {
		t.Fatalf("first leg = %#v", first)
	}
	if second.Index != 3 || second.To != base58Of(t, 0x44) || second.ValueSun != "250" {
		t.Fatalf("second leg = %#v, want position 3 and only the TRX part", second)
	}
}

func TestSourceSurfacesNoInternalLegsOnAFailedCall(t *testing.T) {
	info := successInfo(0x72, 1234)
	info.InternalTransactions = []*core.InternalTransaction{internalLeg(0xcc, 0x11, false, trx(1_000_000))}
	got := soleObservation(t, contractCall(t, 0x72, 0x11, 0xcc, 40_000_000, false), info)
	if got.Succeeded {
		t.Fatal("a reverted call was reported as succeeded")
	}
	if len(got.InternalTransfers) != 0 {
		t.Fatalf("a reverted call surfaced internal transfers: %#v", got.InternalTransfers)
	}
	// The call_value still travels (the decoder gates it on success), and the
	// energy was still charged.
	if got.ValueSun != "40000000" || got.FeeSun != "1234" {
		t.Fatalf("reverted call value/fee = %q/%q", got.ValueSun, got.FeeSun)
	}
}

func TestSourceRefusesNegativeCallAmounts(t *testing.T) {
	negativeCall := &fakeTronRPC{
		blocks: map[int64]*api.BlockExtention{50: testBlock(50, 50, 49, contractCall(t, 0x73, 0x11, 0xcc, -1, true))},
		infos:  map[int64][]*core.TransactionInfo{50: {successInfo(0x73, 0)}},
	}
	if _, err := newTestSource(t, negativeCall).Block(context.Background(), 50); err == nil ||
		!strings.Contains(err.Error(), "negative") {
		t.Fatalf("negative call_value error = %v", err)
	}
	info := successInfo(0x74, 0)
	info.InternalTransactions = []*core.InternalTransaction{internalLeg(0xcc, 0x11, false, trx(-1))}
	negativeLeg := &fakeTronRPC{
		blocks: map[int64]*api.BlockExtention{51: testBlock(51, 51, 50, contractCall(t, 0x74, 0x11, 0xcc, 0, true))},
		infos:  map[int64][]*core.TransactionInfo{51: {info}},
	}
	if _, err := newTestSource(t, negativeLeg).Block(context.Background(), 51); err == nil ||
		!strings.Contains(err.Error(), "negative") {
		t.Fatalf("negative internal leg error = %v", err)
	}
}

func notedLeg(note string, caller, to byte, values ...*core.InternalTransaction_CallValueInfo) *core.InternalTransaction {
	leg := internalLeg(caller, to, false, values...)
	leg.Note = []byte(note)
	return leg
}

func TestSourceSurfacesOnlyTheLegsThatMoveSpendableTRX(t *testing.T) {
	info := successInfo(0x75, 0)
	info.InternalTransactions = []*core.InternalTransaction{
		notedLeg("delegateResourceOfEnergy", 0xcc, 0x11, trx(1_000_000)),      // 0: delegated, not spent
		notedLeg("unDelegateResourceOfEnergy", 0xcc, 0x11, trx(1_000_000)),    // 1: returned to the delegator's stake
		notedLeg("suicide", 0xcc, 0x11, trx(5_000_000)),                       // 2: the contract's balance, paid out
		notedLeg("create", 0xcc, 0x22, trx(7)),                                // 3: value sent to a new contract
		notedLeg("freezeBalanceV2ForEnergy", 0xcc, 0xcc, trx(3_000_000)),      // 4: the contract stakes its own TRX
		notedLeg("withdrawReward", 0xcc, 0xcc, trx(9)),                        // 5: rewards claimed by the contract
		notedLeg("delegateResourceOfBandwidth", 0xcc, 0x11, trx(2_000_000)),   // 6: the bandwidth twin
		notedLeg("unfreezeBalanceV2ForBandwidth", 0xcc, 0xcc, trx(4_000_000)), // 7: staked -> unlocking
		notedLeg("call", 0xcc, 0x33, trx(11)),                                 // 8: an ordinary valued call
	}
	got := soleObservation(t, contractCall(t, 0x75, 0x11, 0xcc, 0, true), info)
	if len(got.InternalTransfers) != 3 {
		t.Fatalf("internal transfers = %#v, want only the suicide, create and call legs", got.InternalTransfers)
	}
	if got.InternalTransfers[0].Index != 2 || got.InternalTransfers[0].ValueSun != "5000000" ||
		got.InternalTransfers[1].Index != 3 || got.InternalTransfers[1].ValueSun != "7" ||
		got.InternalTransfers[2].Index != 8 || got.InternalTransfers[2].ValueSun != "11" {
		t.Fatalf("internal transfers = %#v, want positions 2, 3 and 8", got.InternalTransfers)
	}
}

func TestSourceRefusesAValuedLegItCannotClassify(t *testing.T) {
	info := successInfo(0x76, 0)
	info.InternalTransactions = []*core.InternalTransaction{
		notedLeg("teleportBalance", 0xcc, 0x11, trx(1_000_000)),
	}
	unknown := &fakeTronRPC{
		blocks: map[int64]*api.BlockExtention{52: testBlock(52, 52, 51, contractCall(t, 0x76, 0x11, 0xcc, 0, true))},
		infos:  map[int64][]*core.TransactionInfo{52: {info}},
	}
	if _, err := newTestSource(t, unknown).Block(context.Background(), 52); err == nil ||
		!strings.Contains(err.Error(), `note "teleportBalance"`) {
		t.Fatalf("unclassified note error = %v", err)
	}
	// The same note with no TRX moves nothing and is not a reason to refuse.
	info.InternalTransactions[0].CallValueInfo = nil
	if got := soleObservation(t, contractCall(t, 0x76, 0x11, 0xcc, 0, true), info); len(got.InternalTransfers) != 0 {
		t.Fatalf("a valueless unknown leg was surfaced: %#v", got.InternalTransfers)
	}
}

// Nile tx 56469be1...: a self-transfer leg, and the info has no top-level amount to double count.
func TestSourceClassifiesAnInternalExpiredUnfreezeWithdrawal(t *testing.T) {
	info := successInfo(0x77, 0)
	info.InternalTransactions = []*core.InternalTransaction{
		// The real pair, in the order and shape the node reported them.
		notedLeg("unfreezeBalanceV2ForBandwidth", 0xcc, 0xcc, trx(37_735_803)),
		notedLeg("withdrawExpireUnfreezeWhileUnfreezing", 0xcc, 0xcc, trx(11_985_624)),
		notedLeg("call", 0xcc, 0x33, trx(11)),
	}
	got := soleObservation(t, contractCall(t, 0x77, 0x11, 0xcc, 0, true), info)
	if len(got.InternalTransfers) != 1 {
		t.Fatalf("internal transfers = %#v, want only the ordinary call leg", got.InternalTransfers)
	}
	if got.InternalTransfers[0].Index != 2 || got.InternalTransfers[0].ValueSun != "11" {
		t.Fatalf("internal transfers = %#v, want position 2 carrying 11 SUN", got.InternalTransfers)
	}
}

func TestSourceStillRefusesAnExpiredUnfreezeWithdrawalBetweenTwoAccounts(t *testing.T) {
	info := successInfo(0x78, 0)
	info.InternalTransactions = []*core.InternalTransaction{
		notedLeg("withdrawExpireUnfreezeWhileUnfreezing", 0xcc, 0x11, trx(11_985_624)),
	}
	crossing := &fakeTronRPC{
		blocks: map[int64]*api.BlockExtention{53: testBlock(53, 53, 52, contractCall(t, 0x78, 0x11, 0xcc, 0, true))},
		infos:  map[int64][]*core.TransactionInfo{53: {info}},
	}
	_, err := newTestSource(t, crossing).Block(context.Background(), 53)
	if err == nil {
		t.Fatal("a value-carrying leg between two accounts was accepted under a staking note")
	}
	if !strings.Contains(err.Error(), "withdrawExpireUnfreezeWhileUnfreezing") {
		t.Fatalf("refusal names the wrong thing: %v", err)
	}
}
