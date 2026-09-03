package evm

import (
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"

	"fiatless/internal/models"

	"github.com/google/uuid"
)

const (
	testTxHash    = "0xAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	testBlockHash = "0xBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
	testFrom      = "0x111111111111111111111111111111111111aAaA"
	testTo        = "0x222222222222222222222222222222222222bBbB"
	testToken     = "0x333333333333333333333333333333333333cCcC"
)

func TestDecodeSuccessfulNativeTransferWithCalldata(t *testing.T) {
	nativeID := uuid.New()
	decoder := mustDecoder(t, Asset{ChainAssetID: nativeID, Decimals: 18}, nil)
	to := testTo

	decoded, err := decoder.Decode(Observation{
		TxHash:           testTxHash,
		BlockHash:        testBlockHash,
		BlockNumber:      123,
		TransactionIndex: 7,
		From:             testFrom,
		To:               &to,
		ValueAtomic:      "1234500000000000001",
		FeeAtomic:        "21000000000000",
		Input:            "0xdeadbeef00",
		Succeeded:        true,
	})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}

	wantTxHash := strings.ToLower(testTxHash)
	wantFrom := strings.ToLower(testFrom)
	wantTo := strings.ToLower(testTo)
	if decoded.TxHash != wantTxHash || decoded.BlockHash != strings.ToLower(testBlockHash) {
		t.Fatalf("canonical hashes = (%q, %q)", decoded.TxHash, decoded.BlockHash)
	}
	if decoded.SenderAddress != wantFrom || decoded.RecipientAddress == nil || *decoded.RecipientAddress != wantTo {
		t.Fatalf("canonical addresses = (%q, %v)", decoded.SenderAddress, decoded.RecipientAddress)
	}
	if decoded.Fee == nil || decoded.Fee.String() != "0.000021" || decoded.RawFee == nil || *decoded.RawFee != "21000000000000" {
		t.Fatalf("fee = (%v, %v)", decoded.Fee, decoded.RawFee)
	}
	if len(decoded.Events) != 2 {
		t.Fatalf("event count = %d, want 2", len(decoded.Events))
	}

	transfer := decoded.Events[0]
	if transfer.EventKey != "evm:"+wantTxHash+":native:root" || transfer.EventKind != EventKindNativeTransfer {
		t.Fatalf("native event = %#v", transfer)
	}
	assertTransferEffects(t, transfer.Effects, nativeID, wantFrom, wantTo, "-1234500000000000001", "1234500000000000001", "-1.234500000000000001", "1.234500000000000001")

	fee := decoded.Events[1]
	if fee.EventKey != "evm:"+wantTxHash+":fee" || fee.EventKind != EventKindTransactionFee {
		t.Fatalf("fee event = %#v", fee)
	}
	if len(fee.Effects) != 1 {
		t.Fatalf("fee effects = %d, want 1", len(fee.Effects))
	}
	assertEffect(t, fee.Effects[0], Effect{
		EffectKey:    "payer:" + wantFrom,
		EffectIndex:  0,
		ChainAssetID: nativeID,
		Address:      wantFrom,
		RawAmount:    "-21000000000000",
		Kind:         models.ChainEffectKindFee,
	}, "-0.000021")
}

func TestDecodeRevertedTransactionIsFeeOnly(t *testing.T) {
	nativeID := uuid.New()
	decoder := mustDecoder(t, Asset{ChainAssetID: nativeID, Decimals: 18}, nil)

	decoded, err := decoder.Decode(baseObservation(false))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if decoded.Succeeded {
		t.Fatal("reverted observation decoded as successful")
	}
	if len(decoded.Events) != 1 || decoded.Events[0].EventKind != EventKindTransactionFee {
		t.Fatalf("events = %#v, want one fee event", decoded.Events)
	}
	if got := decoded.Events[0].Effects[0].RawAmount; got != "-21000" {
		t.Fatalf("raw fee effect = %q, want -21000", got)
	}
}

