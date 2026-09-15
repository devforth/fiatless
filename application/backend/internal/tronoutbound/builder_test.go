package tronoutbound

import (
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	tronaddress "fiatless/pkg/blockchains/tron/address"
	core "fiatless/pkg/proto/tron/core"

	"github.com/ethereum/go-ethereum/crypto"
	"google.golang.org/protobuf/proto"
)

// localSigner is a real secp256k1 key. Using a genuine signature rather than a
// stub is the point: the builder's last check is that the signature recovers to
// the expected account, and a stub would not exercise it.
type localSigner struct {
	key     *ecdsa.PrivateKey
	address string
	fail    error
	// mangle corrupts the signature after signing, to exercise the recovery
	// check without needing a second key.
	mangle bool
}

func newLocalSigner(t *testing.T) *localSigner {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := tronaddress.NewTronAddressFromPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return &localSigner{key: key, address: parsed.String()}
}

func (s *localSigner) Address() string { return s.address }

func (s *localSigner) Sign(digest []byte) ([]byte, error) {
	if s.fail != nil {
		return nil, s.fail
	}
	signature, err := crypto.Sign(digest, s.key)
	if err != nil {
		return nil, err
	}
	if s.mangle {
		signature[0] ^= 0xff
	}
	return signature, nil
}

func testAddress(t *testing.T, seed byte) string {
	t.Helper()
	raw := make([]byte, 21)
	raw[0] = 0x41
	raw[20] = seed
	parsed, err := tronaddress.NewTronAddressFromBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	return parsed.String()
}

func baseRequest(t *testing.T, signer *localSigner) Request {
	t.Helper()
	now := time.Date(2026, 7, 26, 4, 0, 0, 0, time.UTC)
	refBlock := make([]byte, 32)
	for index := range refBlock {
		refBlock[index] = byte(index)
	}
	return Request{
		RefBlockNumber: 0x0102030405, RefBlockID: refBlock,
		Timestamp: now, Expiration: now.Add(time.Minute),
		From: signer.Address(), To: testAddress(t, 0x22),
		AmountSun: big.NewInt(2_500_000),
	}
}

// TestBuildNativeTransferProducesVerifiableBytes proves the whole signing path:
// the body hashes to the transaction id, the signature recovers to the sender,
// and the wire bytes decode back to exactly what was requested.
func TestBuildNativeTransferProducesVerifiableBytes(t *testing.T) {
	signer := newLocalSigner(t)
	request := baseRequest(t, signer)

	signed, err := BuildSignedTransaction(signer, request)
	if err != nil {
		t.Fatalf("build native transfer: %v", err)
	}

	var transaction core.Transaction
	if err := proto.Unmarshal(signed.WireBytes(), &transaction); err != nil {
		t.Fatalf("decode wire bytes: %v", err)
	}
	if len(transaction.Signature) != 1 || len(transaction.Signature[0]) != 65 {
		t.Fatalf("signature set = %#v", transaction.Signature)
	}

	// The transaction id must be the hash of the body a node will re-derive.
	rawBytes, err := proto.Marshal(transaction.RawData)
	if err != nil {
		t.Fatal(err)
	}
	rederived := sha256.Sum256(rawBytes)
	if signed.TxHash() != hex.EncodeToString(rederived[:]) {
		t.Fatalf("tx hash = %s, does not match the body hash", signed.TxHash())
	}

	// The signature must recover to the sender, which is what proves the ledger
	// is spending an account it controls.
	if err := verifyRecoveredSender(
		rederived[:], transaction.Signature[0], signer.Address(),
	); err != nil {
		t.Fatalf("signature does not recover to the signer: %v", err)
	}

	if len(transaction.RawData.Contract) != 1 ||
		transaction.RawData.Contract[0].Type != core.Transaction_Contract_TransferContract {
		t.Fatalf("contract = %#v", transaction.RawData.Contract)
	}
	var transfer core.TransferContract
	if err := proto.Unmarshal(
		transaction.RawData.Contract[0].Parameter.GetValue(), &transfer,
	); err != nil {
		t.Fatal(err)
	}
	if transfer.Amount != 2_500_000 {
		t.Fatalf("amount = %d, want 2500000", transfer.Amount)
	}
	recipient, err := tronaddress.NewTronAddressFromBytes(transfer.ToAddress)
	if err != nil {
		t.Fatal(err)
	}
	if recipient.String() != request.To {
		t.Fatalf("recipient = %s, want %s", recipient.String(), request.To)
	}
	// A native transfer spends bandwidth, so it must carry no fee limit: a
	// non-zero one would silently cap something that costs no energy.
	if transaction.RawData.FeeLimit != 0 {
		t.Fatalf("native transfer fee limit = %d, want 0", transaction.RawData.FeeLimit)
	}
	if transaction.RawData.Expiration != request.Expiration.UnixMilli() ||
		transaction.RawData.Timestamp != request.Timestamp.UnixMilli() {
		t.Fatal("signed window differs from the request")
	}

	// The persisted parameters must describe the same transaction as the bytes.
	parameters := signed.Parameters()
	if parameters.AmountSun != "2500000" || parameters.ContractAddress != nil ||
		parameters.SourceAddress != signer.Address() ||
		parameters.DestinationAddress != request.To ||
		!parameters.Expiration.Equal(request.Expiration.UTC()) {
		t.Fatalf("parameters = %#v", parameters)
	}
	if !equalBytes(parameters.RefBlockBytes, transaction.RawData.RefBlockBytes) ||
		!equalBytes(parameters.RefBlockHash, transaction.RawData.RefBlockHash) {
		t.Fatal("persisted reference block differs from the signed bytes")
	}
}

