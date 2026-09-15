package tron

import (
	"errors"
	"strings"
	"testing"

	"fiatless/internal/models"
	tronaddress "fiatless/pkg/blockchains/tron/address"

	"github.com/google/uuid"
)

// Addresses are derived rather than pasted so every one carries a real
// base58check checksum; a hand-typed literal that fails validation would make a
// test look like a decoder bug.
var (
	usdtContract = mustTestAddress(0xaa) // stands in for USDT-TRC20
	senderBase58 = mustTestAddress(0x01)
	payeeBase58  = mustTestAddress(0x02)
	otherToken   = mustTestAddress(0xbb)
)

func mustTestAddress(seed byte) string {
	raw := make([]byte, 21)
	raw[0] = 0x41
	raw[20] = seed
	parsed, err := tronaddress.NewTronAddressFromBytes(raw)
	if err != nil {
		panic(err)
	}
	return parsed.String()
}

func testDecoder(t *testing.T) (*Decoder, uuid.UUID, uuid.UUID) {
	t.Helper()
	nativeID, tokenID := uuid.New(), uuid.New()
	decoder, err := NewDecoder(
		Asset{ChainAssetID: nativeID, Decimals: 6},
		map[string]Asset{usdtContract: {ChainAssetID: tokenID, Decimals: 6}},
	)
	if err != nil {
		t.Fatalf("new Tron decoder: %v", err)
	}
	return decoder, nativeID, tokenID
}

func testTxHash(seed byte) string {
	raw := make([]byte, 32)
	raw[31] = seed
	return "0x" + hexString(raw)
}

func hexString(raw []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, len(raw)*2)
	for _, b := range raw {
		out = append(out, digits[b>>4], digits[b&0x0f])
	}
	return string(out)
}

// topicAddress left-pads a 20-byte address into a 32-byte topic word the way
// the TVM emits it.
func topicAddress(t *testing.T, base58 string) string {
	t.Helper()
	normalized, err := NormalizeAddress(base58)
	if err != nil {
		t.Fatal(err)
	}
	// Round-trip to the 21-byte form and drop the 0x prefix and the 0x41
	// network byte: a TVM topic carries the bare 20-byte address.
	hexForm, err := hexOf(normalized)
	if err != nil {
		t.Fatal(err)
	}
	return "0x" + strings.Repeat("0", 24) + hexForm[4:]
}

// hexOf returns the 21-byte hex form of a base58check address.
func hexOf(base58 string) (string, error) {
	parsed, err := tronaddress.NewTronAddressFromBase58(base58)
	if err != nil {
		return "", err
	}
	return "0x" + hexString(parsed.Bytes()), nil
}

// TestDecodeNativeTransferBalancesAndChargesFee proves the core money shape: a
// TRX transfer debits the sender and credits the recipient by the same exact
// amount, and the fee is a separate debit on the payer.
func TestDecodeNativeTransferBalancesAndChargesFee(t *testing.T) {
	decoder, nativeID, _ := testDecoder(t)
	recipient := payeeBase58
	decoded, err := decoder.Decode(Observation{
		TxHash: testTxHash(1), BlockHash: testTxHash(2), BlockNumber: 100,
		TransactionIndex: 3, ContractType: ContractTypeTransfer,
		From: senderBase58, To: &recipient,
		ValueSun: "1500000", FeeSun: "1100", Succeeded: true,
	})
	if err != nil {
		t.Fatalf("decode native transfer: %v", err)
	}
	if len(decoded.Events) != 2 {
		t.Fatalf("events = %d, want native transfer + fee", len(decoded.Events))
	}
	if decoded.SenderAddress != senderBase58 || decoded.RecipientAddress == nil ||
		*decoded.RecipientAddress != payeeBase58 {
		t.Fatalf("decoded addresses = %s -> %v", decoded.SenderAddress, decoded.RecipientAddress)
	}

	transfer := decoded.Events[0]
	if transfer.EventKind != EventKindNativeTransfer || len(transfer.Effects) != 2 {
		t.Fatalf("native event = %#v", transfer)
	}
	debit, credit := transfer.Effects[0], transfer.Effects[1]
	if debit.Address != senderBase58 || credit.Address != payeeBase58 {
		t.Fatalf("effect addresses = %s / %s", debit.Address, credit.Address)
	}
	if debit.ChainAssetID != nativeID || credit.ChainAssetID != nativeID {
		t.Fatal("native transfer used a non-native asset")
	}
	if debit.RawAmount != "-1500000" || credit.RawAmount != "1500000" {
		t.Fatalf("raw amounts = %s / %s", debit.RawAmount, credit.RawAmount)
	}
	// 6 decimals: 1500000 SUN is 1.5 TRX.
	if credit.Amount.String() != "1.5" || debit.Amount.String() != "-1.5" {
		t.Fatalf("display amounts = %s / %s", debit.Amount.String(), credit.Amount.String())
	}

	fee := decoded.Events[1]
	if fee.EventKind != EventKindTransactionFee || len(fee.Effects) != 1 {
		t.Fatalf("fee event = %#v", fee)
	}
	if fee.Effects[0].Kind != models.ChainEffectKindFee ||
		fee.Effects[0].Address != senderBase58 || fee.Effects[0].RawAmount != "-1100" {
		t.Fatalf("fee effect = %#v", fee.Effects[0])
	}
	if decoded.RawFee == nil || *decoded.RawFee != "1100" {
		t.Fatalf("transaction fee = %v", decoded.RawFee)
	}
}