func TestDecodeAllowlistedERC20TransferExactAmountsAndKeys(t *testing.T) {
	nativeID := uuid.New()
	tokenID := uuid.New()
	decoder := mustDecoder(t, Asset{ChainAssetID: nativeID, Decimals: 18}, map[string]Asset{
		testToken: {ChainAssetID: tokenID, Decimals: 6},
	})
	observation := baseObservation(true)
	observation.ValueAtomic = "0"
	observation.FeeAtomic = "0"
	observation.Logs = []LogObservation{{
		ContractAddress: testToken,
		Topics: []string{
			"0x" + strings.ToUpper(ERC20TransferTopic[2:]),
			addressTopic(testFrom),
			addressTopic(testTo),
		},
		Data:     uint256Word("12d687"), // 1,234,567
		LogIndex: 19,
	}}

	decoded, err := decoder.Decode(observation)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if decoded.Fee != nil || decoded.RawFee != nil {
		t.Fatalf("zero fee should remain nil: (%v, %v)", decoded.Fee, decoded.RawFee)
	}
	if len(decoded.Events) != 1 {
		t.Fatalf("event count = %d, want 1", len(decoded.Events))
	}
	event := decoded.Events[0]
	wantTxHash := strings.ToLower(testTxHash)
	wantToken := strings.ToLower(testToken)
	wantKey := "evm:" + wantTxHash + ":erc20:" + wantToken + ":19"
	if event.EventKey != wantKey || event.EventKind != EventKindERC20Transfer {
		t.Fatalf("ERC-20 event = %#v", event)
	}
	if event.ContractAddress == nil || *event.ContractAddress != wantToken || event.LogIndex == nil || *event.LogIndex != 19 {
		t.Fatalf("ERC-20 provenance = (%v, %v)", event.ContractAddress, event.LogIndex)
	}
	assertTransferEffects(t, event.Effects, tokenID, strings.ToLower(testFrom), strings.ToLower(testTo), "-1234567", "1234567", "-1.234567", "1.234567")
}

func TestDecodeEqualERC20LogsRemainDistinctByLogIndexAndAreOrdered(t *testing.T) {
	tokenID := uuid.New()
	decoder := mustDecoder(t, Asset{ChainAssetID: uuid.New(), Decimals: 18}, map[string]Asset{
		testToken: {ChainAssetID: tokenID, Decimals: 6},
	})
	log := LogObservation{
		ContractAddress: testToken,
		Topics:          []string{ERC20TransferTopic, addressTopic(testFrom), addressTopic(testTo)},
		Data:            uint256Word("01"),
	}
	late := log
	late.LogIndex = 81
	early := log
	early.LogIndex = 17
	observation := baseObservation(true)
	observation.ValueAtomic = "0"
	observation.FeeAtomic = "0"
	observation.Logs = []LogObservation{late, early}

	decoded, err := decoder.Decode(observation)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if len(decoded.Events) != 2 {
		t.Fatalf("event count = %d, want 2", len(decoded.Events))
	}
	wantPrefix := "evm:" + strings.ToLower(testTxHash) + ":erc20:" + strings.ToLower(testToken) + ":"
	if decoded.Events[0].EventKey != wantPrefix+"17" || decoded.Events[1].EventKey != wantPrefix+"81" {
		t.Fatalf("ordered keys = %q, %q", decoded.Events[0].EventKey, decoded.Events[1].EventKey)
	}
	if decoded.Events[0].EventKey == decoded.Events[1].EventKey {
		t.Fatal("equal Transfer payloads at different log indexes collapsed to one key")
	}
}