// TestBuildTRC20TransferEncodesTheCall proves a token payout carries the exact
// ABI call the contract will execute. A wrong recipient or amount here would
// move the right amount to the wrong place.
func TestBuildTRC20TransferEncodesTheCall(t *testing.T) {
	signer := newLocalSigner(t)
	contract := testAddress(t, 0xaa)
	request := baseRequest(t, signer)
	request.Contract = &contract
	request.FeeLimitSun = 15_000_000
	request.AmountSun = big.NewInt(1_000_000)

	signed, err := BuildSignedTransaction(signer, request)
	if err != nil {
		t.Fatalf("build TRC-20 transfer: %v", err)
	}
	var transaction core.Transaction
	if err := proto.Unmarshal(signed.WireBytes(), &transaction); err != nil {
		t.Fatal(err)
	}
	if transaction.RawData.FeeLimit != 15_000_000 {
		t.Fatalf("fee limit = %d", transaction.RawData.FeeLimit)
	}
	if transaction.RawData.Contract[0].Type !=
		core.Transaction_Contract_TriggerSmartContract {
		t.Fatalf("contract type = %s", transaction.RawData.Contract[0].Type)
	}
	var trigger core.TriggerSmartContract
	if err := proto.Unmarshal(
		transaction.RawData.Contract[0].Parameter.GetValue(), &trigger,
	); err != nil {
		t.Fatal(err)
	}
	target, err := tronaddress.NewTronAddressFromBytes(trigger.ContractAddress)
	if err != nil {
		t.Fatal(err)
	}
	if target.String() != contract {
		t.Fatalf("called contract = %s, want %s", target.String(), contract)
	}

	// transfer(address,uint256): selector, left-padded recipient, amount.
	data := hex.EncodeToString(trigger.Data)
	if len(data) != 2*(4+32+32) {
		t.Fatalf("call data is %d hex chars", len(data))
	}
	if !strings.HasPrefix(data, trc20TransferSelector) {
		t.Fatalf("call data selector = %s", data[:8])
	}
	recipientRaw, err := tronaddress.NewTronAddressFromBase58(request.To)
	if err != nil {
		t.Fatal(err)
	}
	// The TVM word carries the bare 20-byte address with no network prefix.
	wantRecipient := strings.Repeat("0", 24) + hex.EncodeToString(recipientRaw.Bytes()[1:])
	if data[8:8+64] != wantRecipient {
		t.Fatalf("encoded recipient = %s, want %s", data[8:8+64], wantRecipient)
	}
	wantAmount := strings.Repeat("0", 58) + "0f4240" // 1_000_000
	if data[8+64:] != wantAmount {
		t.Fatalf("encoded amount = %s, want %s", data[8+64:], wantAmount)
	}

	parameters := signed.Parameters()
	if parameters.ContractAddress == nil || *parameters.ContractAddress != contract ||
		parameters.FeeLimitSun != 15_000_000 {
		t.Fatalf("parameters = %#v", parameters)
	}
}