// TestDecodeTRC20TransferUsesAllowlistedAssetOnly proves an unallowlisted
// contract cannot mint canonical value, which is what keeps an arbitrary token
// from appearing in a project's ledger.
func TestDecodeTRC20TransferUsesAllowlistedAssetOnly(t *testing.T) {
	decoder, _, tokenID := testDecoder(t)
	contract := usdtContract
	value := "0x" + strings.Repeat("0", 58) + "0f4240" // 1_000_000
	decoded, err := decoder.Decode(Observation{
		TxHash: testTxHash(3), BlockHash: testTxHash(4), BlockNumber: 200,
		ContractType: ContractTypeTriggerSmart, From: senderBase58, To: &contract,
		ValueSun: "0", FeeSun: "0", Succeeded: true,
		Logs: []LogObservation{{
			ContractAddress: usdtContract, LogIndex: 0, Data: value,
			Topics: []string{
				TRC20TransferTopic,
				topicAddress(t, senderBase58),
				topicAddress(t, payeeBase58),
			},
		}},
	})
	if err != nil {
		t.Fatalf("decode TRC-20 transfer: %v", err)
	}
	if len(decoded.Events) != 1 || decoded.Events[0].EventKind != EventKindTRC20Transfer {
		t.Fatalf("events = %#v", decoded.Events)
	}
	event := decoded.Events[0]
	if event.ContractAddress == nil || *event.ContractAddress != usdtContract {
		t.Fatalf("event contract = %v", event.ContractAddress)
	}
	if event.Effects[0].ChainAssetID != tokenID || event.Effects[1].ChainAssetID != tokenID {
		t.Fatal("TRC-20 transfer did not use the allowlisted token asset")
	}
	if event.Effects[0].Address != senderBase58 || event.Effects[1].Address != payeeBase58 {
		t.Fatalf("token effect addresses = %s / %s",
			event.Effects[0].Address, event.Effects[1].Address)
	}
	if event.Effects[1].Amount.String() != "1" {
		t.Fatalf("token credit = %s, want 1", event.Effects[1].Amount.String())
	}

	// The same log from an unknown contract must produce nothing at all.
	unknown := otherToken
	quiet, err := decoder.Decode(Observation{
		TxHash: testTxHash(5), BlockHash: testTxHash(4), BlockNumber: 200,
		ContractType: ContractTypeTriggerSmart, From: senderBase58, To: &unknown,
		ValueSun: "0", FeeSun: "0", Succeeded: true,
		Logs: []LogObservation{{
			ContractAddress: unknown, LogIndex: 0, Data: value,
			Topics: []string{
				TRC20TransferTopic,
				topicAddress(t, senderBase58),
				topicAddress(t, payeeBase58),
			},
		}},
	})
	if err != nil {
		t.Fatalf("decode unallowlisted transfer: %v", err)
	}
	if len(quiet.Events) != 0 {
		t.Fatalf("unallowlisted contract produced %d events", len(quiet.Events))
	}
}