func TestCanonicalKeysAreNetworkAgnostic(t *testing.T) {
	observation := baseObservation(true)
	observation.Logs = []LogObservation{{
		ContractAddress: testToken,
		Topics:          []string{ERC20TransferTopic, addressTopic(testFrom), addressTopic(testTo)},
		Data:            uint256Word("2a"),
		LogIndex:        3,
	}}

	first := mustDecoder(t, Asset{ChainAssetID: uuid.New(), Decimals: 18}, map[string]Asset{
		testToken: {ChainAssetID: uuid.New(), Decimals: 6},
	})
	second := mustDecoder(t, Asset{ChainAssetID: uuid.New(), Decimals: 8}, map[string]Asset{
		testToken: {ChainAssetID: uuid.New(), Decimals: 2},
	})
	firstDecoded, err := first.Decode(observation)
	if err != nil {
		t.Fatalf("first Decode: %v", err)
	}
	secondDecoded, err := second.Decode(observation)
	if err != nil {
		t.Fatalf("second Decode: %v", err)
	}
	if got, want := eventKeys(firstDecoded.Events), eventKeys(secondDecoded.Events); !reflect.DeepEqual(got, want) {
		t.Fatalf("network-specific keys: %v != %v", got, want)
	}
	for _, key := range eventKeys(firstDecoded.Events) {
		if strings.Contains(key, "chain") || strings.Contains(key, first.native.ChainAssetID.String()) {
			t.Fatalf("event key contains network/config identity: %q", key)
		}
	}
}

func TestDecodeIgnoresNonAllowlistedAndNonTransferLogs(t *testing.T) {
	decoder := mustDecoder(t, Asset{ChainAssetID: uuid.New(), Decimals: 18}, map[string]Asset{
		testToken: {ChainAssetID: uuid.New(), Decimals: 6},
	})
	unknown := "0x4444444444444444444444444444444444444444"
	observation := baseObservation(true)
	observation.ValueAtomic = "0"
	observation.FeeAtomic = "0"
	observation.Logs = []LogObservation{
		{ContractAddress: unknown, Topics: []string{ERC20TransferTopic, addressTopic(testFrom), addressTopic(testTo)}, Data: uint256Word("01"), LogIndex: 0},
		{ContractAddress: testToken, Topics: []string{testBlockHash}, Data: "0x", LogIndex: 1},
	}

	decoded, err := decoder.Decode(observation)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if len(decoded.Events) != 0 {
		t.Fatalf("ignored logs produced events: %#v", decoded.Events)
	}
}

func TestDecodeZeroERC20TransferPreservesEventWithoutInvalidZeroEffects(t *testing.T) {
	decoder := mustDecoder(t, Asset{ChainAssetID: uuid.New(), Decimals: 18}, map[string]Asset{
		testToken: {ChainAssetID: uuid.New(), Decimals: 6},
	})
	observation := baseObservation(true)
	observation.ValueAtomic = "0"
	observation.FeeAtomic = "0"
	observation.Logs = []LogObservation{{
		ContractAddress: testToken,
		Topics:          []string{ERC20TransferTopic, addressTopic(testFrom), addressTopic(testTo)},
		Data:            uint256Word("00"),
		LogIndex:        4,
	}}

	decoded, err := decoder.Decode(observation)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if len(decoded.Events) != 1 || len(decoded.Events[0].Effects) != 0 {
		t.Fatalf("zero transfer result = %#v", decoded.Events)
	}
}

func TestNewDecoderStrictConfigurationValidation(t *testing.T) {
	assetID := uuid.New()
	fixtures := []struct {
		name   string
		native Asset
		tokens map[string]Asset
	}{
		{name: "missing native ID", native: Asset{}},
		{name: "invalid contract", native: Asset{ChainAssetID: uuid.New()}, tokens: map[string]Asset{"not-an-address": {ChainAssetID: uuid.New()}}},
		{name: "zero contract", native: Asset{ChainAssetID: uuid.New()}, tokens: map[string]Asset{"0x0000000000000000000000000000000000000000": {ChainAssetID: uuid.New()}}},
		{name: "missing token ID", native: Asset{ChainAssetID: uuid.New()}, tokens: map[string]Asset{testToken: {}}},
		{name: "native ID reused", native: Asset{ChainAssetID: assetID}, tokens: map[string]Asset{testToken: {ChainAssetID: assetID}}},
		{name: "token ID reused", native: Asset{ChainAssetID: uuid.New()}, tokens: map[string]Asset{
			testToken: {ChainAssetID: assetID},
			"0x4444444444444444444444444444444444444444": {ChainAssetID: assetID},
		}},
		{name: "canonical contract duplicate", native: Asset{ChainAssetID: uuid.New()}, tokens: map[string]Asset{
			testToken:                  {ChainAssetID: uuid.New()},
			strings.ToLower(testToken): {ChainAssetID: uuid.New()},
		}},
	}
	for _, fixture := range fixtures {
		t.Run(fixture.name, func(t *testing.T) {
			_, err := NewDecoder(fixture.native, fixture.tokens)
			if !errors.Is(err, ErrInvalidConfiguration) {
				t.Fatalf("NewDecoder error = %v, want ErrInvalidConfiguration", err)
			}
		})
	}
}