// TestBuildRefusesUnsafeRequests pins every refusal. Each of these would sign a
// transaction that spends the wrong account, the wrong amount, or that stays
// valid for longer than the protocol allows.
func TestBuildRefusesUnsafeRequests(t *testing.T) {
	signer := newLocalSigner(t)
	contract := testAddress(t, 0xaa)

	for _, test := range []struct {
		name   string
		mutate func(*Request)
		want   error
	}{
		{"sender is not the signer", func(r *Request) {
			r.From = testAddress(t, 0x33)
		}, ErrInvalidRequest},
		{"recipient equals sender", func(r *Request) { r.To = signer.Address() }, ErrInvalidRequest},
		{"unparsable recipient", func(r *Request) { r.To = "not-an-address" }, ErrInvalidRequest},
		{"recipient is the burn address", func(r *Request) {
			r.To = "T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb"
		}, ErrInvalidRequest},
		{"contract is the burn address", func(r *Request) {
			burn := "T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb"
			r.Contract = &burn
			r.FeeLimitSun = 1
		}, ErrInvalidRequest},
		{"zero amount", func(r *Request) { r.AmountSun = big.NewInt(0) }, ErrInvalidRequest},
		{"negative amount", func(r *Request) { r.AmountSun = big.NewInt(-1) }, ErrInvalidRequest},
		{"missing amount", func(r *Request) { r.AmountSun = nil }, ErrInvalidRequest},
		{"native amount overflows its field", func(r *Request) {
			r.AmountSun = new(big.Int).Lsh(big.NewInt(1), 64)
		}, ErrInvalidRequest},
		{"short reference block id", func(r *Request) { r.RefBlockID = []byte{1, 2, 3} }, ErrInvalidRequest},
		{"expiration before timestamp", func(r *Request) {
			r.Expiration = r.Timestamp.Add(-time.Second)
		}, ErrInvalidRequest},
		{"expiration beyond the protocol ceiling", func(r *Request) {
			r.Expiration = r.Timestamp.Add(25 * time.Hour)
		}, ErrInvalidRequest},
		{"native transfer with a fee limit", func(r *Request) {
			r.FeeLimitSun = 1
		}, ErrInvalidRequest},
		{"contract call without a fee limit", func(r *Request) {
			r.Contract = &contract
		}, ErrInvalidRequest},
		{"contract equals the sender", func(r *Request) {
			sender := signer.Address()
			r.Contract = &sender
			r.FeeLimitSun = 1
		}, ErrInvalidRequest},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := baseRequest(t, signer)
			test.mutate(&request)
			if _, err := BuildSignedTransaction(signer, request); err == nil {
				t.Fatal("builder accepted an unsafe request")
			} else if !errors.Is(err, test.want) {
				t.Fatalf("error = %v, want %v", err, test.want)
			}
		})
	}
}