// TestDecodeFailedTransactionChargesOnlyFee proves Tron's distinctive rule: a
// failed transaction still burns energy, so it must post a fee and nothing else.
func TestDecodeFailedTransactionChargesOnlyFee(t *testing.T) {
	decoder, nativeID, _ := testDecoder(t)
	recipient := payeeBase58
	decoded, err := decoder.Decode(Observation{
		TxHash: testTxHash(6), BlockHash: testTxHash(7), BlockNumber: 300,
		ContractType: ContractTypeTransfer, From: senderBase58, To: &recipient,
		ValueSun: "9000000", FeeSun: "2200", Succeeded: false,
	})
	if err != nil {
		t.Fatalf("decode failed transaction: %v", err)
	}
	if len(decoded.Events) != 1 || decoded.Events[0].EventKind != EventKindTransactionFee {
		t.Fatalf("failed transaction events = %#v", decoded.Events)
	}
	if decoded.Events[0].Effects[0].ChainAssetID != nativeID {
		t.Fatal("fee was not charged in the native asset")
	}
	if decoded.Succeeded {
		t.Fatal("decoded transaction reports success")
	}
}

// TestDecodeNormalizesAddressEncodings proves hex and base58check inputs land
// on one canonical spelling, so the same deposit cannot be attributed twice.
func TestDecodeNormalizesAddressEncodings(t *testing.T) {
	hexSender, err := hexOf(senderBase58)
	if err != nil {
		t.Fatal(err)
	}
	recipient := payeeBase58
	decoder, _, _ := testDecoder(t)
	decoded, err := decoder.Decode(Observation{
		TxHash: testTxHash(8), BlockHash: testTxHash(9), BlockNumber: 400,
		ContractType: ContractTypeTransfer, From: hexSender, To: &recipient,
		ValueSun: "1", FeeSun: "0", Succeeded: true,
	})
	if err != nil {
		t.Fatalf("decode hex-addressed transaction: %v", err)
	}
	if decoded.SenderAddress != senderBase58 {
		t.Fatalf("sender = %s, want %s", decoded.SenderAddress, senderBase58)
	}
	// A bare 20-byte form, as TVM topics carry it, must normalize identically.
	bare := "0x" + hexSender[4:]
	normalized, err := NormalizeAddress(bare)
	if err != nil || normalized != senderBase58 {
		t.Fatalf("20-byte normalization = %q, %v", normalized, err)
	}
}