func TestNewDecoderSnapshotsAllowlist(t *testing.T) {
	tokenID := uuid.New()
	allowlist := map[string]Asset{testToken: {ChainAssetID: tokenID, Decimals: 6}}
	decoder := mustDecoder(t, Asset{ChainAssetID: uuid.New(), Decimals: 18}, allowlist)
	allowlist[testToken] = Asset{ChainAssetID: uuid.New(), Decimals: 2}
	delete(allowlist, testToken)

	observation := baseObservation(true)
	observation.ValueAtomic = "0"
	observation.FeeAtomic = "0"
	observation.Logs = []LogObservation{{
		ContractAddress: testToken,
		Topics:          []string{ERC20TransferTopic, addressTopic(testFrom), addressTopic(testTo)},
		Data:            uint256Word("0f4240"),
		LogIndex:        1,
	}}
	decoded, err := decoder.Decode(observation)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if len(decoded.Events) != 1 || decoded.Events[0].Effects[1].ChainAssetID != tokenID || decoded.Events[0].Effects[1].Amount.String() != "1" {
		t.Fatalf("decoder did not retain allowlist snapshot: %#v", decoded.Events)
	}
}

func TestDecodeRejectsInvalidObservations(t *testing.T) {
	decoder := mustDecoder(t, Asset{ChainAssetID: uuid.New(), Decimals: 18}, map[string]Asset{
		testToken: {ChainAssetID: uuid.New(), Decimals: 6},
	})
	maxUint256 := "115792089237316195423570985008687907853269984665640564039457584007913129639935"
	tooLargeUint256 := "115792089237316195423570985008687907853269984665640564039457584007913129639936"

	fixtures := []struct {
		name   string
		mutate func(*Observation)
	}{
		{name: "bad transaction hash", mutate: func(o *Observation) { o.TxHash = "0x01" }},
		{name: "zero transaction hash", mutate: func(o *Observation) { o.TxHash = "0x" + strings.Repeat("0", 64) }},
		{name: "bad block hash", mutate: func(o *Observation) { o.BlockHash = "not-hex" }},
		{name: "zero block hash", mutate: func(o *Observation) { o.BlockHash = "0x" + strings.Repeat("0", 64) }},
		{name: "block number overflow", mutate: func(o *Observation) { o.BlockNumber = uint64(math.MaxInt64) + 1 }},
		{name: "transaction index overflow", mutate: func(o *Observation) { o.TransactionIndex = uint64(math.MaxInt64) + 1 }},
		{name: "bad sender", mutate: func(o *Observation) { o.From = "0x01" }},
		{name: "bad recipient", mutate: func(o *Observation) { bad := "0X2222222222222222222222222222222222222222"; o.To = &bad }},
		{name: "odd calldata", mutate: func(o *Observation) { o.Input = "0x0" }},
		{name: "missing value", mutate: func(o *Observation) { o.ValueAtomic = "" }},
		{name: "negative value", mutate: func(o *Observation) { o.ValueAtomic = "-1" }},
		{name: "leading-zero value", mutate: func(o *Observation) { o.ValueAtomic = "01" }},
		{name: "decimal value", mutate: func(o *Observation) { o.ValueAtomic = "1.0" }},
		{name: "uint256 value overflow", mutate: func(o *Observation) { o.ValueAtomic = tooLargeUint256 }},
		{name: "uint256 fee overflow", mutate: func(o *Observation) { o.FeeAtomic = tooLargeUint256 }},
		{name: "successful contract creation value without effective recipient", mutate: func(o *Observation) { o.To = nil }},
		{name: "removed log", mutate: func(o *Observation) { o.Logs = []LogObservation{validTransferLog(1)}; o.Logs[0].Removed = true }},
		{name: "bad log contract", mutate: func(o *Observation) {
			o.Logs = []LogObservation{validTransferLog(1)}
			o.Logs[0].ContractAddress = "0x01"
		}},
		{name: "bad log topic", mutate: func(o *Observation) { o.Logs = []LogObservation{validTransferLog(1)}; o.Logs[0].Topics[1] = "0x01" }},
		{name: "bad log data hex", mutate: func(o *Observation) { o.Logs = []LogObservation{validTransferLog(1)}; o.Logs[0].Data = "0xzz" }},
		{name: "log index overflow", mutate: func(o *Observation) { o.Logs = []LogObservation{validTransferLog(uint64(math.MaxInt64) + 1)} }},
		{name: "duplicate log index", mutate: func(o *Observation) { o.Logs = []LogObservation{validTransferLog(1), validTransferLog(1)} }},
		{name: "reverted transaction logs", mutate: func(o *Observation) { o.Succeeded = false; o.Logs = []LogObservation{validTransferLog(1)} }},
		{name: "noncanonical indexed address padding", mutate: func(o *Observation) {
			log := validTransferLog(1)
			log.Topics[1] = "0x01" + strings.Repeat("0", 62)
			o.Logs = []LogObservation{log}
		}},
		{name: "wrong Transfer data size", mutate: func(o *Observation) { log := validTransferLog(1); log.Data = "0x01"; o.Logs = []LogObservation{log} }},
	}

	for _, fixture := range fixtures {
		t.Run(fixture.name, func(t *testing.T) {
			observation := baseObservation(true)
			fixture.mutate(&observation)
			_, err := decoder.Decode(observation)
			if !errors.Is(err, ErrInvalidObservation) {
				t.Fatalf("Decode error = %v, want ErrInvalidObservation", err)
			}
		})
	}

	validMaximum := baseObservation(true)
	validMaximum.ValueAtomic = maxUint256
	validMaximum.FeeAtomic = "0"
	if _, err := decoder.Decode(validMaximum); err != nil {
		t.Fatalf("maximum uint256 unexpectedly rejected: %v", err)
	}
}