// TestBuildRefusesASignatureFromAnotherKey is the check that matters most: a
// signature that does not recover to the expected sender would be spending an
// account the ledger does not control.
func TestBuildRefusesASignatureFromAnotherKey(t *testing.T) {
	signer := newLocalSigner(t)
	signer.mangle = true

	_, err := BuildSignedTransaction(signer, baseRequest(t, signer))
	if err == nil || !errors.Is(err, ErrInvalidSigner) {
		t.Fatalf("builder accepted a signature from another key: %v", err)
	}
}

// TestBuildPropagatesSignerFailure proves a signer that refuses produces no
// transaction at all, rather than an unsigned one.
func TestBuildPropagatesSignerFailure(t *testing.T) {
	signer := newLocalSigner(t)
	signer.fail = errors.New("hardware signer unavailable")

	signed, err := BuildSignedTransaction(signer, baseRequest(t, signer))
	if err == nil || !strings.Contains(err.Error(), "hardware signer unavailable") {
		t.Fatalf("signer failure = %v", err)
	}
	if len(signed.WireBytes()) != 0 {
		t.Fatal("a failed signing returned wire bytes")
	}
}

// TestBuildIsDeterministicExceptForTheSignature proves two builds of the same
// request describe the same transaction. Tron signatures are not deterministic,
// but the body — and therefore the transaction id — must be.
func TestBuildIsDeterministicExceptForTheSignature(t *testing.T) {
	signer := newLocalSigner(t)
	request := baseRequest(t, signer)

	first, err := BuildSignedTransaction(signer, request)
	if err != nil {
		t.Fatal(err)
	}
	second, err := BuildSignedTransaction(signer, request)
	if err != nil {
		t.Fatal(err)
	}
	if first.TxHash() != second.TxHash() {
		t.Fatalf("transaction ids differ: %s vs %s", first.TxHash(), second.TxHash())
	}
}

func equalBytes(left, right []byte) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

// TestBuiltContractsCarryTheTypeURLTheNodeUnpacksBy.
//
// A node does not read the contract by our `type` enum alone: java-tron's
// TransactionCapsule.getOwner does Any.unpack(TransferContract.class), and
// protobuf's unpack refuses when the Any's type_url does not name that message.
// With no type_url the owner comes back null, the signature has nobody to match,
// and the node answers SIGERROR -- which is what every Tron withdrawal and sweep
// on Nile got on 2026-09-14: three signed intents in a row rejected, none ever
// on chain, a 12 TRX payout closed as attempts_exhausted. Our own decoder reads
// by `type` and proto.Unmarshal(Value), so every test in this repository
// round-tripped a contract a node cannot open. anypb.UnmarshalTo applies the
// same type_url check Java does, so this test is the node's refusal, locally.
func TestBuiltContractsCarryTheTypeURLTheNodeUnpacksBy(t *testing.T) {
	signer := newLocalSigner(t)
	native := baseRequest(t, signer)
	contract := testAddress(t, 0xaa)
	token := baseRequest(t, signer)
	token.Contract = &contract
	token.FeeLimitSun = 15_000_000
	token.AmountSun = big.NewInt(1_000_000)
	for _, test := range []struct {
		name    string
		request Request
		want    string
		into    proto.Message
	}{
		{"native transfer", native, "type.googleapis.com/protocol.TransferContract", &core.TransferContract{}},
		{"TRC-20 call", token, "type.googleapis.com/protocol.TriggerSmartContract", &core.TriggerSmartContract{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			signed, err := BuildSignedTransaction(signer, test.request)
			if err != nil {
				t.Fatal(err)
			}
			var transaction core.Transaction
			if err := proto.Unmarshal(signed.WireBytes(), &transaction); err != nil {
				t.Fatal(err)
			}
			parameter := transaction.RawData.Contract[0].Parameter
			if parameter.GetTypeUrl() != test.want {
				t.Fatalf("contract parameter type_url = %q, want %q", parameter.GetTypeUrl(), test.want)
			}
			if err := parameter.UnmarshalTo(test.into); err != nil {
				t.Fatalf("a node unpacks the contract by its type_url and cannot: %v", err)
			}
		})
	}
}