// TestDecodeRejectsInconsistentObservations pins the refusals. Each of these
// would otherwise write a wrong or unattributable amount into the ledger.
func TestDecodeRejectsInconsistentObservations(t *testing.T) {
	decoder, _, _ := testDecoder(t)
	recipient := payeeBase58
	base := Observation{
		TxHash: testTxHash(10), BlockHash: testTxHash(11), BlockNumber: 500,
		ContractType: ContractTypeTransfer, From: senderBase58, To: &recipient,
		ValueSun: "1000", FeeSun: "10", Succeeded: true,
	}

	for _, test := range []struct {
		name   string
		mutate func(*Observation)
	}{
		{"zero transaction hash", func(o *Observation) {
			o.TxHash = strings.Repeat("0", 64)
		}},
		{"short transaction hash", func(o *Observation) { o.TxHash = "0xabcd" }},
		{"missing contract type", func(o *Observation) { o.ContractType = "" }},
		// A value on a contract CALL is call_value and is valid (decoder_calls_test.go);
		// it is every other non-transfer type that cannot carry one.
		{"value on a transfer-asset contract", func(o *Observation) {
			o.ContractType = ContractTypeTransferAsset
		}},
		{"signed value", func(o *Observation) { o.ValueSun = "-1" }},
		{"leading-zero value", func(o *Observation) { o.ValueSun = "0100" }},
		{"non-numeric fee", func(o *Observation) { o.FeeSun = "1e3" }},
		{"unparsable sender", func(o *Observation) { o.From = "not-an-address" }},
		{"zero sender", func(o *Observation) {
			o.From = "410000000000000000000000000000000000000000"
		}},
		{"self transfer", func(o *Observation) { o.To = &o.From }},
		{"value without recipient", func(o *Observation) { o.To = nil }},
		{"logs on a failed transaction", func(o *Observation) {
			o.Succeeded = false
			o.Logs = []LogObservation{{ContractAddress: usdtContract, LogIndex: 0}}
		}},
		{"duplicate log index", func(o *Observation) {
			o.Logs = []LogObservation{
				{ContractAddress: usdtContract, LogIndex: 0},
				{ContractAddress: usdtContract, LogIndex: 0},
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			observation := base
			observation.To = &recipient
			test.mutate(&observation)
			if _, err := decoder.Decode(observation); err == nil {
				t.Fatal("decoder accepted an inconsistent observation")
			} else if !errors.Is(err, ErrInvalidObservation) {
				t.Fatalf("error = %v, want ErrInvalidObservation", err)
			}
		})
	}
}

// TestNewDecoderRejectsAmbiguousAllowlists proves one chain asset cannot be
// claimed by two contracts, which would make a balance unattributable.
func TestNewDecoderRejectsAmbiguousAllowlists(t *testing.T) {
	shared := uuid.New()
	other := otherToken
	if _, err := NewDecoder(Asset{ChainAssetID: uuid.New(), Decimals: 6}, map[string]Asset{
		usdtContract: {ChainAssetID: shared, Decimals: 6},
		other:        {ChainAssetID: shared, Decimals: 6},
	}); !errors.Is(err, ErrInvalidConfiguration) {
		t.Fatalf("duplicate asset error = %v", err)
	}
	if _, err := NewDecoder(Asset{}, nil); !errors.Is(err, ErrInvalidConfiguration) {
		t.Fatalf("missing native asset error = %v", err)
	}
	if _, err := NewDecoder(Asset{ChainAssetID: uuid.New(), Decimals: 6}, map[string]Asset{
		"not-an-address": {ChainAssetID: uuid.New(), Decimals: 6},
	}); !errors.Is(err, ErrInvalidConfiguration) {
		t.Fatalf("invalid contract error = %v", err)
	}
}

// TestDecodeAcceptsTheBurnAddressAsCounterparty pins a live Nile observation.
// Block 70199763 carries 8ecabf42..., a TransferContract to Tron's black-hole
// account. NormalizeAddress used to refuse every all-zero address, and because
// one unreadable transaction fails its whole block, that one stranger's burn
// froze ingestion for the entire chain for eight days. The zero address is a
// legitimate counterparty: TRX burns are sent to it, and TRC-20 mints and
// burns log it as sender or recipient. Only a zero SENDER stays impossible.
func TestDecodeAcceptsTheBurnAddressAsCounterparty(t *testing.T) {
	decoder, nativeID, tokenID := testDecoder(t)
	const (
		// Observed values, not tidy ones: the transaction that stalled Nile.
		burnTx    = "0x8ecabf42c12f2a2ebc31030808ee39e2c236e09115a5e2b455192cfa9b8fa7e0"
		burnOwner = "41362c7de9830d138943f2f1236cd4b44b2d7bf621"
		zeroHex   = "410000000000000000000000000000000000000000"
	)
	to := zeroHex
	decoded, err := decoder.Decode(Observation{
		TxHash: burnTx, BlockHash: testTxHash(12), BlockNumber: 70199763,
		ContractType: ContractTypeTransfer, From: burnOwner, To: &to,
		ValueSun: "1000000", FeeSun: "1000000", Succeeded: true,
	})
	if err != nil {
		t.Fatalf("decode a TRX burn: %v", err)
	}
	if decoded.RecipientAddress == nil || *decoded.RecipientAddress != ZeroAddress {
		t.Fatalf("recipient = %v, want the burn address %s", decoded.RecipientAddress, ZeroAddress)
	}
	if len(decoded.Events) != 2 || decoded.Events[0].EventKind != EventKindNativeTransfer {
		t.Fatalf("events = %#v, want native transfer + fee", decoded.Events)
	}
	credit := decoded.Events[0].Effects[1]
	if credit.Address != ZeroAddress || credit.ChainAssetID != nativeID || credit.RawAmount != "1000000" {
		t.Fatalf("burn credit = %#v", credit)
	}

	// A TRC-20 mint logs the zero address as its sender.
	contract := usdtContract
	minted, err := decoder.Decode(Observation{
		TxHash: testTxHash(13), BlockHash: testTxHash(12), BlockNumber: 70199763,
		ContractType: ContractTypeTriggerSmart, From: senderBase58, To: &contract,
		ValueSun: "0", FeeSun: "0", Succeeded: true,
		Logs: []LogObservation{{
			ContractAddress: usdtContract, LogIndex: 0,
			Data: "0x" + strings.Repeat("0", 58) + "0f4240",
			Topics: []string{
				TRC20TransferTopic,
				"0x" + strings.Repeat("0", 64),
				topicAddress(t, payeeBase58),
			},
		}},
	})
	if err != nil {
		t.Fatalf("decode a TRC-20 mint: %v", err)
	}
	if len(minted.Events) != 1 || minted.Events[0].Effects[0].Address != ZeroAddress ||
		minted.Events[0].Effects[0].ChainAssetID != tokenID {
		t.Fatalf("mint events = %#v", minted.Events)
	}

	// The spelling must be the one the schema's burn exclusions name, or the
	// ledger would hold a second identity for the same account.
	if got, err := NormalizeAddress(zeroHex); err != nil || got != "T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb" {
		t.Fatalf("NormalizeAddress(zero) = %q, %v", got, err)
	}
}

// TestDecodeAcceptsATRC20SelfTransfer pins Nile block 70617189, transaction
// af2c7e05...: Nile USDT (TXYZopYR...) logging Transfer(A, A, 4 USDT), for
// which Tron charged 0.345 TRX of bandwidth. The contract allows it, so it is
// valid traffic, and transferEffects refused it — failing the whole block for
// every wallet on the chain. A self-transfer moves nothing, so it decodes like
// a zero-value transfer: no balance event, the fee still paid. Every value
// below is the node's own spelling, including the bare-hex topics.
func TestDecodeAcceptsATRC20SelfTransfer(t *testing.T) {
	const (
		selfTx     = "0xaf2c7e054a1a0c467d4007735f7bbd516c55ad663cabc0be506f1fbc0e8dbf9f"
		blockID    = "0x00000000043588650a1b4b830f66df524d6f335c3d3a463b5990f057d5497280"
		owner      = "41c33dbbab563b706a02a45c3fdd0fdd056bb22daf"
		nileUSDT   = "41eca9bc828a3005b9a3b909f2cc5c2a54794de05f"
		ownerTopic = "000000000000000000000000c33dbbab563b706a02a45c3fdd0fdd056bb22daf"
	)
	nativeID, tokenID := uuid.New(), uuid.New()
	decoder, err := NewDecoder(
		Asset{ChainAssetID: nativeID, Decimals: 6},
		map[string]Asset{nileUSDT: {ChainAssetID: tokenID, Decimals: 6}},
	)
	if err != nil {
		t.Fatal(err)
	}
	contract := nileUSDT
	decoded, err := decoder.Decode(Observation{
		TxHash: selfTx, BlockHash: blockID, BlockNumber: 70617189,
		ContractType: ContractTypeTriggerSmart, From: owner, To: &contract,
		ValueSun: "0", FeeSun: "345000", Succeeded: true,
		Logs: []LogObservation{{
			ContractAddress: "eca9bc828a3005b9a3b909f2cc5c2a54794de05f", LogIndex: 0,
			Topics: []string{
				"ddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef",
				ownerTopic, ownerTopic,
			},
			Data: "00000000000000000000000000000000000000000000000000000000003d0900",
		}},
	})
	if err != nil {
		t.Fatalf("decode a TRC-20 self-transfer: %v", err)
	}
	if len(decoded.Events) != 1 || decoded.Events[0].EventKind != EventKindTransactionFee {
		t.Fatalf("events = %#v, want only the fee", decoded.Events)
	}
	fee := decoded.Events[0].Effects[0]
	if fee.ChainAssetID != nativeID || fee.RawAmount != "-345000" || fee.Kind != models.ChainEffectKindFee {
		t.Fatalf("fee effect = %#v", fee)
	}
	if decoded.RawFee == nil || *decoded.RawFee != "345000" || !decoded.Succeeded {
		t.Fatalf("transaction = %#v", decoded)
	}
}