func baseObservation(succeeded bool) Observation {
	to := testTo
	return Observation{
		TxHash:           testTxHash,
		BlockHash:        testBlockHash,
		BlockNumber:      100,
		TransactionIndex: 2,
		From:             testFrom,
		To:               &to,
		ValueAtomic:      "42",
		FeeAtomic:        "21000",
		Input:            "0x",
		Succeeded:        succeeded,
	}
}

func validTransferLog(index uint64) LogObservation {
	return LogObservation{
		ContractAddress: testToken,
		Topics:          []string{ERC20TransferTopic, addressTopic(testFrom), addressTopic(testTo)},
		Data:            uint256Word("01"),
		LogIndex:        index,
	}
}

func addressTopic(address string) string {
	return "0x" + strings.Repeat("0", 24) + strings.ToLower(address[2:])
}

func uint256Word(hexDigits string) string {
	return "0x" + strings.Repeat("0", 64-len(hexDigits)) + strings.ToLower(hexDigits)
}

func mustDecoder(t *testing.T, native Asset, tokens map[string]Asset) *Decoder {
	t.Helper()
	decoder, err := NewDecoder(native, tokens)
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	return decoder
}

func assertTransferEffects(t *testing.T, effects []Effect, assetID uuid.UUID, from, to, rawDebit, rawCredit, amountDebit, amountCredit string) {
	t.Helper()
	if len(effects) != 2 {
		t.Fatalf("effect count = %d, want 2", len(effects))
	}
	assertEffect(t, effects[0], Effect{
		EffectKey:    "from:" + from,
		EffectIndex:  0,
		ChainAssetID: assetID,
		Address:      from,
		RawAmount:    rawDebit,
		Kind:         models.ChainEffectKindBalanceDelta,
	}, amountDebit)
	assertEffect(t, effects[1], Effect{
		EffectKey:    "to:" + to,
		EffectIndex:  1,
		ChainAssetID: assetID,
		Address:      to,
		RawAmount:    rawCredit,
		Kind:         models.ChainEffectKindBalanceDelta,
	}, amountCredit)
}

func assertEffect(t *testing.T, got, want Effect, wantAmount string) {
	t.Helper()
	if got.EffectKey != want.EffectKey || got.EffectIndex != want.EffectIndex || got.ChainAssetID != want.ChainAssetID ||
		got.Address != want.Address || got.RawAmount != want.RawAmount || got.Kind != want.Kind || got.Amount.String() != wantAmount {
		t.Fatalf("effect = %#v (amount %s), want %#v (amount %s)", got, got.Amount.String(), want, wantAmount)
	}
}

func eventKeys(events []Event) []string {
	keys := make([]string, len(events))
	for i := range events {
		keys[i] = events[i].EventKey
	}
	return keys
}

// TestDecodeAcceptsAZeroSenderSystemTransaction pins Polygon block 93117280,
// transaction 0x4ccf03e3...: bor's state-sync transaction (type 0x7f), from
// the zero address with no gas and no signature, whose receipt mints 19.163541
// USDC.e to 0x89dab686... through the PoS bridge. That is how every bridged
// deposit reaches Polygon, and the decoder refused its sender. A zero sender
// is a system transaction: no fee event because the fee is zero, and its logs
// credit exactly as any other transaction's do.
func TestDecodeAcceptsAZeroSenderSystemTransaction(t *testing.T) {
	const (
		stateSyncTx   = "0x4ccf03e35da018b296d8c4eff5a44fbbd1a7c3cb896b309feaf5af18cfb35ee7"
		blockHash     = "0xc6f298a414275d3bfcf5f43c2dae9bc25315573f8621910304640036789b191d"
		zero          = "0x0000000000000000000000000000000000000000"
		zeroWord      = "0x0000000000000000000000000000000000000000000000000000000000000000"
		usdce         = "0x2791bca1f2de4661ed88a30c99a7a9449aa84174"
		depositor     = "0x89dab6864dec6819c81e68bf692cb8498758ddd0"
		stateReceiver = "0x0000000000000000000000000000000000001001"
		stateCommit   = "0x5a22725590b0a51c923940223f7458512164b1113359a735e86e7f27f44791ee"
	)
	nativeID, tokenID := uuid.New(), uuid.New()
	decoder := mustDecoder(t, Asset{ChainAssetID: nativeID, Decimals: 18}, map[string]Asset{
		usdce: {ChainAssetID: tokenID, Decimals: 6},
	})
	to := zero
	decoded, err := decoder.Decode(Observation{
		TxHash: stateSyncTx, BlockHash: blockHash, BlockNumber: 93117280, TransactionIndex: 54,
		From: zero, To: &to, ValueAtomic: "0", FeeAtomic: "0", Input: "0x", Succeeded: true,
		Logs: []LogObservation{
			{ContractAddress: usdce, LogIndex: 594,
				Topics: []string{ERC20TransferTopic, zeroWord, addressTopic(depositor)},
				Data:   uint256Word("1246995")},
			{ContractAddress: stateReceiver, LogIndex: 595,
				Topics: []string{stateCommit, uint256Word("30c292")}, Data: uint256Word("01")},
			{ContractAddress: "0x24834bbec7e39ef42f4a75eaf8e5b6486d3f0e57", LogIndex: 596,
				Topics: []string{ERC20TransferTopic, zeroWord, addressTopic("0xf8be3cf23b82d0c3c856d8292542bac826670159")},
				Data:   uint256Word("3fb519a7ff5dc6c495a9")},
			{ContractAddress: stateReceiver, LogIndex: 597,
				Topics: []string{stateCommit, uint256Word("30c293")}, Data: uint256Word("01")},
		},
	})
	if err != nil {
		t.Fatalf("decode a state-sync transaction: %v", err)
	}
	if decoded.SenderAddress != zero || decoded.Fee != nil || decoded.RawFee != nil {
		t.Fatalf("transaction = %#v", decoded)
	}
	if len(decoded.Events) != 1 {
		t.Fatalf("events = %#v, want the USDC.e mint alone", decoded.Events)
	}
	mint := decoded.Events[0]
	if mint.EventKind != EventKindERC20Transfer || mint.LogIndex == nil || *mint.LogIndex != 594 {
		t.Fatalf("mint event = %#v", mint)
	}
	assertTransferEffects(t, mint.Effects, tokenID, zero, depositor, "-19163541", "19163541", "-19.163541", "19.163541")

	// History reads the same transaction through the indexer stream, whose
	// parent sender is the same zero address and was refused the same way.
	history, err := DecodeERC20Transfer(
		Asset{ChainAssetID: tokenID, Decimals: 6}, Asset{ChainAssetID: nativeID, Decimals: 18},
		ERC20TransferObservation{
			Parent: ParentTransaction{
				TxHash: stateSyncTx, BlockHash: blockHash, BlockNumber: 93117280, TransactionIndex: 54,
				From: zero, To: &to, Input: "0x", FeeAtomic: "0", Succeeded: true,
			},
			ContractAddress: usdce, LogIndex: 594, From: zero, To: depositor, ValueAtomic: "19163541",
		})
	if err != nil {
		t.Fatalf("decode the same state-sync mint from history: %v", err)
	}
	if len(history.Events) != 1 || history.Events[0].EventKey != mint.EventKey {
		t.Fatalf("history event = %#v, want the node's %s", history.Events, mint.EventKey)
	}
}

// TestDecodeSkipsANonERC20TransferOnAnAllowlistedContract pins Ethereum block
// 25894766, transaction 0x64a71c46...: a Seaport sale in which 0x387c41b0...
// logs an ERC-721 Transfer — ERC-20's topic with the tokenId as a fourth
// indexed topic and no data. Were such a contract ever allowlisted, the
// decoder failed the block for the whole chain. A Transfer not shaped like
// ERC-20's is not an ERC-20 transfer and is skipped, as Tron's decoder
// already did. The receipt's Seaport OrderFulfilled log (index 130) and the
// 1.4 KB of calldata are omitted; neither reaches the decision.
func TestDecodeSkipsANonERC20TransferOnAnAllowlistedContract(t *testing.T) {
	const (
		saleTx    = "0x64a71c466be037002a93a22b48c03733fe2a80cf5921977eb9fc55af5ff53cfb"
		blockHash = "0x331c264c6ac484005d6e161a09bc14622eb4394d6c415285faaf60e6c6c63366"
		buyer     = "0x57ca1267ce6b161116c5b0c2d57410180d28d46c"
		seaport   = "0x0000000000000068f116a894984e2db1123eb395"
		seller    = "0x618e5b2268004298ce8f1a1c530284c09aa7ff76"
		nft       = "0x387c41b0b2f1128de44db1bcf8baad085f26392c"
	)
	nativeID := uuid.New()
	decoder := mustDecoder(t, Asset{ChainAssetID: nativeID, Decimals: 18}, map[string]Asset{
		nft: {ChainAssetID: uuid.New(), Decimals: 0},
	})
	to := seaport
	decoded, err := decoder.Decode(Observation{
		TxHash: saleTx, BlockHash: blockHash, BlockNumber: 25894766, TransactionIndex: 42,
		From: buyer, To: &to, ValueAtomic: "328000000000000000", FeeAtomic: "271794428029056",
		Input: "0x", Succeeded: true,
		Logs: []LogObservation{{
			ContractAddress: nft, LogIndex: 131, Data: "0x",
			Topics: []string{ERC20TransferTopic, addressTopic(seller), addressTopic(buyer), uint256Word("1c8d")},
		}},
	})
	if err != nil {
		t.Fatalf("decode a sale whose allowlisted contract logs an ERC-721 Transfer: %v", err)
	}
	if len(decoded.Events) != 2 || decoded.Events[0].EventKind != EventKindNativeTransfer ||
		decoded.Events[1].EventKind != EventKindTransactionFee {
		t.Fatalf("events = %#v, want the ETH paid and the fee, nothing minted", decoded.Events)
	}
	assertTransferEffects(t, decoded.Events[0].Effects, nativeID, buyer, seaport,
		"-328000000000000000", "328000000000000000", "-0.328", "0.328")
}
